package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

var _ types.OlderSnapshotWaker = (*ModalClient)(nil)

// errNoExitSnapshot means that Modal has no exit snapshot of a sandbox and will
// not get one.
var errNoExitSnapshot = errors.New("no exit snapshot")

// findExitSnapshot returns the image Modal took when sb exited. The error is
// the context's, or wraps errNoExitSnapshot when there is none, or
// types.ErrExitSnapshotUnknown when there may be one and asking again can help.
//
// Modal Go SDK v0.12.1 documents SnapshotCreationError as "polling again will
// not produce an Image" and InvalidError as exit snapshots not being enabled for
// the sandbox. NotFoundError means Modal no longer knows the sandbox. Everything
// else, such as TimeoutError (still being taken), internal and transport errors,
// says nothing about whether the snapshot exists.
func findExitSnapshot(ctx context.Context, sb sandboxHandle, timeout time.Duration) (string, error) {
	id, err := sb.ExperimentalGetExitSnapshot(ctx, timeout)
	id = strings.TrimSpace(id)
	switch {
	case err == nil && id != "":
		return id, nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err == nil:
		return "", fmt.Errorf("%w: Modal returned an empty image ID", types.ErrExitSnapshotUnknown)
	case isSnapshotCreationError(err), isInvalidError(err), isNotFoundError(err):
		return "", fmt.Errorf("%w: %w", errNoExitSnapshot, err)
	}
	return "", fmt.Errorf("%w: %w", types.ErrExitSnapshotUnknown, err)
}

func isSnapshotCreationError(err error) bool {
	var value modal.SnapshotCreationError
	var pointer *modal.SnapshotCreationError
	return errors.As(err, &value) || errors.As(err, &pointer)
}

// describeSnapshot names the box's current snapshot image and its age.
func describeSnapshot(box *types.Box) string {
	if info := box.SnapshotInfo; info != nil && info.ImageID == box.SnapshotImageID && !info.CreatedAt.IsZero() {
		return fmt.Sprintf("%s (taken %s)", box.SnapshotImageID, info.CreatedAt.UTC().Format("2006-01-02 15:04Z"))
	}
	return box.SnapshotImageID
}

// wakeUnknownError refuses a wake that could lose work. err comes from
// findExitSnapshot.
func wakeUnknownError(box *types.Box, err error) error {
	remedy := "modalbox knows no older snapshot of the box"
	if box.SnapshotImageID != "" {
		remedy = fmt.Sprintf("if it keeps failing, `modalbox wake %s --accept-older-snapshot` starts from %s and gives up everything changed after that",
			box.Name, describeSnapshot(box))
	}
	return fmt.Errorf("box %q was not woken: its sandbox %s has stopped, and whether Modal saved its last state could not be determined: %w. Run `modalbox wake %s` again in a moment; %s",
		box.Name, box.SandboxID, err, box.Name, remedy)
}

// olderSnapshotWarning says that box continues from a snapshot that may not be
// its last state. err comes from findExitSnapshot.
func olderSnapshotWarning(box *types.Box, sandboxID string, err error) string {
	return fmt.Sprintf("the last state of sandbox %s is not available (%v), so box %q continues from snapshot %s; anything changed after that snapshot was taken is lost",
		sandboxID, err, box.Name, describeSnapshot(box))
}

// WakeFromOlderSnapshot implements types.OlderSnapshotWaker.
func (c *ModalClient) WakeFromOlderSnapshot(ctx context.Context, box *types.Box) (*types.Box, error) {
	return c.WakeWith(ctx, box, WakeOpts{AcceptOlder: true})
}

// savePaused records that box's sandbox no longer runs, even if ctx was
// cancelled. If it cannot, the error says where the files of the box are.
func (c *ModalClient) savePaused(ctx context.Context, box *types.Box) (*types.Box, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.SandboxCleanupTimeout)
	defer cancel()
	box.Status = types.StatusPaused
	c.rememberBox(box)
	if err := c.saveBox(ctx, box, box.SandboxID); err != nil {
		return nil, types.PausedNotSavedError(box, err)
	}
	return box, nil
}

// pauseExited pauses a box whose sandbox already stopped. sb is nil when Modal
// no longer knows the sandbox.
func (c *ModalClient) pauseExited(ctx context.Context, box *types.Box, sb sandboxHandle) (*types.Box, error) {
	var warning string
	touch := box.Status != types.StatusPaused
	if !box.SnapshotIsFinal() {
		id, err := "", fmt.Errorf("%w: Modal no longer knows the sandbox", errNoExitSnapshot)
		if sb != nil {
			stop := timing.Start(ctx, "pause.exit_snapshot")
			id, err = findExitSnapshot(ctx, sb, exitSnapshotTimeout)
			stop()
		}
		switch {
		case err == nil:
			if id != box.SnapshotImageID {
				c.setSnapshot(ctx, box, exitImageInfo(id, box))
			}
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, types.ErrExitSnapshotUnknown):
			// The box costs nothing any more, so pausing it succeeded. Keep
			// the sandbox ID, which wake needs to ask again, and LastActiveAt,
			// from which the exit snapshot's expiry is derived.
			warning = fmt.Sprintf("sandbox %s of box %q had already stopped, and whether Modal saved its last state could not be determined (%v); `modalbox wake %s` asks again",
				box.SandboxID, box.Name, err, box.Name)
			touch = false
		case box.SnapshotImageID == "":
			return nil, fmt.Errorf("%w: gpu sandbox %s already exited with no snapshot image: %w", types.ErrSandboxStopped, box.SandboxID, err)
		default:
			warning = olderSnapshotWarning(box, box.SandboxID, err)
		}
	}
	if touch {
		box.LastActiveAt = time.Now().UTC()
	}
	updated, err := c.savePaused(ctx, box)
	if err != nil {
		return nil, err
	}
	if warning != "" {
		updated.Warning = warning
		c.logWarning(ctx, updated.Name, warning)
	}
	return updated, nil
}
