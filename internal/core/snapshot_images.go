package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var (
	_ types.TTLSnapshotter = (*ModalClient)(nil)
	_ types.ImageDeleter   = (*ModalClient)(nil)
)

// imageDeleterBackend is an optional backend capability.
type imageDeleterBackend interface {
	DeleteImage(ctx context.Context, imageID string) error
}

func (b *modalSDKBackend) DeleteImage(ctx context.Context, imageID string) error {
	return b.client.Images.Delete(ctx, imageID, nil)
}

// DeleteImage permanently deletes a snapshot image on Modal and drops its local
// record. An image that is already gone counts as deleted. It does not check
// whether anything still uses the image; callers must.
func (c *ModalClient) DeleteImage(ctx context.Context, imageID string) error {
	imageID = strings.TrimSpace(imageID)
	if !strings.HasPrefix(imageID, "im-") {
		return fmt.Errorf("%w: %q is not a Modal image ID", types.ErrInvalidConfig, imageID)
	}
	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return err
	}
	deleter, ok := backend.(imageDeleterBackend)
	if !ok {
		return errors.New("deleting images is not available from this Modal backend")
	}
	if err := deleter.DeleteImage(ctx, imageID); err != nil && !isNotFoundError(err) {
		return fmt.Errorf("delete modal image %s: %w", imageID, err)
	}
	if images, ok := c.store.(types.SnapshotImageStore); ok {
		return images.ForgetSnapshotImage(ctx, imageID)
	}
	return nil
}

// takenImageInfo describes an image modalbox just took with SnapshotFilesystem.
// requestedAt is from before the call, so ExpiresAt is never too late.
func takenImageInfo(imageID string, kind types.ImageKind, box *types.Box, requestedAt time.Time, ttl time.Duration) *types.ImageInfo {
	info := &types.ImageInfo{ImageID: imageID, Kind: kind, SandboxID: box.SandboxID, BoxName: box.Name, CreatedAt: requestedAt}
	if ttl == modal.NoExpiryTTL {
		info.NoExpiry = true
	} else {
		info.ExpiresAt = requestedAt.Add(ttl)
	}
	return info
}

// exitImageInfo describes the exit snapshot of box's sandbox. When the sandbox
// exited is not known, only that it was after LastActiveAt, so CreatedAt stays
// unknown and ExpiresAt is the earliest possible expiry.
func exitImageInfo(imageID string, box *types.Box) *types.ImageInfo {
	info := &types.ImageInfo{ImageID: imageID, Kind: types.ImageKindExit, SandboxID: box.SandboxID, BoxName: box.Name}
	if !box.LastActiveAt.IsZero() {
		info.ExpiresAt = box.LastActiveAt.UTC().Add(types.ModalDefaultImageTTL)
	}
	return info
}

// recordImage saves info locally, best effort: losing it only makes the
// image's expiry unknown.
func (c *ModalClient) recordImage(ctx context.Context, info *types.ImageInfo) {
	if images, ok := c.store.(types.SnapshotImageStore); ok {
		_ = images.RecordSnapshotImage(ctx, info)
	}
}

// noteImageUse protects imageID from `modalbox snapshot prune`, possibly run by
// another process, while a sandbox is created from it: only the box record
// written afterwards shows that it is in use. Best effort, like recordImage.
func (c *ModalClient) noteImageUse(ctx context.Context, imageID string) {
	if images, ok := c.store.(types.SnapshotImageIndex); ok && imageID != "" {
		_ = images.TouchSnapshotImage(ctx, imageID)
	}
}

// setSnapshot makes info the box's snapshot, in memory and in the image record.
// The caller persists the box.
func (c *ModalClient) setSnapshot(ctx context.Context, box *types.Box, info *types.ImageInfo) {
	c.recordImage(ctx, info)
	box.SnapshotImageID = info.ImageID
	box.SnapshotInfo = info
}

// adoptExitSnapshot points a box whose sandbox exited by itself at Modal's exit
// snapshot, so its expiry is known and clones start from the latest state. It
// needs a store that supports it. The caller does not hold the box lock; the
// store ignores the update if the box changed meanwhile. Errors are those of
// findExitSnapshot, or nil when the box already has its last state.
func (c *ModalClient) adoptExitSnapshot(ctx context.Context, sb sandboxHandle, box *types.Box) error {
	if box.SnapshotIsFinal() {
		return nil
	}
	id, err := findExitSnapshot(ctx, sb, readyStatusCheckTimeout)
	if err != nil {
		return err
	}
	if images, ok := c.store.(types.SnapshotImageStore); ok && box.Name != "" {
		_, _ = images.AdoptSnapshotImage(ctx, box, exitImageInfo(id, box))
	}
	return nil
}

// isImageGoneError reports whether a create failed because imageID no longer
// exists. A missing secret, volume, or app is also a NotFoundError, so the
// error must name the image. How Modal reports an expired (rather than deleted)
// image is unverified; Images.FromID documents nothing beyond NotFoundError.
func isImageGoneError(err error, imageID string) bool {
	if err == nil || imageID == "" || !strings.Contains(err.Error(), imageID) {
		return false
	}
	if isNotFoundError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "code = notfound") || strings.Contains(msg, "expired")
}

// sourceImageError explains a create that failed because its image is gone.
func sourceImageError(err error, imageID string) error {
	if !isImageGoneError(err, imageID) {
		return err
	}
	return fmt.Errorf("%w: image %s no longer exists on Modal, so no box can be started from it: %w", types.ErrSnapshotExpired, imageID, err)
}

// wakeImageGoneError explains a wake that failed because the box's snapshot is
// gone. older is an earlier snapshot image of the box, if one is known.
func wakeImageGoneError(box *types.Box, info *types.ImageInfo, imageID, older string, now time.Time, err error) error {
	detail := "Modal keeps exit snapshots, and pause snapshots taken by older modalbox versions, for 30 days"
	if info != nil && info.ImageID == imageID {
		switch {
		case info.NoExpiry:
			detail = "it was kept without an expiry, so it was probably deleted"
		case !info.ExpiresAt.IsZero() && now.After(info.ExpiresAt) && info.Kind != types.ImageKindExit:
			detail = "it expired on " + info.ExpiresAt.UTC().Format("2006-01-02")
		}
	}
	remedy := fmt.Sprintf("remove its record with `modalbox rm %s`", box.Name)
	if older != "" && older != imageID {
		remedy = fmt.Sprintf("an older snapshot of it may still exist: `modalbox wake %s --accept-older-snapshot` continues from it, and `modalbox up <new-box> --from %s` starts a new box from it", box.Name, older)
	}
	return fmt.Errorf("%w: box %q cannot be recovered because its snapshot image %s no longer exists on Modal (%s); %s: %w",
		types.ErrSnapshotExpired, box.Name, imageID, detail, remedy, err)
}
