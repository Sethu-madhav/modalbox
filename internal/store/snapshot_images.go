package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var (
	_ types.SnapshotImageStore = (*SQLiteStore)(nil)
	_ types.SnapshotImageIndex = (*SQLiteStore)(nil)
)

// snapshot_images holds one row per snapshot image modalbox took or found on
// Modal. Images from before this table existed have no row. Empty timestamps
// mean "unknown".
const createSnapshotImagesSQL = `
CREATE TABLE IF NOT EXISTS snapshot_images (
	image_id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	sandbox_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL DEFAULT '',
	no_expiry INTEGER NOT NULL DEFAULT 0,
	box_name TEXT NOT NULL DEFAULT '',
	last_used_at TEXT NOT NULL DEFAULT '',
	keep_image INTEGER NOT NULL DEFAULT 0
);`

// snapshotImageColumns were added after the table first existed.
var snapshotImageColumns = []struct{ name, ddl string }{
	{"box_name", `ALTER TABLE snapshot_images ADD COLUMN box_name TEXT NOT NULL DEFAULT '';`},
	{"last_used_at", `ALTER TABLE snapshot_images ADD COLUMN last_used_at TEXT NOT NULL DEFAULT '';`},
	{"keep_image", `ALTER TABLE snapshot_images ADD COLUMN keep_image INTEGER NOT NULL DEFAULT 0;`},
}

func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return formatTime(t)
}

// RecordSnapshotImage implements types.SnapshotImageStore.
func (s *SQLiteStore) RecordSnapshotImage(ctx context.Context, info *types.ImageInfo) error {
	if info == nil || strings.TrimSpace(info.ImageID) == "" {
		return fmt.Errorf("%w: snapshot image ID is required", types.ErrInvalidConfig)
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO snapshot_images (image_id, kind, sandbox_id, created_at, expires_at, no_expiry, box_name, last_used_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (image_id) DO NOTHING;`,
		info.ImageID, string(info.Kind), info.SandboxID,
		formatOptionalTime(info.CreatedAt), formatOptionalTime(info.ExpiresAt), info.NoExpiry,
		info.BoxName, formatTime(time.Now()))
	if err != nil {
		return fmt.Errorf("record snapshot image %s: %w", info.ImageID, err)
	}
	return nil
}

// ForgetSnapshotImage implements types.SnapshotImageStore.
func (s *SQLiteStore) ForgetSnapshotImage(ctx context.Context, imageID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM snapshot_images WHERE image_id = ?;`, imageID); err != nil {
		return fmt.Errorf("forget snapshot image %s: %w", imageID, err)
	}
	return nil
}

// AdoptSnapshotImage implements types.SnapshotImageStore. The update is one
// conditional statement, so it needs no per-box lock.
func (s *SQLiteStore) AdoptSnapshotImage(ctx context.Context, box *types.Box, info *types.ImageInfo) (bool, error) {
	if err := s.RecordSnapshotImage(ctx, info); err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE boxes SET snapshot_image_id = ?
WHERE name = ? AND sandbox_id = ? AND snapshot_image_id = ?;`,
		info.ImageID, box.Name, box.SandboxID, box.SnapshotImageID)
	if err != nil {
		return false, fmt.Errorf("set snapshot image of box %q: %w", box.Name, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListSnapshotImages implements types.SnapshotImageIndex.
func (s *SQLiteStore) ListSnapshotImages(ctx context.Context) ([]*types.SnapshotImageRecord, error) {
	return s.querySnapshotImages(ctx, "")
}

// GetSnapshotImage implements types.SnapshotImageIndex.
func (s *SQLiteStore) GetSnapshotImage(ctx context.Context, imageID string) (*types.SnapshotImageRecord, error) {
	recs, err := s.querySnapshotImages(ctx, "WHERE image_id = ?", imageID)
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	return recs[0], nil
}

// TouchSnapshotImage implements types.SnapshotImageIndex.
func (s *SQLiteStore) TouchSnapshotImage(ctx context.Context, imageID string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE snapshot_images SET last_used_at = ? WHERE image_id = ?;`, formatTime(time.Now()), imageID); err != nil {
		return fmt.Errorf("note use of snapshot image %s: %w", imageID, err)
	}
	return nil
}

// KeepSnapshotImage implements types.SnapshotImageIndex.
func (s *SQLiteStore) KeepSnapshotImage(ctx context.Context, imageID string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE snapshot_images SET keep_image = 1 WHERE image_id = ?;`, imageID); err != nil {
		return fmt.Errorf("keep snapshot image %s: %w", imageID, err)
	}
	return nil
}

func (s *SQLiteStore) querySnapshotImages(ctx context.Context, where string, args ...any) ([]*types.SnapshotImageRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT image_id, kind, sandbox_id, created_at, expires_at, no_expiry, box_name, last_used_at, keep_image
FROM snapshot_images `+where+`
ORDER BY rowid;`, args...)
	if err != nil {
		return nil, fmt.Errorf("list snapshot images: %w", err)
	}
	defer rows.Close()
	var out []*types.SnapshotImageRecord
	for rows.Next() {
		var rec types.SnapshotImageRecord
		var created, expires, used string
		if err := rows.Scan(&rec.ImageID, &rec.Kind, &rec.SandboxID, &created, &expires, &rec.NoExpiry, &rec.BoxName, &used, &rec.Keep); err != nil {
			return nil, fmt.Errorf("scan snapshot image: %w", err)
		}
		if rec.CreatedAt, err = parseTime(created); err != nil {
			return nil, fmt.Errorf("parse created_at of snapshot image %s: %w", rec.ImageID, err)
		}
		if rec.ExpiresAt, err = parseTime(expires); err != nil {
			return nil, fmt.Errorf("parse expires_at of snapshot image %s: %w", rec.ImageID, err)
		}
		if rec.LastUsedAt, err = parseTime(used); err != nil {
			return nil, fmt.Errorf("parse last_used_at of snapshot image %s: %w", rec.ImageID, err)
		}
		out = append(out, &rec)
	}
	return out, rows.Err()
}

// loadSnapshotImages returns the records of images that boxes or saved
// snapshots refer to.
func (s *SQLiteStore) loadSnapshotImages(ctx context.Context) (map[string]*types.ImageInfo, error) {
	recs, err := s.querySnapshotImages(ctx, "WHERE image_id IN (SELECT snapshot_image_id FROM boxes UNION SELECT image_id FROM snapshots)")
	if err != nil {
		return nil, err
	}
	out := make(map[string]*types.ImageInfo, len(recs))
	for _, rec := range recs {
		out[rec.ImageID] = &rec.ImageInfo
	}
	return out, nil
}

func (s *SQLiteStore) fillSnapshotInfo(ctx context.Context, boxes ...*types.Box) error {
	images, err := s.loadSnapshotImages(ctx)
	if err != nil {
		return err
	}
	for _, b := range boxes {
		if info := images[b.SnapshotImageID]; info != nil {
			cp := *info
			b.SnapshotInfo = &cp
		}
	}
	return nil
}

func (s *SQLiteStore) fillImageInfo(ctx context.Context, snaps ...*types.Snapshot) error {
	images, err := s.loadSnapshotImages(ctx)
	if err != nil {
		return err
	}
	for _, sn := range snaps {
		if info := images[sn.ImageID]; info != nil {
			cp := *info
			sn.ImageInfo = &cp
		}
	}
	return nil
}
