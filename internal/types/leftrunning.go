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

// ErrSandboxLeftRunning is wrapped by errors after which a sandbox without a
// local record may still be running and billing.
var ErrSandboxLeftRunning = errors.New("a sandbox may still be running and billing")

// LeftRunningError reports that sandboxID, which has no local record, could not
// be terminated because of err.
func LeftRunningError(sandboxID string, err error) error {
	where := "stop it in the Modal dashboard, or with `modalbox reap` once it is a few minutes old"
	if IsPersistentSandboxID(sandboxID) {
		where = "stop it in the Modal dashboard (`modalbox reap` cannot see persistent sandboxes)"
	}
	return fmt.Errorf("%w: sandbox %s has no local record and could not be terminated (%w); %s", ErrSandboxLeftRunning, sandboxID, err, where)
}
