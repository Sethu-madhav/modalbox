// Package userfile reads and replaces configuration files that belong to the
// user, such as ~/.ssh/config. These are often symlinks into a dotfiles
// repository, which have to stay links.
package userfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Read returns the content of the file at path, and nothing if there is no file
// yet. A symlink to nothing is an error, since the file cannot be created
// without guessing what the link is for.
func Read(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(path); statErr != nil {
			return nil, nil
		}
		return nil, fmt.Errorf("%s is a symlink to a file that does not exist; create that file or remove the link", path)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// Write atomically replaces the file at path, whose directory must exist, or
// the file that path is a symlink to. The file becomes readable by the user
// only, whatever its mode was.
func Write(path string, data []byte) error {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if path, err = filepath.EvalSymlinks(path); err != nil {
			return fmt.Errorf("resolve symlink: %w", err)
		}
	}

	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, ".modalbox-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, path, err)
	}
	cleanup = false
	return nil
}
