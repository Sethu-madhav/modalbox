package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/bench"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestBenchFlagDefaults(t *testing.T) {
	cmd := newBenchCmd()
	defaults := map[string]string{
		"profile":      "lite",
		"gpu":          "",
		"runtime":      "",
		"image":        "",
		"runs":         "3",
		"size":         "8MiB",
		"idle":         "5m",
		"warmup":       "false",
		"json":         "false",
		"modalbox-bin": "",
	}
	for name, want := range defaults {
		f := cmd.Flags().Lookup(name)
		if f == nil {
			t.Errorf("modalbox-bench lacks --%s", name)
			continue
		}
		if f.DefValue != want {
			t.Errorf("--%s default = %q, want %q", name, f.DefValue, want)
		}
	}
	if f := cmd.Flags().Lookup("gpu"); f == nil || !strings.Contains(f.Usage, "implies --profile gpu") {
		t.Errorf("--gpu usage = %q, want containing %q", f.Usage, "implies --profile gpu")
	}
}

func TestBenchFlagValidationFailsBeforeTouchingState(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"zero runs", []string{"--runs", "0"}, "--runs must be at least 1"},
		{"negative runs", []string{"--runs", "-2"}, "--runs must be at least 1"},
		{"bad size", []string{"--size", "lots"}, "invalid --size"},
		{"bad size unit", []string{"--size", "16XB"}, "invalid --size"},
		{"bad idle", []string{"--idle", "soon"}, "invalid --idle"},
		{"gpu idle below profile minimum", []string{"--profile", "gpu", "--gpu", "T4", "--idle", "1m"}, "idle timeout"},
		{"gpu implied idle below profile minimum", []string{"--gpu", "L4", "--idle", "1m"}, "idle timeout"},
		{"gpu without --gpu", []string{"--profile", "gpu"}, "--gpu is required"},
		{"--gpu on explicit lite", []string{"--profile", "lite", "--gpu", "T4"}, "only allowed with --profile gpu"},
		{"--gpu on explicit dev", []string{"--profile", "dev", "--gpu", "T4"}, "only allowed with --profile gpu"},
		{"unknown profile", []string{"--profile", "huge"}, "unknown profile"},
		{"bad runtime", []string{"--runtime", "docker"}, "unsupported runtime"},
		{"positional arg", []string{"extra"}, "unknown command"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			stateDir := filepath.Join(tmpDir, "state")
			t.Setenv("HOME", tmpDir)
			t.Setenv("MODALBOX_DIR", stateDir)
			t.Setenv("MODALBOX_HUB", "")
			t.Setenv("MODALBOX_HUB_TOKEN", "")

			cmd := newBenchCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
			if _, statErr := os.Stat(filepath.Join(stateDir, "state.db")); !os.IsNotExist(statErr) {
				t.Errorf("state.db created on invalid flags (stat err = %v)", statErr)
			}
			if strings.Contains(out.String(), "billed") {
				t.Errorf("billing notice printed before validation:\n%s", out.String())
			}
		})
	}
}

func TestBenchGPUImpliesGPUProfile(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("MODALBOX_DIR", filepath.Join(tmpDir, "state"))
	t.Setenv("MODALBOX_HUB", "")
	t.Setenv("MODALBOX_HUB_TOKEN", "")

	fakeBin := filepath.Join(tmpDir, modalboxBinaryName())
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var gotOpts bench.Options
	var gotBin string
	cmd := newBenchCmdWith(func(_ context.Context, _ *types.Config, opts bench.Options, binPath string, _, _ io.Writer, _ bool) error {
		gotOpts = opts
		gotBin = binPath
		return nil
	}, resolveModalboxBinary)
	cmd.SetArgs([]string{"--gpu", "L4", "--runs", "1", "--modalbox-bin", fakeBin})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if gotOpts.Profile != types.ProfileGPU || gotOpts.GPU != "L4" {
		t.Errorf("got opts profile=%q gpu=%q, want profile=gpu gpu=L4", gotOpts.Profile, gotOpts.GPU)
	}
	wantBin := canonicalBinaryPath(fakeBin)
	if gotBin != wantBin {
		t.Errorf("resolved bin = %q, want %q", gotBin, wantBin)
	}
}

func TestBenchRefusesWhenHubConfigured(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "modalbox-state")
	t.Setenv("HOME", tmpDir)
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "https://hub.example.ts.net")
	t.Setenv("MODALBOX_HUB_TOKEN", "tok")

	cmd := newBenchCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--runs", "1"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected `modalbox-bench` to fail when MODALBOX_HUB is configured")
	}
	msg := err.Error()
	for _, want := range []string{"modalbox-bench", "hub.example.ts.net", "hub host", "state.db"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "state.db")); !os.IsNotExist(statErr) {
		t.Errorf("expected no local state.db when bench fails fast, stat err = %v", statErr)
	}
}

func TestResolveModalboxBinary(t *testing.T) {
	binName := modalboxBinaryName()

	t.Run("explicit path", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, binName)
		if err := os.WriteFile(bin, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := resolveModalboxBinaryWith(bin, nil, nil)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if want := canonicalBinaryPath(bin); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("explicit missing path fails", func(t *testing.T) {
		_, err := resolveModalboxBinaryWith(filepath.Join(t.TempDir(), "missing"), nil, nil)
		if err == nil || !strings.Contains(err.Error(), "--modalbox-bin") {
			t.Fatalf("err = %v, want --modalbox-bin error", err)
		}
	})

	t.Run("explicit directory fails", func(t *testing.T) {
		_, err := resolveModalboxBinaryWith(t.TempDir(), nil, nil)
		if err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("err = %v, want directory error", err)
		}
	})

	t.Run("sibling next to executable", func(t *testing.T) {
		dir := t.TempDir()
		sibling := filepath.Join(dir, binName)
		if err := os.WriteFile(sibling, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		benchExe := filepath.Join(dir, "modalbox-bench")
		got, err := resolveModalboxBinaryWith("",
			func() (string, error) { return benchExe, nil },
			func(string) (string, error) { return "", errors.New("not in PATH") },
		)
		if err != nil {
			t.Fatalf("resolve sibling: %v", err)
		}
		if want := canonicalBinaryPath(sibling); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("falls back to PATH when no sibling", func(t *testing.T) {
		exeDir := t.TempDir()
		pathDir := t.TempDir()
		pathBin := filepath.Join(pathDir, binName)
		if err := os.WriteFile(pathBin, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := resolveModalboxBinaryWith("",
			func() (string, error) { return filepath.Join(exeDir, "modalbox-bench"), nil },
			func(name string) (string, error) {
				if name != binName {
					t.Errorf("lookPath(%q), want %q", name, binName)
				}
				return pathBin, nil
			},
		)
		if err != nil {
			t.Fatalf("resolve PATH fallback: %v", err)
		}
		if want := canonicalBinaryPath(pathBin); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("error when neither sibling nor PATH has modalbox", func(t *testing.T) {
		exeDir := t.TempDir()
		_, err := resolveModalboxBinaryWith("",
			func() (string, error) { return filepath.Join(exeDir, "modalbox-bench"), nil },
			func(string) (string, error) { return "", errors.New("not found") },
		)
		if err == nil || !strings.Contains(err.Error(), "--modalbox-bin") {
			t.Fatalf("err = %v, want message mentioning --modalbox-bin", err)
		}
	})
}

type errWriter struct{ err error }

func (w errWriter) Write(p []byte) (int, error) { return 0, w.err }

func TestStopOnHangupCancelsOnBrokenPipe(t *testing.T) {
	var cancelled bool
	cmd := &cobra.Command{
		Use: "modalbox-bench",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, _ = cmd.OutOrStdout().Write([]byte("line\n"))
			cancelled = cmd.Context().Err() != nil
			return nil
		},
	}
	cmd.SetOut(errWriter{err: syscall.EPIPE})
	cmd.SetErr(io.Discard)
	stopOnHangup(cmd)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ExecuteContext: %v", err)
	}
	if !cancelled {
		t.Fatal("expected EPIPE on stdout to cancel command context")
	}
}
