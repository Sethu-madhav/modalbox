package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// createRecordGrace is how long a create still counts as in progress after
// Create returned, for the caller to record the box.
const createRecordGrace = 2 * time.Minute

// Box names have no "_", so this is never the lock of a box.
func createLockKey(boxName string) string { return "create_" + boxName }

// markCreating lets `modalbox reap` in other processes know that box name is
// being created: its sandbox exists before its record does, for as long as the
// image build and GPU scheduling take. The mark ends with this process at the
// latest. It is shared, because it must not stop anyone from creating a box.
func (c *ModalClient) markCreating(ctx context.Context, name string) (done func()) {
	if dir := c.resolveLockDir(); dir != "" {
		if release, err := waitFileLock(ctx, dir, createLockKey(name), true); err == nil {
			return release
		}
	}
	return func() {}
}

// BoxInProgress reports whether a modalbox process on this machine is creating
// box name, or holds its lock, for example to wake it. A sandbox of that box may
// then not be on record yet. A box that was in progress is recorded once this
// returns false, so check local state after it, not before.
func (c *ModalClient) BoxInProgress(name string) bool {
	dir := c.resolveLockDir()
	if dir == "" || name == "" {
		return false
	}
	for _, key := range []string{createLockKey(name), name} {
		if _, err := os.Stat(filepath.Join(dir, safeLockFilename(key))); err != nil {
			continue // never locked
		}
		release, err := tryFileLock(dir, key, false)
		if errors.Is(err, errLockHeld) {
			return true
		}
		if err == nil {
			release()
		}
	}
	return false
}
