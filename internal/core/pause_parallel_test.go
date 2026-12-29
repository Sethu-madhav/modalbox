package core

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// `pause --all` pauses boxes with one client and one store at the same time.
func TestPausingSeveralBoxesAtOnce(t *testing.T) {
	const n = 8
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	backend := slowSnapshot{newFakeBackend(), make(chan struct{}, n), make(chan struct{})}
	client, err := NewModalClient(nil, WithStore(st), WithLockDir(dir), withBackend(backend))
	if err != nil {
		t.Fatal(err)
	}
	boxes := make([]*types.Box, n)
	for i := range boxes {
		box, err := client.Create(ctx, types.CreateOpts{Name: fmt.Sprintf("b%d", i), Profile: types.ProfileGPU, GPU: "L4"})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatal(err)
		}
		boxes[i] = box
	}
	refused := errors.New("no snapshot of b3")
	backend.sandboxes[boxes[3].SandboxID].snapshotErr = refused

	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, box := range boxes {
		wg.Go(func() { _, errs[i] = client.Pause(ctx, box) })
	}
	for range n {
		<-backend.started
	}
	close(backend.goOn) // all are waiting for their snapshot
	wg.Wait()

	for i, box := range boxes {
		got, err := st.GetBox(ctx, box.Name)
		if err != nil {
			t.Fatal(err)
		}
		sb := backend.sandboxes[box.SandboxID]
		if i == 3 {
			if !errors.Is(errs[i], refused) || got.Status != types.StatusRunning || sb.termCalls.Load() != 0 {
				t.Errorf("%s: error %v, status %s, terminated %d times", box.Name, errs[i], got.Status, sb.termCalls.Load())
			}
			continue
		}
		if errs[i] != nil || got.Status != types.StatusPaused || got.SnapshotImageID != "im-snap-"+box.SandboxID || sb.termCalls.Load() != 1 {
			t.Errorf("%s: error %v, status %s, snapshot %q, terminated %d times", box.Name, errs[i], got.Status, got.SnapshotImageID, sb.termCalls.Load())
		}
	}
}
