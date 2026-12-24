// Package boxops holds the box operations that combine a Modal call with
// local state: saving a new box, resolving --from, pausing and removing. They
// are shared by the CLI commands and by internal/batch.
package boxops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// ResolveSource resolves --from (<box|snapshot|im-...>) against local state.
// If the source is a Modal image ID, saved snapshot, or paused/stopped box with a
// saved SnapshotImageID, imageID is returned directly. Otherwise boxToSnapshot is
// returned so the caller can take a live snapshot via SnapshotSource.
func ResolveSource(ctx context.Context, from string, st types.Store) (imageID string, boxToSnapshot *types.Box, err error) {
	from = strings.TrimSpace(from)
	if from == "" {
		return "", nil, nil
	}
	if strings.HasPrefix(from, "im-") {
		if len(from) == len("im-") {
			return "", nil, fmt.Errorf("%w: invalid Modal image ID %q", types.ErrInvalidConfig, from)
		}
		return from, nil, nil
	}

	if snap, snapErr := st.GetSnapshot(ctx, from); snapErr == nil && snap != nil {
		imgID := strings.TrimSpace(snap.ImageID)
		if imgID == "" {
			return "", nil, fmt.Errorf("snapshot %q has an empty Modal image ID", snap.ID)
		}
		return imgID, nil, nil
	} else if snapErr != nil && !errors.Is(snapErr, types.ErrSnapshotNotFound) {
		return "", nil, fmt.Errorf("lookup snapshot %q: %w", from, snapErr)
	}

	boxName := types.NormalizeBoxName(from)
	srcBox, boxErr := st.GetBox(ctx, boxName)
	if boxErr != nil {
		if errors.Is(boxErr, types.ErrBoxNotFound) {
			return "", nil, fmt.Errorf("source %q not found as a saved snapshot or box", from)
		}
		return "", nil, fmt.Errorf("lookup source box %q: %w", boxName, boxErr)
	}
	if imgID := StoredSnapshotImage(srcBox); imgID != "" {
		return imgID, nil, nil
	}
	return "", srcBox, nil
}

// StoredSnapshotImage returns the snapshot image a non-running box already has
// on record (e.g. a paused GPU/V1 box, whose pause snapshots the filesystem),
// so cloning from it does not need to wake it. It returns "" when a live
// snapshot is required. Persistent (sx-*) boxes always need a live snapshot:
// native pause never refreshes SnapshotImageID, so any stored image there is
// left over from an earlier `snapshot`/`--from` and may be stale. So may the
// image of a box whose sandbox stopped by itself: taking a snapshot of such a box
// asks Modal for its last state first, without waking it.
func StoredSnapshotImage(box *types.Box) string {
	if box == nil || box.Status == types.StatusRunning || box.IsPersistent() || types.LastStateMissing(box) {
		return ""
	}
	return strings.TrimSpace(box.SnapshotImageID)
}

// SnapshotSource takes a live filesystem snapshot of box for cloning and
// returns its Modal image ID.
func SnapshotSource(ctx context.Context, lifecycle types.LifecycleClient, box *types.Box) (string, error) {
	imageID, err := lifecycle.Snapshot(ctx, box)
	if err != nil {
		return "", fmt.Errorf("snapshot source box %q: %w", box.Name, err)
	}
	imageID = strings.TrimSpace(imageID)
	if imageID == "" {
		return "", fmt.Errorf("snapshot source box %q returned empty image ID", box.Name)
	}
	return imageID, nil
}

// SourceWarning returns a warning when imageID, just returned by SnapshotSource
// for the named box, is not the box's last state, and "" otherwise.
func SourceWarning(ctx context.Context, st types.Store, boxName, imageID string) string {
	box, err := st.GetBox(ctx, boxName)
	if err != nil || box.SnapshotImageID != imageID || !types.LastStateMissing(box) {
		return ""
	}
	return fmt.Sprintf("the sandbox of box %q stopped by itself and Modal has no snapshot of its last state; %s was taken before that", boxName, imageID)
}

// PersistCreated saves a freshly created box and logs its created event. If
// the box cannot be saved, its sandbox is terminated (with a fresh bounded
// context, so a cancelled caller context cannot skip the cleanup) so nothing
// keeps billing without a local record. If that fails too, the error wraps
// types.ErrSandboxLeftRunning.
func PersistCreated(ctx context.Context, st types.Store, lifecycle types.LifecycleClient, box *types.Box, detail string, errOut io.Writer) error {
	if err := st.CreateBox(ctx, box); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.SandboxCleanupTimeout)
		defer cancel()
		if termErr := lifecycle.Terminate(cleanupCtx, box); termErr != nil && !IsGone(termErr) {
			left := types.LeftRunningError(box.SandboxID, termErr)
			fmt.Fprintf(errOut, "Warning: %v\n", left)
			return fmt.Errorf("save box state: %w; %w", err, left)
		}
		return fmt.Errorf("save box state: %w (its sandbox %s was terminated)", err, box.SandboxID)
	}
	// Each box makes its own SSH host key, so one still on record for an earlier
	// box of this name would make ssh refuse to connect.
	forgetHostKey(box)
	_ = st.LogEvent(ctx, box.Name, types.EventCreated, detail)
	return nil
}

var knownHostsMu sync.Mutex

// forgetHostKey drops the box's entry from modalbox's known_hosts. Several boxes
// can be created or removed at once, and each rewrites the whole file.
func forgetHostKey(box *types.Box) {
	knownHosts, err := types.KnownHostsPath()
	if err != nil {
		return
	}
	knownHostsMu.Lock()
	defer knownHostsMu.Unlock()
	_ = ssh.RemoveKnownHost(knownHosts, box.SSHHost())
}

// SaveWoken records updated, which EnsureRunning returned for before, unless
// lifecycle did. If only its activity is new, nothing else is written: while the
// box runs, another process can be saving a snapshot of it, which writing all of
// updated could undo.
func SaveWoken(ctx context.Context, st types.Store, lifecycle types.LifecycleClient, before types.Box, updated *types.Box) error {
	if !types.PersistsTo(lifecycle, st) && (before.SandboxID != updated.SandboxID || before.Status != updated.Status ||
		before.TunnelURL != updated.TunnelURL || !maps.Equal(before.TunnelURLs, updated.TunnelURLs)) {
		return st.UpdateBox(ctx, updated)
	}
	err := st.UpdateBoxStatus(ctx, updated, updated.Status, updated.LastActiveAt)
	if errors.Is(err, types.ErrBoxConflict) {
		return nil // paused or woken again since, which matters more than the activity
	}
	return err
}

// SavePaused records updated, which Pause returned for box, unless lifecycle did.
// It returns the paused box. Like lifecycle.Pause, it must not be cancelled
// halfway, so it ignores that ctx is.
func SavePaused(ctx context.Context, st types.Store, lifecycle types.LifecycleClient, box, updated *types.Box) (*types.Box, error) {
	if updated == nil {
		updated = box
	}
	if updated.Status == "" {
		updated.Status = types.StatusPaused
	}
	if types.PersistsTo(lifecycle, st) {
		return updated, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.SandboxCleanupTimeout)
	defer cancel()
	if err := st.UpdateBox(ctx, updated); err != nil {
		return nil, types.PausedNotSavedError(updated, err)
	}
	return updated, nil
}

// Pause parks the box at $0 and records it as paused. A caller whose user may
// have an SSH session open closes it first (ssh.CloseControlMaster).
func Pause(ctx context.Context, box *types.Box, st types.Store, lifecycle types.LifecycleClient) (*types.Box, error) {
	updated, err := lifecycle.Pause(ctx, box)
	if err == nil {
		updated, err = SavePaused(ctx, st, lifecycle, box, updated)
	}
	if err != nil {
		_ = st.LogEvent(context.WithoutCancel(ctx), box.Name, types.EventError, fmt.Sprintf("pause failed: %v", err))
		return nil, err
	}
	detail := fmt.Sprintf("sandbox=%s", updated.SandboxID)
	if updated.SnapshotImageID != "" {
		detail += " snapshot=" + updated.SnapshotImageID
	}
	_ = st.LogEvent(context.WithoutCancel(ctx), updated.Name, types.EventPaused, detail)
	return updated, nil
}

// Remove terminates the box's sandbox (one that is already gone is fine) and
// forgets the box. When the terminate fails the record is kept, so the box can
// still be found and removed later.
func Remove(ctx context.Context, box *types.Box, st types.Store, lifecycle types.LifecycleClient) error {
	return terminateThen(ctx, box, lifecycle, func(latest *types.Box, err error) error {
		if err != nil && !IsGone(err) {
			return fmt.Errorf("terminate sandbox %s: %w (the box stays on record so that it can be removed later; `modalbox rm --force` drops the record even if the sandbox keeps running)", latest.SandboxID, err)
		}
		return Forget(ctx, latest, st)
	})
}

// ForceRemove is Remove, but forgets the box even when the terminate fails. left
// then tells which sandbox may still be running; it wraps
// types.ErrSandboxLeftRunning.
func ForceRemove(ctx context.Context, box *types.Box, st types.Store, lifecycle types.LifecycleClient) (left, err error) {
	err = terminateThen(ctx, box, lifecycle, func(latest *types.Box, err error) error {
		if err != nil && !IsGone(err) && latest.SandboxID != "" {
			left = types.LeftRunningError(latest.SandboxID, err)
		}
		return Forget(ctx, latest, st)
	})
	return left, err
}

func terminateThen(ctx context.Context, box *types.Box, lifecycle types.LifecycleClient, then func(*types.Box, error) error) error {
	if r, ok := lifecycle.(types.BoxRemover); ok {
		return r.TerminateThen(ctx, box, then)
	}
	return then(box, lifecycle.Terminate(ctx, box))
}

// Forget deletes the box's local record and known_hosts entry without touching
// its sandbox. If the name belongs to another box by now, that one's record,
// which may be the only trace of a running sandbox, is kept. For the same reason
// it fails if the box got a new sandbox since box was read. To end the sandbox
// as well, use Remove or ForceRemove, which keep the box from being woken.
func Forget(ctx context.Context, box *types.Box, st types.Store) error {
	if cur, err := st.GetBox(ctx, box.Name); err == nil {
		if !cur.SameBox(box) {
			return nil
		}
		if cur.SandboxID != box.SandboxID {
			return fmt.Errorf("box %q was woken in the meantime and now has sandbox %s, so it was not removed; remove it again", box.Name, cur.SandboxID)
		}
	}
	if err := st.DeleteBox(ctx, box.Name); err != nil {
		return err
	}
	forgetHostKey(box)
	_ = st.LogEvent(ctx, box.Name, types.EventRemoved, fmt.Sprintf("sandbox=%s", box.SandboxID))
	return nil
}

// ParsePorts parses --port values: integers, repeated or comma-separated.
func ParsePorts(specs []string) ([]int, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	seen := make(map[int]struct{}, len(specs))
	ports := make([]int, 0, len(specs))
	for _, raw := range specs {
		parts := strings.Split(raw, ",")
		for _, part := range parts {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				return nil, fmt.Errorf("%w: invalid --port value %q (expected integer 1-65535)", types.ErrInvalidConfig, raw)
			}
			p, err := strconv.Atoi(trimmed)
			if err != nil || p < 1 || p > 65535 {
				return nil, fmt.Errorf("%w: invalid --port %q (must be an integer between 1 and 65535)", types.ErrInvalidConfig, trimmed)
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			ports = append(ports, p)
		}
	}
	sort.Ints(ports)
	return ports, nil
}

// IsGone reports whether err means the sandbox no longer exists on Modal. It
// does not go by the text: "modal credentials not found" says nothing about the
// sandbox, and core.ModalClient already turns Modal's own not-found into nil.
func IsGone(err error) bool {
	return errors.Is(err, types.ErrBoxNotFound) || errors.Is(err, types.ErrSandboxStopped)
}
