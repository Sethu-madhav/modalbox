package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/timing"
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
	return dir != "" && lockHeld(dir, snapshotLockKey(key))
}

// wantLockKey is the key of a lock that is held while its holder waits for the
// lock of box key exclusively. Box names have no "_", so this is never the lock
// of a box.
func wantLockKey(key string) string { return "want_" + key }

// lockWanted reports whether someone waits for the lock of box key exclusively.
func lockWanted(dir, key string) bool {
	return lockHeld(dir, wantLockKey(key))
}

// lockHeld reports whether someone holds the lock of key exclusively.
func lockHeld(dir, key string) bool {
	if _, err := os.Stat(filepath.Join(dir, safeLockFilename(key))); err != nil {
		return false // never locked
	}
	// Shared, so that two of these checks do not take each other for a holder.
	release, err := tryFileLock(dir, key, true)
	if err == nil {
		release()
	}
	return errors.Is(err, errLockHeld)
}

// waitBoxFileLock takes the file lock of box key exclusively. While it waits, no
// wake begins to check the box under a shared lock (see runningShared). Otherwise
// a steady stream of connections, whose checks overlap, could keep a pause or a
// removal waiting for ever.
func waitBoxFileLock(ctx context.Context, dir, key string) (func(), error) {
	var done func()
	defer func() {
		if done != nil {
			done()
		}
	}()
	for {
		release, err := tryFileLock(dir, key, false)
		if !errors.Is(err, errLockHeld) {
			return release, err
		}
		if done == nil {
			// If another one waits as well, that keeps the wakes away until it
			// gets the lock. Then it is this one's turn to do so.
			done, _ = tryFileLock(dir, wantLockKey(key), false)
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(lockPollInterval):
		}
	}
}

// lockToWake returns box and no lock if it is running and nothing has to be done
// to it. Any number of callers can find that out at the same time, also during a
// snapshot, which can take many minutes and does not get in the way of using the
// box. Otherwise it locks box, and the caller has to look at its state again.
func (c *ModalClient) lockToWake(ctx context.Context, box *types.Box) (running *types.Box, unlock func(), err error) {
	key, dir := boxLockKey(box), c.resolveLockDir()
	if key == "" || dir == "" {
		unlock, err = c.lockBox(ctx, key)
		return nil, unlock, err
	}
	// This takes several round trips the first time. Nobody has to wait for them.
	if _, err := c.ensureBackend(ctx); err != nil {
		return nil, nil, err
	}

	announced := false
	var nextCheck time.Time
	for checks := 0; ; {
		if checks < maxSnapshotChecks && !time.Now().Before(nextCheck) && c.beingSnapshotted(key) {
			if running := c.runningWhileSnapshotted(ctx, box); running != nil {
				return running, nil, nil
			}
			checks++
			nextCheck = time.Now().Add(snapshotCheckInterval)
		}
		running, err := c.runningShared(ctx, box, dir, key)
		if running != nil {
			return running, nil, nil
		}
		if !announced {
			announced = true
			defer c.announceWait(key)()
		}
		if err == nil {
			var unlock func()
			if unlock, err = c.lockAfterChecks(ctx, dir, key); err == nil {
				return nil, unlock, nil
			}
		}
		if !errors.Is(err, errLockHeld) {
			return nil, nil, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("box %q is busy with another operation: %w", key, ctx.Err())
		case <-time.After(lockPollInterval):
		}
	}
}

// runningShared returns the current state of box if its sandbox runs and nothing
// has to be done to it, and saves that it is in use. It holds the lock of the box
// shared, so no pause, removal, snapshot or real wake is under way meanwhile.
//
// It returns errLockHeld if one is, or waits for the lock, and nil and no error
// if the box needs, or may need, the exclusive lock. Any other error is one that
// a wake with the exclusive lock would fail with too.
func (c *ModalClient) runningShared(ctx context.Context, box *types.Box, dir, key string) (*types.Box, error) {
	if len(c.boxMutex(key)) > 0 || lockWanted(dir, key) {
		return nil, errLockHeld
	}
	release, err := tryFileLock(dir, key, true)
	if errors.Is(err, errLockHeld) {
		return nil, errLockHeld
	}
	if err != nil {
		return nil, nil // files cannot be locked here
	}
	defer release()

	cur, err := c.foundRunning(ctx, box)
	if cur == nil || err != nil {
		return nil, err
	}
	if c.store != nil && cur.Name != "" {
		if c.store.UpdateBoxStatus(ctx, cur, cur.Status, cur.LastActiveAt) != nil {
			return nil, nil // changed without the lock, or removed
		}
	}
	c.rememberBox(cur)
	return cur, nil
}

// lockAfterChecks locks box key once the checks of other wakes (runningShared)
// have ended. It returns errLockHeld if someone else has the exclusive lock or
// waits for it. The box may run after that, so it has to be looked at again
// first: of many wakes of a paused box, one resumes it and the others share the
// next check.
func (c *ModalClient) lockAfterChecks(ctx context.Context, dir, key string) (unlock func(), err error) {
	mu := c.boxMutex(key)
	select {
	case mu <- struct{}{}:
	default:
		return nil, errLockHeld
	}
	defer func() {
		if err != nil {
			<-mu
		}
	}()

	var done func()
	defer func() {
		if done != nil {
			done()
		}
	}()
	for {
		release, err := tryFileLock(dir, key, false)
		if !errors.Is(err, errLockHeld) {
			return unlockBox(mu, release), nil // release is nil if files cannot be locked here
		}
		if done == nil {
			if done, err = tryFileLock(dir, wantLockKey(key), false); errors.Is(err, errLockHeld) {
				return nil, errLockHeld
			}
		}
		if lockHeld(dir, key) {
			return nil, errLockHeld
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("box %q is busy with another operation: %w", key, ctx.Err())
		case <-time.After(lockPollInterval):
		}
	}
}

// runningWhileSnapshotted returns the current state of box if its sandbox runs
// and nothing about it has to be changed or saved, and nil otherwise or if that
// is not certain.
func (c *ModalClient) runningWhileSnapshotted(ctx context.Context, box *types.Box) *types.Box {
	cur, err := c.foundRunning(ctx, box)
	// If the snapshot ended meanwhile, a pause may have begun, and what is done in
	// the box from now on could miss its snapshot. The lock is free soon anyway.
	if err != nil || !c.beingSnapshotted(boxLockKey(box)) {
		return nil
	}
	return cur
}

// foundRunning returns the current state of box, with a new activity time, if its
// sandbox runs and the record is right about it. It changes nothing. It returns
// nil if there is something to do or to save, and an error if Modal did not say
// whether the sandbox runs.
func (c *ModalClient) foundRunning(ctx context.Context, box *types.Box) (*types.Box, error) {
	cur, err := c.refreshLatestBox(ctx, box)
	if err != nil || cur.SandboxID == "" || cur.Status != types.StatusRunning || needsTunnelRefresh(cur) {
		return nil, nil
	}
	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil, err
	}
	kind := "gpu"
	if cur.IsPersistent() {
		kind = "persistent"
	}
	stop := timing.Start(ctx, "ensure.get_sandbox")
	sb, err := backend.GetSandbox(ctx, cur.SandboxID)
	stop()
	if err != nil {
		if isNotFoundError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("load %s sandbox %s: %w", kind, cur.SandboxID, err)
	}
	if cur.IsPersistent() {
		stop = timing.Start(ctx, "ensure.ready_check")
		err = sb.WaitUntilReady(ctx, readyFastCheckTimeout)
		stop()
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case isNotFoundError(err) || isSandboxPausedError(err):
			return nil, nil
		default:
			return nil, fmt.Errorf("wait for sandbox %s: %w", cur.SandboxID, err)
		}
	} else {
		stop = timing.Start(ctx, "ensure.poll")
		exitCode, err := sb.Poll(ctx)
		stop()
		if exitCode != nil || isNotFoundError(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("poll gpu sandbox %s: %w", cur.SandboxID, err)
		}
	}
	cur.LastActiveAt = time.Now().UTC()
	return cur, nil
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
