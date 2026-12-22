package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupAllowDir(t *testing.T) {
	t.Setenv("MODALBOX_DIR", t.TempDir())
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	config := filepath.Join(base, "desktop.json")
	run := func(args ...string) (string, error) {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"setup", "claude-desktop", "--config", config}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	for _, args := range [][]string{{"--allow-dir", "nope"}, {"--allow-dir", ""}, {"--allow-dir", "work", "--uninstall"}} {
		if out, err := run(args...); err == nil || !strings.Contains(err.Error(), "--allow-dir") {
			t.Errorf("%q: %v\n%s", args, err, out)
		}
	}
	if out, err := run("--dry-run"); err != nil || strings.Count(out, "Hint: ") != 1 {
		t.Errorf("no hint: %v\n%s", err, out)
	}
	if _, err := os.Stat(config); !os.IsNotExist(err) {
		t.Fatalf("something was written: %v", err)
	}
	if out, err := run("--allow-dir", "work"); err != nil || strings.Contains(out, "Hint: ") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, err := run(); err != nil || strings.Contains(out, "Hint: ") || !strings.Contains(out, "Note: claude-desktop: kept --allow-dir") {
		t.Errorf("again: %v\n%s", err, out)
	}
	if data, err := os.ReadFile(config); err != nil || !strings.Contains(string(data), filepath.Base(base)) || !strings.Contains(string(data), `"--allow-dir"`) {
		t.Errorf("config = %s, %v", data, err)
	}
	if out, err := run("--uninstall"); err != nil || strings.Contains(out, "Hint: ") {
		t.Errorf("uninstall: %v\n%s", err, out)
	}

	if err := os.WriteFile(config, []byte(`{"mcpServers":{"modalbox":{"command":"op","args":["run","s3cret"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run("--dry-run"); err != nil || !strings.Contains(out, "Warning: claude-desktop: would replace") || strings.Contains(out, "s3cret") {
		t.Errorf("what is lost: %v\n%s", err, out)
	}
}
