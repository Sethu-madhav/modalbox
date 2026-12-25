package types

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ImageKind says how a snapshot image came to exist.
type ImageKind string

const (
	// ImageKindPause is the image `modalbox pause` takes before terminating a
	// snapshot-backed box.
	ImageKindPause ImageKind = "pause"
	// ImageKindSaved is an image taken from a live box, for example by
	// `modalbox snapshot` or `modalbox fork`.
	ImageKindSaved ImageKind = "saved"
	// ImageKindExit is the image Modal takes itself when a sandbox exits
	// (enable_exit_snapshot). modalbox cannot choose its lifetime.
	ImageKindExit ImageKind = "exit"
)

// ModalDefaultImageTTL is how long Modal keeps snapshot images unless told
// otherwise. It is the Go SDK v0.12.1 default for SnapshotFilesystem, which
// modalbox used before it asked for images without an expiry, and the retention
// Modal's documentation gives for exit snapshots.
const ModalDefaultImageTTL = 30 * 24 * time.Hour

// SnapshotExpiryWarnWindow is how long before an expiry modalbox warns.
const SnapshotExpiryWarnWindow = 7 * 24 * time.Hour

// ImageInfo is what modalbox knows about a snapshot image on Modal. Modal has
// no API to list snapshots or read their expiry, so this is recorded when the
// image is taken. Images without a record have a nil *ImageInfo; zero times
// mean "unknown".
type ImageInfo struct {
	ImageID   string    `json:"image_id"`
	Kind      ImageKind `json:"kind"`
	SandboxID string    `json:"sandbox_id,omitempty"` // sandbox the image was taken from
	BoxName   string    `json:"box_name,omitempty"`   // box of that sandbox, when recorded
	CreatedAt time.Time `json:"created_at,omitzero"`
	// ExpiresAt is when Modal deletes the image. For ImageKindExit it is the
	// earliest possible time: the sandbox exited at some point after it was
	// last seen active.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	NoExpiry  bool      `json:"no_expiry,omitempty"`
}

// SnapshotImageStore is implemented by stores that keep a local record of the
// snapshot images modalbox knows about. It is separate from Store, and optional.
type SnapshotImageStore interface {
	// RecordSnapshotImage saves info. The first record of an image wins.
	RecordSnapshotImage(ctx context.Context, info *ImageInfo) error
	// ForgetSnapshotImage drops the record of an image deleted from Modal.
	ForgetSnapshotImage(ctx context.Context, imageID string) error
	// AdoptSnapshotImage records info and makes it the snapshot of box, unless
	// box was changed in the meantime (other sandbox or other snapshot).
	AdoptSnapshotImage(ctx context.Context, box *Box, info *ImageInfo) (adopted bool, err error)
}

// SnapshotImageRecord is an ImageInfo with what decides whether the image may
// be deleted.
type SnapshotImageRecord struct {
	ImageInfo
	// LastUsedAt is when the image was recorded or a sandbox was last about to
	// start from it, whichever is later. It is zero for records from before
	// this was tracked.
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
	// Keep is set when the user asked to keep the image without a local
	// snapshot record (`snapshot rm --keep-image`).
	Keep bool `json:"keep,omitempty"`
}

// maxExitDelay bounds how long after LastActiveAt a sandbox with an exit
// snapshot can have stopped: Modal's longest sandbox session.
const maxExitDelay = 24 * time.Hour

// LatestUse returns the latest time the image was known to be created or used,
// or a zero time when nothing is known.
func (r *SnapshotImageRecord) LatestUse() time.Time {
	latest := r.CreatedAt
	if r.Kind == ImageKindExit && !r.ExpiresAt.IsZero() {
		latest = r.ExpiresAt.Add(maxExitDelay - ModalDefaultImageTTL)
	}
	if r.LastUsedAt.After(latest) {
		latest = r.LastUsedAt
	}
	return latest
}

// SnapshotImageIndex is implemented by stores that can list the snapshot images
// they have a record of. It is separate from Store, and optional.
type SnapshotImageIndex interface {
	// ListSnapshotImages returns every record, oldest first.
	ListSnapshotImages(ctx context.Context) ([]*SnapshotImageRecord, error)
	// GetSnapshotImage returns the record of one image, or nil without one.
	GetSnapshotImage(ctx context.Context, imageID string) (*SnapshotImageRecord, error)
	// TouchSnapshotImage notes that a sandbox is about to start from the image.
	// An image without a record is ignored.
	TouchSnapshotImage(ctx context.Context, imageID string) error
	// KeepSnapshotImage sets Keep. An image without a record is ignored.
	KeepSnapshotImage(ctx context.Context, imageID string) error
}

// TTLSnapshotter is an optional LifecycleClient capability: a snapshot of a
// live box that Modal deletes after ttl.
type TTLSnapshotter interface {
	SnapshotWithTTL(ctx context.Context, box *Box, ttl time.Duration) (string, error)
}

// ImageDeleter is an optional LifecycleClient capability: permanently deleting
// a snapshot image on Modal. Deleting an image that is already gone succeeds.
type ImageDeleter interface {
	DeleteImage(ctx context.Context, imageID string) error
}

// ErrExitSnapshotUnknown means that a sandbox stopped and Modal may have saved
// its last state in an exit snapshot, but the lookup failed. Trying again can
// help.
var ErrExitSnapshotUnknown = errors.New("exit snapshot lookup failed")

// BoxRemover is an optional LifecycleClient capability: to remove a box without
// anyone waking it between the end of its sandbox and that of its record.
type BoxRemover interface {
	// TerminateThen is Terminate, but passes the result to then and returns what
	// that returns. No wake, pause or snapshot of the box runs meanwhile. latest
	// is the box that was terminated, which was possibly woken since box was
	// read. If waiting for the box failed, then gets that error, without the
	// protection.
	TerminateThen(ctx context.Context, box *Box, then func(latest *Box, err error) error) error
}

// OlderSnapshotWaker is an optional LifecycleClient capability: EnsureRunning
// for a caller who accepts losing what changed after the box's latest known
// snapshot, when EnsureRunning fails with ErrExitSnapshotUnknown or because the
// exit snapshot is gone. The last state is still used if it can be had.
type OlderSnapshotWaker interface {
	WakeFromOlderSnapshot(ctx context.Context, box *Box) (*Box, error)
}

// SnapshotIsFinal reports whether SnapshotImageID holds the last state of the
// box's current sandbox. It is false while the box runs, when the sandbox exited
// by itself and its exit snapshot was not picked up yet, and when nothing is
// recorded about the image.
func (b *Box) SnapshotIsFinal() bool {
	if b == nil || b.SnapshotInfo == nil || b.SnapshotImageID == "" {
		return false
	}
	info := b.SnapshotInfo
	return info.ImageID == b.SnapshotImageID && info.Kind != ImageKindSaved &&
		info.SandboxID != "" && info.SandboxID == b.SandboxID
}

// imageExpiry is the best known expiry of an image. A zero At with Never unset
// means unknown.
type imageExpiry struct {
	At    time.Time
	Exact bool
	Never bool
}

// expiryOf derives an expiry from info. Without a usable record it assumes
// Modal's default retention from latestCreated, the latest time the image can
// have been created.
func expiryOf(info *ImageInfo, latestCreated time.Time) imageExpiry {
	switch {
	case info != nil && info.NoExpiry:
		return imageExpiry{Never: true}
	case info != nil && !info.ExpiresAt.IsZero():
		return imageExpiry{At: info.ExpiresAt, Exact: info.Kind != ImageKindExit}
	case !latestCreated.IsZero():
		return imageExpiry{At: latestCreated.Add(ModalDefaultImageTTL)}
	}
	return imageExpiry{}
}

// problem describes an expiry that has passed or is within the warning window,
// or returns "".
func (e imageExpiry) problem(now time.Time) (text string, past bool) {
	if e.Never || e.At.IsZero() || e.At.Sub(now) > SnapshotExpiryWarnWindow {
		return "", false
	}
	day := e.At.UTC().Format("2006-01-02")
	past = !now.Before(e.At)
	switch {
	case e.Exact && past:
		return "expired on " + day, past
	case e.Exact:
		return "expires on " + day, past
	case past:
		return "has probably expired (Modal keeps it 30 days, until about " + day + ")", past
	default:
		return "may expire around " + day + " (Modal keeps it 30 days)", past
	}
}

func boxSnapshotExpiry(box *Box) imageExpiry {
	info := box.SnapshotInfo
	if info != nil && box.SandboxID != "" && !box.SnapshotIsFinal() {
		// The sandbox exited by itself after this image was taken. What wake
		// will use is Modal's exit snapshot, about which nothing is recorded.
		info = nil
	}
	return expiryOf(info, box.LastActiveAt)
}

// LastStateMissing reports whether a paused box's sandbox stopped by itself and
// modalbox has no snapshot from after that. Wake asks Modal for one again. A
// snapshot without a record may be the last state, so it does not count.
func LastStateMissing(box *Box) bool {
	if box == nil || box.Status != StatusPaused || box.IsPersistent() || box.SandboxID == "" || box.SnapshotIsFinal() {
		return false
	}
	return box.SnapshotImageID == "" || box.SnapshotInfo != nil
}

// BoxSnapshotWarning returns a warning when a paused box depends on a snapshot
// image that expires within SnapshotExpiryWarnWindow or already has, or when
// its last state is missing, and "" otherwise. Native persistent boxes do not
// depend on a snapshot image.
func BoxSnapshotWarning(box *Box, now time.Time) string {
	if box == nil || box.Status == StatusRunning || box.IsPersistent() {
		return ""
	}
	var text string
	var past bool
	if strings.TrimSpace(box.SnapshotImageID) != "" {
		text, past = boxSnapshotExpiry(box).problem(now)
	}
	if text == "" {
		if !LastStateMissing(box) {
			return ""
		}
		known := "It has no older one."
		if box.SnapshotImageID != "" {
			known = "The one it has, " + box.SnapshotImageID + ", is older."
		}
		return fmt.Sprintf("box %q: its sandbox stopped by itself and modalbox has no snapshot of its last state. %s `modalbox wake %s` asks Modal for it again.", box.Name, known, box.Name)
	}
	if past {
		return fmt.Sprintf("box %q: its pause snapshot %s %s. Try `modalbox wake %s`; if that fails, the box cannot be recovered.", box.Name, box.SnapshotImageID, text, box.Name)
	}
	return fmt.Sprintf("box %q: its pause snapshot %s %s. To keep the box, run `modalbox wake %s` and then `modalbox pause %s`.", box.Name, box.SnapshotImageID, text, box.Name, box.Name)
}

// SavedSnapshotWarning is BoxSnapshotWarning for a saved snapshot.
func SavedSnapshotWarning(snap *Snapshot, now time.Time) string {
	if snap == nil {
		return ""
	}
	text, past := expiryOf(snap.ImageInfo, snap.CreatedAt).problem(now)
	if text == "" {
		return ""
	}
	if past {
		return fmt.Sprintf("saved snapshot %q %s. Take a new one from a running box with `modalbox snapshot <box>`, then `modalbox snapshot rm %s`.", snap.ID, text, snap.ID)
	}
	return fmt.Sprintf("saved snapshot %q %s. To keep it, start a box with `modalbox up <new-box> --from %s` and run `modalbox snapshot <new-box>`.", snap.ID, text, snap.ID)
}

// SnapshotWarnings collects the expiry warnings for boxes and saved snapshots.
func SnapshotWarnings(boxes []*Box, snaps []*Snapshot, now time.Time) []string {
	var out []string
	for _, b := range boxes {
		if w := BoxSnapshotWarning(b, now); w != "" {
			out = append(out, w)
		}
	}
	for _, s := range snaps {
		if w := SavedSnapshotWarning(s, now); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// FormatImageExpiry renders what is recorded about an image's expiry: "never",
// a date, "~" and a date for exit snapshots, or "unknown".
func FormatImageExpiry(info *ImageInfo) string {
	e := expiryOf(info, time.Time{})
	switch {
	case e.Never:
		return "never"
	case e.At.IsZero():
		return "unknown"
	case e.Exact:
		return e.At.UTC().Format("2006-01-02 15:04Z")
	default:
		return "~" + e.At.UTC().Format("2006-01-02")
	}
}
