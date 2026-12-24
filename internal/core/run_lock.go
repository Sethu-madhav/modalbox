package core

import (
	"errors"
	"fmt"
)

// ErrRunLocked is returned by LockRun while someone else has the run.
var ErrRunLocked = errors.New("run is locked")

// LockDir is where all modalbox processes that share the state directory keep
// their locks.
func LockDir() (string, error) { return defaultLockDir() }

// LockRun claims the run with this id, below lockDir, without waiting. Whoever
// works on a run or continues it holds the claim. It ends when release is called
// or when this process ends, even if it is killed.
func LockRun(lockDir, runID string) (release func(), err error) {
	// Box names have no "_", so this is never the lock of a box.
	release, err = tryFileLock(lockDir, "run_"+runID, false)
	if errors.Is(err, errLockHeld) {
		return nil, fmt.Errorf("%w: %s", ErrRunLocked, runID)
	}
	return release, err
}
