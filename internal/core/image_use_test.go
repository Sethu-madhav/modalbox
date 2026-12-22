package core

import (
	"context"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// touchBackend records when an image was last used, as seen while a sandbox is
// being created from it.
type touchBackend struct {
	*imageBackend
	index types.SnapshotImageIndex
	seen  map[string]time.Time
}

func (b *touchBackend) CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error) {
	recs, err := b.index.ListSnapshotImages(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		if r.ImageID == req.Image.ImageID {
			b.seen[r.ImageID] = r.LastUsedAt
		}
	}
	return b.imageBackend.CreateSandbox(ctx, req)
}

func TestImageUseIsNotedBeforeTheSandboxExists(t *testing.T) {
	ctx := context.Background()
	fb := &touchBackend{imageBackend: newImageBackend(), seen: map[string]time.Time{}}
	client, st := newStoreClient(t, fb)
	fb.index = st
	box := createGPUBox(t, client, st, "ml")
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatal(err)
	}
	image := paused.SnapshotImageID
	if recs, err := st.ListSnapshotImages(ctx); err != nil || len(recs) != 1 || recs[0].BoxName != "ml" {
		t.Fatalf("records = %+v, %v", recs, err)
	}

	time.Sleep(5 * time.Millisecond)
	before := time.Now()
	time.Sleep(5 * time.Millisecond)
	if _, err := client.Create(ctx, types.CreateOpts{Name: "fork", Profile: types.ProfileGPU, GPU: "T4", Image: image}); err != nil {
		t.Fatal(err)
	}
	if !fb.seen[image].After(before) {
		t.Errorf("create: last use %v, want after %v", fb.seen[image], before)
	}

	time.Sleep(5 * time.Millisecond)
	before = time.Now()
	time.Sleep(5 * time.Millisecond)
	if _, err := client.EnsureRunning(ctx, paused); err != nil {
		t.Fatal(err)
	}
	if !fb.seen[image].After(before) {
		t.Errorf("wake: last use %v, want after %v", fb.seen[image], before)
	}
}
