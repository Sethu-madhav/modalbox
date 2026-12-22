package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// errLockHeld means that another holder, in this process or another one, has a
// file lock. The system drops a lock when its process ends, however it ends, so
// a killed process never leaves one behind.
var errLockHeld = errors.New("lock is held")

const lockPollInterval = 50 * time.Millisecond

// tryFileLock takes the advisory lock <lockDir>/<safe-key>.lock and returns an
// idempotent release function, or errLockHeld. Any number of shared locks can be
// held together, but not together with an exclusive one.
func tryFileLock(lockDir, key string, shared bool) (func(), error) {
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

	if err := tryLockFile(f, shared); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unlockFile(f)
			_ = f.Close()
		})
	}, nil
}

// waitFileLock is tryFileLock, waiting while the lock is held until ctx is done.
func waitFileLock(ctx context.Context, lockDir, key string, shared bool) (func(), error) {
	for {
		release, err := tryFileLock(lockDir, key, shared)
		if !errors.Is(err, errLockHeld) {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(lockPollInterval):
		}
	}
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
