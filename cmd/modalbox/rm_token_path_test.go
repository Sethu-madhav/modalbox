package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestJSONOutputsNeverLeakAuthToken(t *testing.T) {
	const secret = "tok-super-secret-must-not-leak-987654"
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cfg := &types.Config{ProxyAddr: types.DefaultProxyAddr}
	box := &types.Box{
		Name:          "dev1",
		SandboxID:     "sx-123",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		EncryptedPort: types.DefaultEncryptedPort,
		TunnelURL:     "https://dev1.modal.host",
		AuthToken:     secret,
		Services:      []string{"t3"},
		Status:        types.StatusRunning,
		CreatedAt:     now,
		LastActiveAt:  now,
	}

	t.Run("ls --json omits auth_token", func(t *testing.T) {
		var buf bytes.Buffer
		if err := renderBoxList(&buf, []*types.Box{box}, cfg, true, now); err != nil {
			t.Fatalf("renderBoxList json: %v", err)
		}
		raw := buf.String()
		if strings.Contains(raw, "auth_token") || strings.Contains(raw, secret) {
			t.Fatalf("ls --json leaked auth_token:\n%s", raw)
		}
		var decoded []map[string]any
		if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
			t.Fatalf("unmarshal ls json: %v", err)
		}
		if len(decoded) != 1 {
			t.Fatalf("decoded len = %d, want 1", len(decoded))
		}
		if _, exists := decoded[0]["auth_token"]; exists {
			t.Fatalf("ls --json unexpectedly contains auth_token key: %v", decoded[0])
		}
	})

	t.Run("status --json omits auth_token", func(t *testing.T) {
		var buf bytes.Buffer
		if err := renderBoxStatus(&buf, box, nil, cfg, true, now); err != nil {
			t.Fatalf("renderBoxStatus json: %v", err)
		}
		raw := buf.String()
		if strings.Contains(raw, "auth_token") || strings.Contains(raw, secret) {
			t.Fatalf("status --json leaked auth_token:\n%s", raw)
		}
		var decoded struct {
			Box map[string]any `json:"box"`
		}
		if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
			t.Fatalf("unmarshal status json: %v", err)
		}
		if _, exists := decoded.Box["auth_token"]; exists {
			t.Fatalf("status --json unexpectedly contains box.auth_token: %v", decoded.Box)
		}
	})

	t.Run("CreateOpts JSON omits auth_token", func(t *testing.T) {
		data, err := json.Marshal(types.CreateOpts{
			Name:      "dev1",
			Profile:   types.ProfileDev,
			AuthToken: secret,
		})
		if err != nil {
			t.Fatalf("json.Marshal(CreateOpts): %v", err)
		}
		raw := string(data)
		if strings.Contains(raw, "auth_token") || strings.Contains(raw, secret) {
			t.Fatalf("CreateOpts JSON leaked auth_token: %s", raw)
		}
	})
}

func TestSQLiteRoundtripAndPairPreserveAuthToken(t *testing.T) {
	const secret = "local-sqlite-pair-secret-token-abc"
	stateDir := t.TempDir()
	t.Setenv("MODALBOX_DIR", stateDir)

	st, err := store.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Second)
	in := &types.Box{
		Name:          "dev1",
		SandboxID:     "sx-pair-1",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		IdleSecs:      1800,
		SessionSecs:   86400,
		EncryptedPort: types.DefaultEncryptedPort,
		TunnelURL:     "https://dev1.modal.host",
		AuthToken:     secret,
		Services:      []string{"t3"},
		Status:        types.StatusRunning,
		CreatedAt:     now,
		LastActiveAt:  now,
	}
	if err := st.CreateBox(context.Background(), in); err != nil {
		t.Fatalf("CreateBox: %v", err)
	}

	got, err := st.GetBox(context.Background(), "dev1")
	if err != nil {
		t.Fatalf("GetBox: %v", err)
	}
	if got.AuthToken != secret {
		t.Fatalf("GetBox().AuthToken = %q, want %q", got.AuthToken, secret)
	}

	boxes, err := st.ListBoxes(context.Background())
	if err != nil {
		t.Fatalf("ListBoxes: %v", err)
	}
	if len(boxes) != 1 || boxes[0].AuthToken != secret {
		t.Fatalf("ListBoxes()[0].AuthToken = %+v, want %q", boxes, secret)
	}

	pairOut := formatPairOutput(got, &types.Config{ProxyAddr: types.DefaultProxyAddr})
	for _, want := range []string{
		"Bearer Token:     " + secret,
		`Direct check:     curl -H "Authorization: Bearer ` + secret + `" https://dev1.modal.host/_modalbox/health`,
	} {
		if !strings.Contains(pairOut, want) {
			t.Errorf("formatPairOutput missing %q\nOutput:\n%s", want, pairOut)
		}
	}
}

// A hub leaves the token out, so pair must say where to find it.
func TestPairViaHubExplainsMissingToken(t *testing.T) {
	box := &types.Box{Name: "dev1", Profile: types.ProfileDev, Runtime: types.RuntimeVM, TunnelURL: "https://dev1.modal.host"}
	out := formatPairOutput(box, &types.Config{HubURL: "https://hub.example.ts.net"})
	if !strings.Contains(out, "not sent by the hub; run `modalbox pair dev1` on the hub's machine") {
		t.Errorf("pair output does not explain the missing token:\n%s", out)
	}
}

func TestRmCmdYesAndForceFlags(t *testing.T) {
	setupBoxStore := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("MODALBOX_DIR", dir)
		t.Setenv("MODALBOX_HUB", "")
		t.Setenv("MODALBOX_HUB_TOKEN", "")
		dbPath := filepath.Join(dir, "state.db")
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		now := time.Now().UTC()
		if err := st.CreateBox(context.Background(), &types.Box{
			Name:         "ml",
			SandboxID:    "sb-rm-1",
			Profile:      types.ProfileGPU,
			Runtime:      types.RuntimeGVisor,
			Status:       types.StatusRunning,
			CreatedAt:    now,
			LastActiveAt: now,
		}); err != nil {
			_ = st.Close()
			t.Fatalf("CreateBox: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return dbPath
	}

	boxExists := func(t *testing.T, dbPath, name string) bool {
		t.Helper()
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()
		_, err = st.GetBox(context.Background(), name)
		if errors.Is(err, types.ErrBoxNotFound) {
			return false
		}
		if err != nil {
			t.Fatalf("GetBox: %v", err)
		}
		return true
	}

	for _, flag := range []string{"--yes", "-y"} {
		t.Run("rm "+flag+" skips prompt and removes when terminate succeeds", func(t *testing.T) {
			dbPath := setupBoxStore(t)
			cmd := newRmCmdWith(rmDeps{
				openStore: func() (types.Store, error) { return store.Open(dbPath) },
				newLifecycle: func(*types.Config, types.Store) (types.LifecycleClient, func(), error) {
					return terminateFake{}, nil, nil
				},
			})
			var out, errOut bytes.Buffer
			cmd.SetIn(strings.NewReader(""))
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{flag, "ml"})

			if err := cmd.Execute(); err != nil {
				t.Fatalf("rm %s failed: %v (stderr=%q)", flag, err, errOut.String())
			}
			if strings.Contains(errOut.String(), "[y/N]") {
				t.Errorf("rm %s must not prompt, stderr=%q", flag, errOut.String())
			}
			if !strings.Contains(out.String(), `Removed box "ml".`) {
				t.Errorf("stdout = %q, want Removed box message", out.String())
			}
			if boxExists(t, dbPath, "ml") {
				t.Errorf("box record should have been deleted")
			}
		})

		t.Run("rm "+flag+" skips prompt and keeps record when terminate fails", func(t *testing.T) {
			dbPath := setupBoxStore(t)
			cmd := newRmCmdWith(rmDeps{
				openStore: func() (types.Store, error) { return store.Open(dbPath) },
				newLifecycle: func(*types.Config, types.Store) (types.LifecycleClient, func(), error) {
					return terminateFake{err: errors.New("modal unavailable")}, nil, nil
				},
			})
			var out, errOut bytes.Buffer
			cmd.SetIn(strings.NewReader(""))
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{flag, "ml"})

			err := cmd.Execute()
			if err == nil {
				t.Fatalf("rm %s expected error when terminate fails", flag)
			}
			if strings.Contains(errOut.String(), "[y/N]") {
				t.Errorf("rm %s must not prompt, stderr=%q", flag, errOut.String())
			}
			if !boxExists(t, dbPath, "ml") {
				t.Fatalf("rm %s MUST keep local record when terminate fails", flag)
			}
		})
	}

	t.Run("rm --yes keeps record when lifecycle init fails", func(t *testing.T) {
		dbPath := setupBoxStore(t)
		cmd := newRmCmdWith(rmDeps{
			openStore: func() (types.Store, error) { return store.Open(dbPath) },
			newLifecycle: func(*types.Config, types.Store) (types.LifecycleClient, func(), error) {
				return nil, nil, types.ErrAuthRequired
			},
		})
		var out, errOut bytes.Buffer
		cmd.SetIn(strings.NewReader(""))
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"--yes", "ml"})

		err := cmd.Execute()
		if !errors.Is(err, types.ErrAuthRequired) {
			t.Fatalf("err = %v, want ErrAuthRequired", err)
		}
		if !boxExists(t, dbPath, "ml") {
			t.Fatalf("rm --yes MUST keep local record when Modal client init fails")
		}
	})

	t.Run("rm --force skips prompt and drops record with warning when terminate fails", func(t *testing.T) {
		dbPath := setupBoxStore(t)
		cmd := newRmCmdWith(rmDeps{
			openStore: func() (types.Store, error) { return store.Open(dbPath) },
			newLifecycle: func(*types.Config, types.Store) (types.LifecycleClient, func(), error) {
				return terminateFake{err: errors.New("modal unavailable")}, nil, nil
			},
		})
		var out, errOut bytes.Buffer
		cmd.SetIn(strings.NewReader(""))
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"--force", "ml"})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("rm --force failed: %v", err)
		}
		if strings.Contains(errOut.String(), "[y/N]") {
			t.Errorf("rm --force must not prompt, stderr=%q", errOut.String())
		}
		if !strings.Contains(errOut.String(), "Warning:") || !strings.Contains(errOut.String(), "sb-rm-1") {
			t.Errorf("stderr = %q, want warning naming sb-rm-1", errOut.String())
		}
		if !strings.Contains(out.String(), "its sandbox may still be running") {
			t.Errorf("stdout = %q, want left-running notice", out.String())
		}
		if boxExists(t, dbPath, "ml") {
			t.Fatalf("rm --force should have dropped local record")
		}
	})

	t.Run("rm without flags prompts and aborts on empty stdin", func(t *testing.T) {
		dbPath := setupBoxStore(t)
		called := false
		cmd := newRmCmdWith(rmDeps{
			openStore: func() (types.Store, error) { return store.Open(dbPath) },
			newLifecycle: func(*types.Config, types.Store) (types.LifecycleClient, func(), error) {
				called = true
				return terminateFake{}, nil, nil
			},
		})
		var out, errOut bytes.Buffer
		cmd.SetIn(strings.NewReader(""))
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"ml"})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("rm without flags failed: %v", err)
		}
		if !strings.Contains(errOut.String(), "[y/N]") {
			t.Errorf("stderr = %q, want confirmation prompt", errOut.String())
		}
		if !strings.Contains(out.String(), "Aborted.") {
			t.Errorf("stdout = %q, want Aborted.", out.String())
		}
		if called {
			t.Errorf("lifecycle client must not be initialized when aborted")
		}
		if !boxExists(t, dbPath, "ml") {
			t.Fatalf("aborted rm must keep local record")
		}
	})
}

func TestResolveExecutablePathPreservesSymlink(t *testing.T) {
	base := t.TempDir()
	cellarBin := filepath.Join(base, "Cellar", "modalbox", "0.2.0", "bin", "modalbox")
	if err := os.MkdirAll(filepath.Dir(cellarBin), 0o755); err != nil {
		t.Fatalf("mkdir cellar: %v", err)
	}
	if err := os.WriteFile(cellarBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write cellar binary: %v", err)
	}

	binDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	symlinkBin := filepath.Join(binDir, "modalbox")
	relTarget := filepath.Join("..", "Cellar", "modalbox", "0.2.0", "bin", "modalbox")
	if err := os.Symlink(relTarget, symlinkBin); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on Windows: %v", err)
		}
		t.Fatalf("os.Symlink: %v", err)
	}

	t.Run("macOS behavior: os.Executable returns symlink", func(t *testing.T) {
		got, err := resolveExecutablePathFrom(
			"modalbox",
			func() (string, error) { return symlinkBin, nil },
			func(name string) (string, error) {
				if name == "modalbox" {
					return symlinkBin, nil
				}
				return "", errors.New("not found")
			},
		)
		if err != nil {
			t.Fatalf("resolveExecutablePathFrom: %v", err)
		}
		if got != symlinkBin {
			t.Fatalf("got %q, want symlink %q (not Cellar target %q)", got, symlinkBin, cellarBin)
		}
	})

	t.Run("Linux behavior: os.Executable returns resolved Cellar target, invoked via PATH", func(t *testing.T) {
		got, err := resolveExecutablePathFrom(
			"modalbox",
			func() (string, error) { return cellarBin, nil },
			func(name string) (string, error) {
				if name == "modalbox" {
					return symlinkBin, nil
				}
				return "", errors.New("not found")
			},
		)
		if err != nil {
			t.Fatalf("resolveExecutablePathFrom: %v", err)
		}
		if got != symlinkBin {
			t.Fatalf("got %q, want symlink %q (not Cellar target %q)", got, symlinkBin, cellarBin)
		}
	})

	t.Run("Linux behavior: os.Executable returns resolved target, invoked via symlink path", func(t *testing.T) {
		got, err := resolveExecutablePathFrom(
			symlinkBin,
			func() (string, error) { return cellarBin, nil },
			nil,
		)
		if err != nil {
			t.Fatalf("resolveExecutablePathFrom: %v", err)
		}
		if got != symlinkBin {
			t.Fatalf("got %q, want symlink %q", got, symlinkBin)
		}
	})

	t.Run("fallback without arg0 does not EvalSymlinks", func(t *testing.T) {
		got, err := resolveExecutablePathFrom(
			"",
			func() (string, error) { return symlinkBin, nil },
			nil,
		)
		if err != nil {
			t.Fatalf("resolveExecutablePathFrom: %v", err)
		}
		if got != symlinkBin {
			t.Fatalf("got %q, want symlink %q without EvalSymlinks", got, symlinkBin)
		}
	})

	t.Run("unrelated arg0 on PATH falls back to os.Executable", func(t *testing.T) {
		otherBin := filepath.Join(base, "other", "modalbox")
		if err := os.MkdirAll(filepath.Dir(otherBin), 0o755); err != nil {
			t.Fatalf("mkdir other: %v", err)
		}
		if err := os.WriteFile(otherBin, []byte("different binary"), 0o755); err != nil {
			t.Fatalf("write other binary: %v", err)
		}

		got, err := resolveExecutablePathFrom(
			"modalbox",
			func() (string, error) { return cellarBin, nil },
			func(string) (string, error) { return otherBin, nil },
		)
		if err != nil {
			t.Fatalf("resolveExecutablePathFrom: %v", err)
		}
		if got != cellarBin {
			t.Fatalf("got %q, want %q when PATH points to a different binary", got, cellarBin)
		}
	})

	t.Run("os.Executable error propagates", func(t *testing.T) {
		if _, err := resolveExecutablePathFrom("modalbox", func() (string, error) {
			return "", errors.New("boom")
		}, nil); err == nil {
			t.Fatal("expected error")
		}
	})
}
