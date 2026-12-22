package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const pruneTestAge = 48 * time.Hour

// storeImageDeleter drops the local record like ModalClient.DeleteImage, and
// runs a hook before each delete.
type storeImageDeleter struct {
	st      *store.SQLiteStore
	fail    map[string]bool
	deleted []string
	before  func(id string)
}

func (d *storeImageDeleter) DeleteImage(ctx context.Context, id string) error {
	if d.fail[id] {
		return errors.New("modal said no to " + id)
	}
	d.deleted = append(d.deleted, id)
	if d.before != nil {
		d.before(id)
	}
	return d.st.ForgetSnapshotImage(ctx, id)
}

func newPruneStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	taken := time.Now().UTC().Add(-time.Hour)
	for _, info := range []*types.ImageInfo{
		{ImageID: "im-current", BoxName: "ml"},
		{ImageID: "im-source", BoxName: "ml"},
		{ImageID: "im-old", BoxName: "ml", SandboxID: "sb-0"},
		{ImageID: "im-saved", Kind: types.ImageKindSaved, BoxName: "ml"},
		{ImageID: "im-default"},
		{ImageID: "im-removed", BoxName: "gone"},
		{ImageID: "im-kept"},
	} {
		if info.Kind == "" {
			info.Kind = types.ImageKindPause
		}
		info.CreatedAt, info.NoExpiry = taken, true
		if err := st.RecordSnapshotImage(ctx, info); err != nil {
			t.Fatal(err)
		}
	}
	box := &types.Box{Name: "ml", SandboxID: "sb-1", Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor, Status: types.StatusPaused, SnapshotImageID: "im-current", SourceImageID: "im-source"}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	for id, image := range map[string]string{"base": "im-saved", "tmp": "im-kept"} {
		if err := st.CreateSnapshot(ctx, &types.Snapshot{ID: id, ImageID: image, CreatedAt: taken}); err != nil {
			t.Fatal(err)
		}
	}
	// `snapshot rm --keep-image`
	if err := removeSnapshot(ctx, "tmp", st, nil, "", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestSnapshotPruneListsWithoutDeleting(t *testing.T) {
	ctx := context.Background()
	st := newPruneStore(t)

	var out bytes.Buffer
	if err := runSnapshotPrune(ctx, st, nil, "im-default", pruneTestAge, time.Now(), false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No unused snapshot images") || !strings.Contains(out.String(), "4 in use, 2 taken or used within 48h0m0s, 1 kept") {
		t.Errorf("fresh images: %s", out.String())
	}

	out.Reset()
	later := time.Now().Add(72 * time.Hour)
	if err := runSnapshotPrune(ctx, st, nil, "im-default", pruneTestAge, later, false, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"im-old", "box ml (sb-0)", `box "ml" now uses im-current`, "im-removed", `box "gone" was removed`, "2 unused image(s); nothing was deleted", "3d ago"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list misses %q:\n%s", want, out.String())
		}
	}
	for _, protected := range []string{"im-source", "im-saved", "im-default", "im-kept"} {
		if strings.Contains(out.String(), protected) {
			t.Errorf("%s is listed:\n%s", protected, out.String())
		}
	}
	if recs, err := st.ListSnapshotImages(ctx); err != nil || len(recs) != 7 {
		t.Errorf("records after listing = %d, %v", len(recs), err)
	}
}

func TestSnapshotPruneDeletes(t *testing.T) {
	ctx := context.Background()
	st := newPruneStore(t)
	later := time.Now().Add(72 * time.Hour)

	// One failure does not stop the rest and keeps the record.
	del := &storeImageDeleter{st: st, fail: map[string]bool{"im-old": true}}
	var out bytes.Buffer
	err := runSnapshotPrune(ctx, st, del, "im-default", pruneTestAge, later, true, &out)
	if err == nil || !strings.Contains(err.Error(), "im-old") {
		t.Fatalf("error = %v", err)
	}
	if !slices.Equal(del.deleted, []string{"im-removed"}) {
		t.Fatalf("deleted = %v", del.deleted)
	}
	var res pruneResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("%v in %s", err, out.String())
	}
	if len(res.Images) != 2 || res.Images[0].Error == "" || res.Images[0].Deleted || !res.Images[1].Deleted || res.Images[1].Reason == "" {
		t.Errorf("result = %s", out.String())
	}

	// A sandbox started from an image after it was listed protects it.
	st = newPruneStore(t)
	del = &storeImageDeleter{st: st}
	del.before = func(string) {
		box := &types.Box{Name: "fork", SandboxID: "sb-9", Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor, Status: types.StatusRunning, SourceImageID: "im-removed"}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Error(err)
		}
	}
	out.Reset()
	if err := runSnapshotPrune(ctx, st, del, "im-default", pruneTestAge, later, false, &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(del.deleted, []string{"im-old"}) || !strings.Contains(out.String(), "skipped: came into use") || !strings.Contains(out.String(), "Deleted 1 of 2") {
		t.Errorf("deleted = %v\n%s", del.deleted, out.String())
	}
}

func TestSnapshotPruneAge(t *testing.T) {
	cmd := newSnapshotPruneCmd()
	for _, bad := range []string{"10m", "-3d", "soon", ""} {
		cmd.SetArgs([]string{"--older-than", bad})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		if err := cmd.Execute(); !errors.Is(err, types.ErrInvalidConfig) {
			t.Errorf("--older-than %q: %v", bad, err)
		}
	}

	last := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	exit := types.SnapshotImageRecord{ImageInfo: types.ImageInfo{Kind: types.ImageKindExit, ExpiresAt: last.Add(types.ModalDefaultImageTTL)}}
	if got := exit.LatestUse(); !got.Equal(last.Add(24 * time.Hour)) {
		t.Errorf("exit snapshot latest use = %v", got)
	}
	exit.LastUsedAt = last.Add(72 * time.Hour)
	if got := exit.LatestUse(); !got.Equal(exit.LastUsedAt) {
		t.Errorf("used exit snapshot latest use = %v", got)
	}
	if got := (&types.SnapshotImageRecord{ImageInfo: types.ImageInfo{Kind: types.ImageKindExit}}).LatestUse(); !got.IsZero() {
		t.Errorf("unknown latest use = %v", got)
	}
}
