package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBenchFlagDefaults(t *testing.T) {
	root := newRootCmd()
	benchCmd, _, err := root.Find([]string{"bench"})
	if err != nil || benchCmd.Name() != "bench" {
		t.Fatalf("bench command not registered: %v", err)
	}
	defaults := map[string]string{
		"profile": "lite",
		"gpu":     "",
		"runtime": "",
		"image":   "",
		"runs":    "3",
		"size":    "8MiB",
		"idle":    "5m",
		"warmup":  "false",
		"json":    "false",
	}
	for name, want := range defaults {
		f := benchCmd.Flags().Lookup(name)
		if f == nil {
			t.Errorf("bench lacks --%s", name)
			continue
		}
		if f.DefValue != want {
			t.Errorf("--%s default = %q, want %q", name, f.DefValue, want)
		}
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
		{"gpu without --gpu", []string{"--profile", "gpu"}, "--gpu is required"},
		{"--gpu on lite", []string{"--gpu", "T4"}, "only allowed with --profile gpu"},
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

			root := newRootCmd()
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			root.SetArgs(append([]string{"bench"}, tt.args...))
			err := root.Execute()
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

func TestBenchRefusesWhenHubConfigured(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "modalbox-state")
	t.Setenv("HOME", tmpDir)
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "https://hub.example.ts.net")
	t.Setenv("MODALBOX_HUB_TOKEN", "tok")

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"bench", "--runs", "1"})
	err := root.Execute()
	if err == nil {
		t.Fatal("expected `modalbox bench` to fail when MODALBOX_HUB is configured")
	}
	msg := err.Error()
	for _, want := range []string{"modalbox bench", "hub.example.ts.net", "hub host", "state.db"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "state.db")); !os.IsNotExist(statErr) {
		t.Errorf("expected no local state.db when bench fails fast, stat err = %v", statErr)
	}
}
