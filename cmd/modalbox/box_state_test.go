package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newStateStore(t *testing.T, box *types.Box) *store.SQLiteStore {
	t.Helper()
	t.Setenv("MODALBOX_DIR", t.TempDir())
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateBox(context.Background(), box); err != nil {
		t.Fatal(err)
	}
	return st
}

// stateFake changes the record of its box while it is asked for something.
type stateFake struct {
	types.LifecycleClient
	during     func() error
	terminated int
}

func (f *stateFake) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	return types.StatusStopped, f.during()
}

func (f *stateFake) Pause(context.Context, *types.Box) (*types.Box, error) { return nil, f.during() }

func (f *stateFake) Terminate(context.Context, *types.Box) error { f.terminated++; return nil }

func TestLsShowsABoxThatWasWokenMeanwhile(t *testing.T) {
	ctx := context.Background()
	box := &types.Box{Name: "ml", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusRunning}
	st := newStateStore(t, box)
	lc := &stateFake{during: func() error {
		woken := *box
		woken.SandboxID = "sb-2"
		return st.UpdateBox(ctx, &woken)
	}}
	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	refreshBoxesStatus(ctx, boxes, st, lc, time.Now())
	got, err := st.GetBox(ctx, "ml")
	if err != nil || got.Status != types.StatusRunning || got.SandboxID != "sb-2" {
		t.Errorf("record = %+v, %v", got, err)
	}
	if boxes[0].Status != types.StatusRunning || boxes[0].SandboxID != "sb-2" {
		t.Errorf("ls shows %+v", boxes[0])
	}
}

func TestFailedRecipeSetupKeepsTheFiles(t *testing.T) {
	ctx := context.Background()
	r := &recipe.Recipe{Name: "r"}

	// The box is paused, and only its record is wrong. Terminating a persistent
	// sandbox now would delete its disk.
	box := &types.Box{Name: "ml", SandboxID: "sx-1", AuthToken: "1", Status: types.StatusRunning}
	st := newStateStore(t, box)
	lc := &stateFake{during: func() error { return types.PausedNotSavedError(box, errors.New("disk full")) }}
	var out bytes.Buffer
	err := recipeSetupFailed(ctx, lc, st, box, r, errors.New("setup broke"), &out)
	if lc.terminated != 0 {
		t.Error("the paused sandbox was terminated")
	}
	if err == nil || !strings.Contains(err.Error(), "setup broke") || !strings.Contains(err.Error(), "sx-1") {
		t.Errorf("error = %v", err)
	}

	// The pause saved a snapshot but could not end the sandbox.
	box = &types.Box{Name: "ml", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusRunning}
	st = newStateStore(t, box)
	lc = &stateFake{during: func() error {
		saved := *box
		saved.SnapshotImageID = "im-1"
		if err := st.UpdateBox(ctx, &saved); err != nil {
			t.Error(err)
		}
		return types.ErrSandboxLeftRunning
	}}
	out.Reset()
	_ = recipeSetupFailed(ctx, lc, st, box, r, errors.New("setup broke"), &out)
	got, err := st.GetBox(ctx, "ml")
	if err != nil || lc.terminated != 1 || got.Status != types.StatusStopped || got.SnapshotImageID != "im-1" {
		t.Errorf("record = %+v, %v; terminated %d times; output %s", got, err, lc.terminated, &out)
	}
}
