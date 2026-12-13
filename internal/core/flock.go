package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// acquireFileLock acquires an exclusive cross-process advisory flock on
// <lockDir>/<safe-key>.lock and returns an idempotent release function that
// unlocks and closes the file descriptor.
func acquireFileLock(lockDir, key string) (func(), error) {
	dir := strings.TrimSpace(lockDir)
	if dir == "" {
		return nil, fmt.Errorf("lock directory is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory %s: %w", dir, err)
	}

	lockPath := filepath.Join(dir, safeLockFilename(key))
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}

	fd := int(f.Fd())
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		return nil, fmt.Errorf("flock %s: %w", lockPath, err)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}

func safeLockFilename(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return "_default.lock"
	}

	var b strings.Builder
	b.Grow(len(trimmed))
	changed := false
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
			changed = true
		}
	}

	safe := b.String()
	if safe == "" || safe == "." || safe == ".." {
		safe = "_default"
		changed = true
	}
	if len(safe) > 100 {
		safe = safe[:100]
		changed = true
	}
	if changed {
		sum := sha256.Sum256([]byte(trimmed))
		safe = safe + "-" + hex.EncodeToString(sum[:6])
	}
	return safe + ".lock"
}
