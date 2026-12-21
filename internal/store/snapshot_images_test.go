package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// A database from before snapshot_images existed must open with every image's
// lifetime unknown.
func TestMigrationLeavesOldImagesUnknown(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateBox(ctx, &types.Box{Name: "ml", SandboxID: "sb-1", Status: types.StatusPaused, SnapshotImageID: "im-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSnapshot(ctx, &types.Snapshot{ID: "base", ImageID: "im-2"}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP TABLE snapshot_images;`, `ALTER TABLE boxes DROP COLUMN source_image_id;`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen old database: %v", err)
	}
	defer st.Close()
	box, err := st.GetBox(ctx, "ml")
	if err != nil || box.SnapshotInfo != nil || box.SourceImageID != "" || box.SnapshotImageID != "im-1" {
		t.Errorf("box = (%+v, %v)", box, err)
	}
	snap, err := st.GetSnapshot(ctx, "base")
	if err != nil || snap.ImageInfo != nil {
		t.Errorf("snapshot = (%+v, %v)", snap, err)
	}
}

func TestSnapshotImageRecords(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box := &types.Box{Name: "ml", SandboxID: "sb-1", Status: types.StatusRunning, SourceImageID: "im-0"}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	info := &types.ImageInfo{ImageID: "im-1", Kind: types.ImageKindExit, SandboxID: "sb-1", ExpiresAt: expires}

	adopted, err := st.AdoptSnapshotImage(ctx, &types.Box{Name: "ml", SandboxID: "sb-other"}, info)
	if err != nil || adopted {
		t.Fatalf("adopt for a replaced sandbox = (%v, %v), want false", adopted, err)
	}
	if adopted, err = st.AdoptSnapshotImage(ctx, box, info); err != nil || !adopted {
		t.Fatalf("adopt = (%v, %v), want true", adopted, err)
	}
	// The first record of an image wins.
	if err := st.RecordSnapshotImage(ctx, &types.ImageInfo{ImageID: "im-1", Kind: types.ImageKindSaved, NoExpiry: true}); err != nil {
		t.Fatal(err)
	}
	boxes, err := st.ListBoxes(ctx)
	if err != nil || len(boxes) != 1 {
		t.Fatalf("ListBoxes = (%v, %v)", boxes, err)
	}
	if got := boxes[0]; got.SourceImageID != "im-0" || got.SnapshotInfo == nil || *got.SnapshotInfo != *info {
		t.Errorf("box = %+v info = %+v, want %+v", got, got.SnapshotInfo, info)
	}
	if err := st.ForgetSnapshotImage(ctx, "im-1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetBox(ctx, "ml"); got.SnapshotInfo != nil {
		t.Errorf("info survived ForgetSnapshotImage: %+v", got.SnapshotInfo)
	}
}

func TestDeleteSnapshotByIDKeepsOthersOnSameImage(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, id := range []string{"im-1", "base"} {
		if err := st.CreateSnapshot(ctx, &types.Snapshot{ID: id, ImageID: "im-1"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DeleteSnapshot(ctx, "im-1"); err != nil {
		t.Fatal(err)
	}
	snaps, err := st.ListSnapshots(ctx, "")
	if err != nil || len(snaps) != 1 || snaps[0].ID != "base" {
		t.Errorf("left %+v (%v), want only base", snaps, err)
	}
}
