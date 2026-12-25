package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestSnapshotImageIndexAndMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// The table as it was before images could be pruned.
	for _, q := range []string{
		`DROP TABLE snapshot_images;`,
		`CREATE TABLE snapshot_images (image_id TEXT PRIMARY KEY, kind TEXT NOT NULL, sandbox_id TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT '', expires_at TEXT NOT NULL DEFAULT '', no_expiry INTEGER NOT NULL DEFAULT 0);`,
		`INSERT INTO snapshot_images (image_id, kind, no_expiry) VALUES ('im-old', 'pause', 1);`,
	} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if st, err = Open(path); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()

	start := time.Now().Add(-time.Second)
	if err := st.RecordSnapshotImage(ctx, &types.ImageInfo{ImageID: "im-new", Kind: types.ImageKindSaved, BoxName: "ml"}); err != nil {
		t.Fatal(err)
	}
	list := func() map[string]*types.SnapshotImageRecord {
		t.Helper()
		recs, err := st.ListSnapshotImages(ctx)
		if err != nil || len(recs) != 2 {
			t.Fatalf("ListSnapshotImages = %d, %v", len(recs), err)
		}
		return map[string]*types.SnapshotImageRecord{recs[0].ImageID: recs[0], recs[1].ImageID: recs[1]}
	}
	recs := list()
	if old := recs["im-old"]; !old.LastUsedAt.IsZero() || old.Keep || !old.NoExpiry {
		t.Errorf("migrated record = %+v", old)
	}
	if rec := recs["im-new"]; rec.BoxName != "ml" || rec.LastUsedAt.Before(start) {
		t.Errorf("new record = %+v", rec)
	}
	for _, id := range []string{"im-old", "im-unknown"} {
		if err := st.TouchSnapshotImage(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := st.KeepSnapshotImage(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	old := list()["im-old"]
	if old.LastUsedAt.Before(start) || !old.Keep {
		t.Errorf("touched record = %+v", old)
	}
	if one, err := st.GetSnapshotImage(ctx, "im-old"); err != nil || one == nil || *one != *old {
		t.Errorf("GetSnapshotImage = %+v, %v, want %+v", one, err, old)
	}
	if one, err := st.GetSnapshotImage(ctx, "im-unknown"); err != nil || one != nil {
		t.Errorf("GetSnapshotImage without a record = %+v, %v", one, err)
	}
}
