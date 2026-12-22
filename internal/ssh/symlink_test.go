package ssh

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A config kept in a dotfiles repository is linked to, and stays so.
func TestWritesFollowSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symlinks and Unix modes")
	}
	const existing = "Host prod\n  User ops\n"
	const hosts = "modalbox-a ssh-ed25519 AAAA\ngithub.com ssh-ed25519 BBBB\n"
	update := func(path string) error { return UpdateSSHConfig(path, ConfigBlockOptions{BinaryPath: "/bin/modalbox"}) }
	for name, tc := range map[string]struct {
		before   string
		do       func(path string) error
		has      string
		hasNot   string
		dangling string // error for a link to nothing
	}{
		"update config":      {existing, update, SSHConfigBeginMarker, "\x00", "symlink to a file that does not exist"},
		"remove from config": {existing + "\n" + SSHConfigBeginMarker + "\nHost modalbox-*\n" + SSHConfigEndMarker + "\n", RemoveSSHConfigBlock, "Host prod", SSHConfigBeginMarker, ""},
		"known_hosts":        {hosts, func(path string) error { return RemoveKnownHost(path, "modalbox-a") }, "github.com", "modalbox-a", ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			link, target := filepath.Join(dir, "config"), filepath.Join("dotfiles", "real")
			file := filepath.Join(dir, target)
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			requireLink := func() {
				t.Helper()
				if got, err := os.Readlink(link); err != nil || got != target {
					t.Errorf("link to %q, %v", got, err)
				}
			}
			if err := os.Mkdir(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}

			err := tc.do(link)
			if tc.dangling == "" && err != nil || tc.dangling != "" && (err == nil || !strings.Contains(err.Error(), tc.dangling)) {
				t.Errorf("link to nothing: error %v, want %q", err, tc.dangling)
			}
			requireLink()
			if _, err := os.Stat(file); err == nil {
				t.Error("the missing file was created")
			}

			if err := os.WriteFile(file, []byte(tc.before), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := tc.do(link); err != nil {
				t.Fatal(err)
			}
			requireLink()
			data, err := os.ReadFile(file)
			if err != nil || !strings.Contains(string(data), tc.has) || strings.Contains(string(data), tc.hasNot) {
				t.Errorf("file has %q, %v", data, err)
			}
			if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("mode %v, %v", fi.Mode(), err)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "*", ".modalbox-*")); len(left) > 0 {
				t.Errorf("left behind: %q", left)
			}
		})
	}
}
