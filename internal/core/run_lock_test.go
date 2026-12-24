package core

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLockRun(t *testing.T) {
	t.Setenv("MODALBOX_DIR", t.TempDir())
	dir, err := LockDir()
	if err != nil {
		t.Fatal(err)
	}
	release, err := LockRun(dir, "abc123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("MODALBOX_DIR"), "locks", "run_abc123.lock")); err != nil {
		t.Error(err)
	}
	if _, err := LockRun(dir, "abc123"); !errors.Is(err, ErrRunLocked) {
		t.Errorf("locked twice: %v", err)
	}
	other, err := LockRun(dir, "abc124")
	if err != nil {
		t.Fatal(err)
	}
	other()
	release()
	if release, err = LockRun(dir, "abc123"); err != nil {
		t.Fatal(err)
	}
	release()
}
