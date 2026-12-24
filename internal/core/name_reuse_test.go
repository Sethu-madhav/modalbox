package core

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Two processes create a box of the same name. The slower one cannot record its
// box and has to terminate its own sandbox, not the recorded one.
func TestTerminateOnlyTouchesTheGivenBox(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	fb := newFakeBackend()
	open := func() (*ModalClient, *store.SQLiteStore) {
		st, err := store.Open(filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		c, err := NewModalClient(nil, WithStore(st), WithLockDir(dir), withBackend(fb))
		if err != nil {
			t.Fatal(err)
		}
		return c, st
	}
	first, st := open()
	second, _ := open()
	opts := types.CreateOpts{Name: "prep", Profile: types.ProfileGPU, GPU: "L4"}
	theirs, err := first.Create(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	ours, err := second.Create(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateBox(ctx, theirs); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateBox(ctx, ours); !errors.Is(err, types.ErrBoxExists) {
		t.Fatalf("second CreateBox error = %v", err)
	}

	// The recorded box may be busy for long, for example with a snapshot.
	release, err := first.lockBox(ctx, "prep")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- second.Terminate(ctx, ours) }()
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Error("Terminate waits for a box it has nothing to do with")
		release()
		err = <-done
	}
	release()
	if err != nil {
		t.Fatal(err)
	}
	if fb.sandboxes[theirs.SandboxID].terminated || !fb.sandboxes[ours.SandboxID].terminated {
		t.Errorf("recorded sandbox terminated = %v, unrecorded sandbox terminated = %v, want only the latter",
			fb.sandboxes[theirs.SandboxID].terminated, fb.sandboxes[ours.SandboxID].terminated)
	}

	// Everything else refuses, and leaves the other box's record alone.
	if _, err := second.EnsureRunning(ctx, ours); !errors.Is(err, errNameReused) {
		t.Errorf("EnsureRunning error = %v", err)
	}
	if _, err := second.Pause(ctx, ours); !errors.Is(err, errNameReused) {
		t.Errorf("Pause error = %v", err)
	}
	if _, err := second.Snapshot(ctx, ours); !errors.Is(err, errNameReused) {
		t.Errorf("Snapshot error = %v", err)
	}
	if got, err := st.GetBox(ctx, "prep"); err != nil || got.SandboxID != theirs.SandboxID || got.Status != types.StatusRunning {
		t.Errorf("record = %+v, %v", got, err)
	}
}

func TestCreateSaysWhenItsCleanupFails(t *testing.T) {
	fb := newFakeBackend()
	fb.nextTunnelsErr = errors.New("no tunnels")
	client, err := NewModalClient(nil, WithDisableFileLock(), withBackend(terminateFailsBackend{fb}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Create(context.Background(), types.CreateOpts{Name: "x", Profile: types.ProfileGPU, GPU: "L4", ExtraPorts: []int{3000}})
	if !errors.Is(err, types.ErrSandboxLeftRunning) || !strings.Contains(err.Error(), "no tunnels") || !strings.Contains(err.Error(), "sb-001") {
		t.Fatalf("Create error = %v", err)
	}
}

type terminateFailsBackend struct{ *fakeBackend }

type terminateFailsSandbox struct{ sandboxHandle }

func (b terminateFailsBackend) CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error) {
	sb, err := b.fakeBackend.CreateSandbox(ctx, req)
	return terminateFailsSandbox{sb}, err
}

func (terminateFailsSandbox) Terminate(context.Context, bool) (int, error) {
	return 0, errors.New("unavailable")
}
