package types

import (
	"errors"
	"fmt"
	"time"
)

// SandboxCleanupTimeout bounds terminating a sandbox that was just created and
// cannot be kept. It is generous because giving up leaves a sandbox that bills
// and that no local record points at.
const SandboxCleanupTimeout = 2 * time.Minute

// ErrSandboxLeftRunning is wrapped by errors after which a sandbox that should
// have ended may still be running and billing. Most have no local record.
var ErrSandboxLeftRunning = errors.New("a sandbox may still be running and billing")

// ErrPausedNotSaved is wrapped by errors after which a box is paused on Modal,
// but its local record does not say so. The error names what holds its files.
var ErrPausedNotSaved = errors.New("the box was paused, but its record could not be saved")

// PausedNotSavedError reports that box was paused but not saved because of err.
func PausedNotSavedError(box *Box, err error) error {
	files := fmt.Sprintf("its files are in sandbox %s", box.SandboxID)
	if !box.IsPersistent() && box.SnapshotImageID != "" {
		files = fmt.Sprintf("its files are in image %s, from which `modalbox up <new-box> --from %s` starts a box", box.SnapshotImageID, box.SnapshotImageID)
	}
	return fmt.Errorf("%w: box %q, sandbox %s: %w; %s", ErrPausedNotSaved, box.Name, box.SandboxID, err, files)
}

// LeftRunningError reports that sandboxID, which has no local record, could not
// be terminated because of err.
func LeftRunningError(sandboxID string, err error) error {
	where := "stop it in the Modal dashboard, or with `modalbox reap` once it is a few minutes old"
	if IsPersistentSandboxID(sandboxID) {
		where = "stop it in the Modal dashboard (`modalbox reap` cannot see persistent sandboxes)"
	}
	return fmt.Errorf("%w: sandbox %s has no local record and could not be terminated (%w); %s", ErrSandboxLeftRunning, sandboxID, err, where)
}
