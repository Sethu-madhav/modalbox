package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var (
	// waitNoticeDelay is how long to wait for a busy box before saying so.
	waitNoticeDelay = 1500 * time.Millisecond
	// snapshotCheckInterval is how often a wake that waits for a busy box checks
	// whether it is only being snapshotted.
	snapshotCheckInterval = time.Second
)

// maxSnapshotChecks bounds the requests to Modal of one waiting wake.
const maxSnapshotChecks = 5

// Box names have no "_", so this is never the lock of a box.
func snapshotLockKey(key string) string { return "snapshot_" + key }

// markSnapshotting tells wakes in this and other processes that the caller,
// which holds the box's lock, only takes a snapshot of its running sandbox.
// Without a lock directory they wait for the snapshot.
func (c *ModalClient) markSnapshotting(ctx context.Context, key string) (done func()) {
	if dir := c.resolveLockDir(); dir != "" {
		if release, err := waitFileLock(ctx, dir, snapshotLockKey(key), false); err == nil {
			return release
		}
	}
	return func() {}
}

// beingSnapshotted reports whether markSnapshotting is in effect. The box's lock
// is then held by the snapshot, so no pause, terminate or wake is under way.
func (c *ModalClient) beingSnapshotted(key string) bool {
	dir := c.resolveLockDir()
	if dir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, safeLockFilename(snapshotLockKey(key)))); err != nil {
		return false // never snapshotted
	}
	// Shared, so that two of these checks do not take each other for a snapshot.
	release, err := tryFileLock(dir, snapshotLockKey(key), true)
	if err == nil {
		release()
	}
	return errors.Is(err, errLockHeld)
}

// lockToWake locks box, unless it is running and only busy with a snapshot, which
// can take many minutes and does not get in the way of using the box. It then
// returns the running box and no lock.
func (c *ModalClient) lockToWake(ctx context.Context, box *types.Box) (running *types.Box, unlock func(), err error) {
	key := boxLockKey(box)
	announced := false
	for checks := 0; ; {
		if checks < maxSnapshotChecks && c.beingSnapshotted(key) {
			if running := c.runningWhileSnapshotted(ctx, box); running != nil {
				return running, nil, nil
			}
			checks++
		}
		if !announced {
			announced = true
			defer c.announceWait(key)()
		}
		lctx, cancel := ctx, context.CancelFunc(func() {})
		if checks < maxSnapshotChecks {
			lctx, cancel = context.WithTimeout(ctx, snapshotCheckInterval)
		}
		unlock, err := c.lockBoxQuietly(lctx, key)
		cancel()
		if err == nil || ctx.Err() != nil || checks >= maxSnapshotChecks {
			return nil, unlock, err
		}
	}
}

// runningWhileSnapshotted returns the current state of box if its sandbox runs
// and nothing about it has to be changed or saved, and nil otherwise or if that
// is not certain.
func (c *ModalClient) runningWhileSnapshotted(ctx context.Context, box *types.Box) *types.Box {
	cur, err := c.refreshLatestBox(ctx, box)
	if err != nil || cur.SandboxID == "" || cur.Status != types.StatusRunning || needsTunnelRefresh(cur) {
		return nil
	}
	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil
	}
	sb, err := backend.GetSandbox(ctx, cur.SandboxID)
	if err != nil {
		return nil
	}
	if cur.IsPersistent() {
		if sb.WaitUntilReady(ctx, readyFastCheckTimeout) != nil {
			return nil
		}
	} else if exitCode, err := sb.Poll(ctx); err != nil || exitCode != nil {
		return nil
	}
	// If the snapshot ended meanwhile, a pause may have begun, and what is done in
	// the box from now on could miss its snapshot. The lock is free soon anyway.
	if !c.beingSnapshotted(boxLockKey(box)) {
		return nil
	}
	cur.LastActiveAt = time.Now().UTC()
	return cur
}

// announceWait reports, after a moment, what the caller waits for, unless the
// returned function is called before.
func (c *ModalClient) announceWait(key string) (stop func()) {
	if c.onWait == nil {
		return func() {}
	}
	timer := time.AfterFunc(waitNoticeDelay, func() {
		what := "another modalbox operation on it to finish (wake, pause, snapshot or rm)"
		if c.beingSnapshotted(key) {
			what = "a snapshot of it to finish, which can take many minutes"
		}
		c.onWait(fmt.Sprintf("box %q is busy: waiting for %s...", key, what))
	})
	return func() { timer.Stop() }
}
