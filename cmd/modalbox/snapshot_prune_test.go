package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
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

// countingStore counts how often each table is read as a whole, and runs a hook
// after the boxes were read.
type countingStore struct {
	*store.SQLiteStore
	snapshots, boxes, images int
	afterBoxes               func()
}

func (c *countingStore) ListSnapshots(ctx context.Context, box string) ([]*types.Snapshot, error) {
	c.snapshots++
	return c.SQLiteStore.ListSnapshots(ctx, box)
}

func (c *countingStore) ListBoxes(ctx context.Context) ([]*types.Box, error) {
	c.boxes++
	boxes, err := c.SQLiteStore.ListBoxes(ctx)
	if c.afterBoxes != nil {
		c.afterBoxes()
	}
	return boxes, err
}

func (c *countingStore) ListSnapshotImages(ctx context.Context) ([]*types.SnapshotImageRecord, error) {
	c.images++
	return c.SQLiteStore.ListSnapshotImages(ctx)
}

func addUnusedImages(t *testing.T, st *store.SQLiteStore, n int) []string {
	t.Helper()
	var ids []string
	for i := range n {
		id := fmt.Sprintf("im-unused-%03d", i)
		ids = append(ids, id)
		if err := st.RecordSnapshotImage(context.Background(), &types.ImageInfo{ImageID: id, Kind: types.ImageKindPause, NoExpiry: true}); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

func TestSnapshotPruneReadsEachTableOncePerPass(t *testing.T) {
	ctx := context.Background()
	later := time.Now().Add(72 * time.Hour)
	st := &countingStore{SQLiteStore: newPruneStore(t)}
	addUnusedImages(t, st.SQLiteStore, 30)

	if err := runSnapshotPrune(ctx, st, nil, "im-default", pruneTestAge, later, true, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if st.snapshots != 1 || st.boxes != 1 || st.images != 1 {
		t.Errorf("listing read snapshots %d, boxes %d and images %d times", st.snapshots, st.boxes, st.images)
	}

	// With --delete, boxes and snapshots are read again before each delete.
	st.snapshots, st.boxes, st.images = 0, 0, 0
	del := &storeImageDeleter{st: st.SQLiteStore}
	if err := runSnapshotPrune(ctx, st, del, "im-default", pruneTestAge, later, true, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if want := 1 + len(del.deleted); len(del.deleted) != 32 || st.snapshots != want || st.boxes != want || st.images != 1 {
		t.Errorf("deleting %d read snapshots %d, boxes %d and images %d times", len(del.deleted), st.snapshots, st.boxes, st.images)
	}
}

// While one image is being deleted, any other can still be claimed: no image is
// checked before the delete ahead of it has ended.
func TestSnapshotPruneLeavesImagesClaimedDuringOtherDeletes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ids := addUnusedImages(t, st, 20)
	del := &storeImageDeleter{st: st}
	del.before = func(id string) {
		i := slices.Index(ids, id)
		box := &types.Box{Name: fmt.Sprintf("fork-%d", i), SandboxID: "sb-9", Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor, Status: types.StatusRunning, SourceImageID: ids[i+1]}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Error(err)
		}
	}
	if err := runSnapshotPrune(ctx, st, del, "", pruneTestAge, time.Now().Add(72*time.Hour), true, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var want []string
	for i := 0; i < len(ids); i += 2 {
		want = append(want, ids[i])
	}
	if !slices.Equal(del.deleted, want) {
		t.Errorf("deleted = %v, want %v", del.deleted, want)
	}
}

// Another process notes that it starts a sandbox while the check before the
// delete is under way. Its box is not saved yet.
func TestSnapshotPruneSeesUseNotedDuringTheCheck(t *testing.T) {
	ctx := context.Background()
	st := &countingStore{SQLiteStore: newPruneStore(t)}
	st.afterBoxes = func() {
		if st.boxes == 2 { // 1 is the listing, 2 the check of the first image
			info := &types.ImageInfo{ImageID: "im-old", Kind: types.ImageKindPause, CreatedAt: time.Now().Add(71 * time.Hour)}
			if err := errors.Join(st.ForgetSnapshotImage(ctx, "im-old"), st.RecordSnapshotImage(ctx, info)); err != nil {
				t.Error(err)
			}
		}
	}
	del := &storeImageDeleter{st: st.SQLiteStore}
	if err := runSnapshotPrune(ctx, st, del, "im-default", pruneTestAge, time.Now().Add(72*time.Hour), true, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(del.deleted, []string{"im-removed"}) {
		t.Errorf("deleted = %v", del.deleted)
	}
}

// oneImageUsers and pruneByScan are what `snapshot rm` and `snapshot prune` did
// for each image before snapshotImageUsers looked at all of them at once.
func oneImageUsers(imageID, exceptID string, snaps []*types.Snapshot, boxes []*types.Box, defaultImage string) []string {
	var users []string
	for _, s := range snaps {
		if s.ID != exceptID && s.ImageID == imageID {
			users = append(users, fmt.Sprintf("saved snapshot %q", s.ID))
		}
	}
	for _, b := range boxes {
		switch imageID {
		case b.SnapshotImageID:
			users = append(users, fmt.Sprintf("box %q (its current snapshot, until the box is snapshotted or paused again)", b.Name))
		case b.SourceImageID:
			users = append(users, fmt.Sprintf("box %q (started from it)", b.Name))
		}
	}
	if strings.TrimSpace(defaultImage) == imageID {
		users = append(users, "default_image in config.toml")
	}
	return users
}

func pruneByScan(records []*types.SnapshotImageRecord, snaps []*types.Snapshot, boxes []*types.Box, defaultImage string, usedBefore time.Time) *pruneResult {
	current := make(map[string]*types.Box, len(boxes))
	for _, b := range boxes {
		current[b.Name] = b
	}
	res := &pruneResult{Images: []*unusedImage{}}
	for _, rec := range records {
		users := oneImageUsers(rec.ImageID, "", snaps, boxes, defaultImage)
		latest := rec.LatestUse()
		switch {
		case len(users) > 0:
			res.InUse++
		case rec.Keep:
			res.Kept++
		case latest.IsZero() || latest.After(usedBefore):
			res.Recent++
		default:
			res.Images = append(res.Images, &unusedImage{SnapshotImageRecord: *rec, Reason: unusedReason(rec, current)})
		}
	}
	return res
}

// Every kind of reference, at random and often several to one image, has to
// protect the same images as when each image was looked up by itself.
func TestSnapshotImageUsersMatchesLookupPerImage(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	usedBefore := now.Add(-pruneTestAge)
	var inUse, kept, recent, unused int
	for seed := range uint64(12) {
		rng := rand.New(rand.NewPCG(seed, 1))
		path := filepath.Join(t.TempDir(), "state.db")
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		// Half of the images are never referenced; "" is a box without a snapshot.
		image := func() string {
			if n := rng.IntN(24); n > 0 {
				return fmt.Sprintf("im-%d", n)
			}
			return ""
		}
		old := func() time.Time { return now.Add(-time.Duration(50+rng.IntN(1000)) * time.Hour) }
		kinds := []types.ImageKind{types.ImageKindPause, types.ImageKindSaved, types.ImageKindExit}
		for i := 1; i < 48; i++ {
			info := &types.ImageInfo{ImageID: fmt.Sprintf("im-%d", i), Kind: kinds[rng.IntN(len(kinds))], CreatedAt: old(), BoxName: fmt.Sprintf("box-%d", rng.IntN(12))}
			if info.Kind == types.ImageKindExit {
				info.CreatedAt, info.ExpiresAt = time.Time{}, old().Add(types.ModalDefaultImageTTL)
			}
			must(st.RecordSnapshotImage(ctx, info))
			switch rng.IntN(6) {
			case 0: // a create in progress has just noted the use
			case 1: // from before use was tracked, and of unknown age
				_, err := db.Exec(`UPDATE snapshot_images SET last_used_at = '', created_at = '', expires_at = '' WHERE image_id = ?`, info.ImageID)
				must(err)
			case 2: // `snapshot rm --keep-image`
				must(st.KeepSnapshotImage(ctx, info.ImageID))
				fallthrough
			default:
				_, err := db.Exec(`UPDATE snapshot_images SET last_used_at = ? WHERE image_id = ?`, old().Format(time.RFC3339Nano), info.ImageID)
				must(err)
			}
		}
		statuses := []types.BoxStatus{types.StatusRunning, types.StatusPaused}
		for i := range 10 { // running and paused boxes, clones, forks
			must(st.CreateBox(ctx, &types.Box{Name: fmt.Sprintf("box-%d", i), SandboxID: fmt.Sprintf("sb-%d", i), Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor,
				Status: statuses[rng.IntN(len(statuses))], SnapshotImageID: image(), SourceImageID: image()}))
		}
		exceptID := ""
		for i := range 6 { // saved snapshots and prepared recipes
			id := image()
			if id == "" {
				continue
			}
			exceptID = fmt.Sprintf("snap-%d", i)
			must(st.CreateSnapshot(ctx, &types.Snapshot{ID: exceptID, ImageID: id, CreatedAt: now}))
		}
		defaultImage := []string{"", " " + image() + " ", "ubuntu:24.04"}[rng.IntN(3)]

		snaps, err := st.ListSnapshots(ctx, "")
		must(err)
		boxes, err := st.ListBoxes(ctx)
		must(err)
		for _, except := range []string{"", exceptID} {
			all, _, err := snapshotImageUsers(ctx, except, st, defaultImage)
			must(err)
			for i := range 48 {
				id := fmt.Sprintf("im-%d", i)
				if i == 0 {
					id = ""
				}
				want := oneImageUsers(id, except, snaps, boxes, defaultImage)
				if !slices.Equal(all[id], want) {
					t.Fatalf("seed %d: users of %q without %q = %q, want %q", seed, id, except, all[id], want)
				}
			}
		}

		records, err := st.ListSnapshotImages(ctx)
		must(err)
		want := pruneByScan(records, snaps, boxes, defaultImage, usedBefore)
		got, err := findUnusedImages(ctx, st, defaultImage, usedBefore)
		must(err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("seed %d: got %+v, want %+v", seed, got, want)
		}
		listed := map[string]bool{}
		for _, img := range want.Images {
			listed[img.ImageID] = true
		}
		for i := range 60 { // from 48 on there is no record
			id := fmt.Sprintf("im-%d", i)
			ok, err := stillUnused(ctx, st, defaultImage, usedBefore, id)
			must(err)
			if ok != listed[id] {
				t.Fatalf("seed %d: check before the delete of %s = %v, listed = %v", seed, id, ok, listed[id])
			}
		}
		inUse, kept, recent, unused = inUse+want.InUse, kept+want.Kept, recent+want.Recent, unused+len(want.Images)
		db.Close()
		st.Close()
	}
	if inUse == 0 || kept == 0 || recent == 0 || unused == 0 {
		t.Errorf("the states miss a case: %d in use, %d kept, %d recent, %d unused", inUse, kept, recent, unused)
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
