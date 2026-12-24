package mcp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
)

// maxLocalFileBytes bounds env_file and recipe files, which are read into
// memory whole.
const maxLocalFileBytes = 1 << 20

// localPaths decides which files on this machine a run may read or write.
// The paths come from a model that may be acting on text it was fed, and an
// input is copied into a sandbox with network access, so a path is accepted
// only if it is absolute and, with symlinks resolved, inside one of dirs.
type localPaths struct {
	dirs []string // absolute, symlinks resolved
}

// ResolveAllowedDirs returns the directories run tools may use. given are the
// user's choices (relative ones are taken from the working directory). Without
// any it is the working directory, which for most clients is the project, but
// not if that is or contains the home directory: some clients start servers in
// / or in the home directory, which would open every credential file. The
// result can then be empty, and run tools accept no local path.
func ResolveAllowedDirs(given []string) ([]string, error) {
	if len(given) == 0 {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, nil
		}
		dir, err := realDir(cwd)
		if err != nil {
			return nil, nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil
		}
		if real, err := filepath.EvalSymlinks(home); err == nil {
			home = real
		}
		if mayBeWithin(home, dir) || filepath.Dir(dir) == dir {
			return nil, nil
		}
		return []string{dir}, nil
	}
	dirs := make([]string, 0, len(given))
	for _, g := range given {
		if strings.TrimSpace(g) == "" {
			return nil, errors.New("--allow-dir must not be empty")
		}
		dir, err := realDir(g)
		if err != nil {
			return nil, fmt.Errorf("--allow-dir %s: %w", g, err)
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

func realDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", errors.New("not a directory")
	}
	return real, nil
}

// within reports whether p is dir or below it; both absolute, clean and with
// symlinks resolved. It decides what is allowed, so names that differ only in
// case or Unicode form count as the same directory only if the file system says
// so: macOS and Windows can have volumes and directories that are case-sensitive.
func within(p, dir string) bool {
	want, err := os.Lstat(dir)
	if err != nil {
		return withinOS(p, dir, "") // dir is gone; compare the names as they are
	}
	for cur := p; ; {
		if cur == dir {
			return true
		}
		if fi, err := os.Lstat(cur); err == nil && os.SameFile(fi, want) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// mayBeWithin is within for refusing a directory. It also says yes when only the
// case differs and the system usually ignores that, whether p can be looked up
// or not.
func mayBeWithin(p, dir string) bool {
	return within(p, dir) || withinOS(p, dir, runtime.GOOS)
}

// withinOS compares only the names, as a default file system of goos would.
func withinOS(p, dir, goos string) bool {
	if goos == "darwin" || goos == "windows" {
		p, dir = strings.ToLower(p), strings.ToLower(dir)
	}
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (l localPaths) check(field, raw, resolved string) error {
	for _, d := range l.dirs {
		if within(resolved, d) {
			return nil
		}
	}
	if len(l.dirs) == 0 {
		return fmt.Errorf("%s: this server may not use local paths; the user can allow a directory by starting it as `modalbox mcp --allow-dir DIR`", field)
	}
	return fmt.Errorf("%s: %s is outside the directories this server may use (%s); the user can allow another by starting it as `modalbox mcp --allow-dir DIR`",
		field, raw, strings.Join(l.dirs, ", "))
}

func checkPathSyntax(field, raw string) error {
	switch {
	case !filepath.IsAbs(raw):
		return fmt.Errorf("%s: %q must be an absolute path (no ~ and no relative paths)", field, raw)
	case strings.TrimSpace(raw) != raw || strings.ContainsFunc(raw, unicode.IsControl):
		return fmt.Errorf("%s: %q starts or ends with a space or contains control characters", field, raw)
	}
	return nil
}

// existing resolves a path that must exist. The caller uses the result, so
// what is opened later is what was checked here.
func (l localPaths) existing(field, raw string) (string, fs.FileInfo, error) {
	if err := checkPathSyntax(field, raw); err != nil {
		return "", nil, err
	}
	// Check the path as written first, so that a path outside the allowed
	// directories gets the same answer whether or not it exists.
	real, resolveErr := filepath.EvalSymlinks(raw)
	if resolveErr != nil {
		real = filepath.Clean(raw)
		if parent, err := deepestReal(real); err == nil {
			real = parent
		}
	}
	if err := l.check(field, raw, real); err != nil {
		return "", nil, err
	}
	if resolveErr != nil {
		return "", nil, fmt.Errorf("%s: %w", field, resolveErr)
	}
	// A symlink can lead to a name the raw path did not have.
	if err := checkPathSyntax(field, real); err != nil {
		return "", nil, err
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", field, err)
	}
	return real, fi, nil
}

// file resolves an existing regular file of at most maxLocalFileBytes.
func (l localPaths) file(field, raw string) (string, error) {
	real, fi, err := l.existing(field, raw)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s: %s is not a regular file", field, raw)
	}
	if fi.Size() > maxLocalFileBytes {
		return "", fmt.Errorf("%s: %s is larger than %d bytes", field, raw, maxLocalFileBytes)
	}
	return real, nil
}

// outputDir resolves a directory that is created if it does not exist yet.
func (l localPaths) outputDir(field, raw string) (string, error) {
	if err := checkPathSyntax(field, raw); err != nil {
		return "", err
	}
	real, err := deepestReal(filepath.Clean(raw))
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	if err := l.check(field, raw, real); err != nil {
		return "", err
	}
	if err := checkPathSyntax(field, real); err != nil {
		return "", err
	}
	if fi, err := os.Stat(real); err == nil && !fi.IsDir() {
		return "", fmt.Errorf("%s: %s exists and is not a directory", field, raw)
	}
	return real, nil
}

// deepestReal resolves symlinks in the part of p that exists and appends the
// rest. A dangling symlink is an error, since creating p would follow it.
func deepestReal(p string) (string, error) {
	rest := ""
	for cur := p; ; {
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			return filepath.Join(real, rest), nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing parent directory of %s", p)
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}
