package mcp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWithinOS(t *testing.T) {
	for _, tc := range []struct {
		p, dir, goos string
		want         bool
	}{
		{"/users/alice", "/Users", "darwin", true},
		{"/Users/Alice", "/users/alice", "darwin", true},
		{"/Users/alice2", "/users/alice", "darwin", false},
		{"/users/alice", "/Users", "windows", true},
		{"/users/alice", "/Users", "linux", false},
		{"/Users/alice", "/Users", "linux", true},
		{"/Users", "/Users/alice", "darwin", false},
		{"/Users/..x", "/Users", "linux", true},
	} {
		if tc.goos == "linux" && runtime.GOOS == "windows" {
			continue // filepath.Rel ignores case there
		}
		if got := withinOS(filepath.FromSlash(tc.p), filepath.FromSlash(tc.dir), tc.goos); got != tc.want {
			t.Errorf("withinOS(%s, %s, %s) = %v", tc.p, tc.dir, tc.goos, got)
		}
	}
}

// caseDirs makes the directory Project and returns it, the same path in lower
// case, and whether the file system takes them for the same directory.
func caseDirs(t *testing.T) (dir, lower string, same bool) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, lower = filepath.Join(base, "Project"), filepath.Join(base, "project")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = os.Stat(lower)
	return dir, lower, err == nil
}

// An allowed directory is the one the file system means. Where case matters,
// which it can under macOS too, one that differs only in case is another
// directory, which nobody has allowed.
func TestWithinAsksTheFileSystem(t *testing.T) {
	dir, lower, same := caseDirs(t)
	if !same {
		if err := os.Mkdir(lower, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{lower, filepath.Join(lower, "new", "file")} {
		if got := within(p, dir); got != same {
			t.Errorf("within(%s, %s) = %v, but the file system says %v", p, dir, got, same)
		}
	}
	if !within(filepath.Join(dir, "new", "file"), dir) || within(filepath.Dir(dir), dir) || within(dir+"2", dir) {
		t.Error("wrong for paths that differ in more than case")
	}
	// The name can only be compared as it is once the directory is gone.
	gone := filepath.Join(dir, "gone")
	if !within(filepath.Join(gone, "x"), gone) || within(dir, gone) {
		t.Error("wrong for a directory that does not exist")
	}
}

// é can be one character or two; APFS takes both for the same name.
func TestWithinUnicodeForms(t *testing.T) {
	base := t.TempDir()
	composed, decomposed := filepath.Join(base, "r\u00e9nders"), filepath.Join(base, "re\u0301nders")
	if err := os.Mkdir(composed, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(decomposed)
	if got := within(filepath.Join(decomposed, "x"), composed); got != (err == nil) {
		t.Errorf("within = %v, but the file system says %v", got, err == nil)
	}
}

// A server started in the home directory, or above it, spelled differently.
func TestResolveAllowedDirsProtectsHomeInAnyCase(t *testing.T) {
	dir, lower, same := caseDirs(t)
	if !same {
		t.Skip("this file system does not ignore case")
	}
	home := filepath.Join(dir, "Alice")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, start := range []string{lower, filepath.Join(lower, "alice")} {
		t.Chdir(start) // sets PWD, which os.Getwd returns
		if got, err := ResolveAllowedDirs(nil); err != nil || len(got) != 0 {
			t.Errorf("started in %s: %v, %v; the home directory was opened", start, got, err)
		}
	}
	t.Chdir(filepath.Dir(dir))

	// A directory that is allowed can be written in another case as well.
	l := localPaths{dirs: []string{home}}
	if _, err := l.outputDir("collect_dir", filepath.Join(lower, "alice", "out")); err != nil {
		t.Error(err)
	}
}
