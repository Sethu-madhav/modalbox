package core

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// slowTerminate calls onTerminate before a sandbox is terminated.
type slowTerminate struct {
	*fakeBackend
	onTerminate func()
}

type slowTerminateSandbox struct {
	sandboxHandle
	before func()
}

func (b slowTerminate) GetSandbox(ctx context.Context, id string) (sandboxHandle, error) {
	sb, err := b.fakeBackend.GetSandbox(ctx, id)
	return slowTerminateSandbox{sb, b.onTerminate}, err
}

func (s slowTerminateSandbox) Terminate(ctx context.Context, wait bool) (int, error) {
	s.before()
	return s.sandboxHandle.Terminate(ctx, wait)
}

type slowDelete struct {
	types.Store
	delay time.Duration
}

func (s slowDelete) DeleteBox(ctx context.Context, name string) error {
	time.Sleep(s.delay)
	return s.Store.DeleteBox(ctx, name)
}

func (b *fakeBackend) running() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for id, sb := range b.sandboxes {
		sb.mu.Lock()
		if !sb.terminated {
			ids = append(ids, id)
		}
		sb.mu.Unlock()
	}
	return ids
}

func openStateDB(t *testing.T, dir string) *store.SQLiteStore {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// An SSH client reconnects while the box is being removed.
func TestRemovedBoxIsNotWoken(t *testing.T) {
	for name, tc := range map[string]struct {
		sameProcess bool
		deleteDelay time.Duration // leaves room for the wake before the delete
	}{
		"other process":                 {},
		"other process, slow delete":    {deleteDelay: 400 * time.Millisecond},
		"within a process":              {sameProcess: true},
		"within a process, slow delete": {sameProcess: true, deleteDelay: 400 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			t.Setenv("MODALBOX_DIR", dir)
			fb := newFakeBackend()
			terminating, goOn := make(chan struct{}), make(chan struct{})
			backend := slowTerminate{fb, func() { close(terminating); <-goOn }}
			st := openStateDB(t, dir)
			remover, err := NewModalClient(nil, WithStore(st), WithLockDir(dir), withBackend(backend))
			if err != nil {
				t.Fatal(err)
			}
			waker := remover
			if !tc.sameProcess {
				if waker, err = NewModalClient(nil, WithStore(openStateDB(t, dir)), WithLockDir(dir), withBackend(fb)); err != nil {
					t.Fatal(err)
				}
			}
			box, err := remover.Create(ctx, types.CreateOpts{Name: "gpu", Profile: types.ProfileGPU, GPU: "L4"})
			if err != nil {
				t.Fatal(err)
			}
			box.SnapshotImageID = "im-1"
			if err := st.CreateBox(ctx, box); err != nil {
				t.Fatal(err)
			}

			removed, woken := make(chan error, 1), make(chan error, 1)
			go func() { removed <- boxops.Remove(ctx, box, slowDelete{st, tc.deleteDelay}, remover) }()
			<-terminating
			go func() {
				_, err := waker.EnsureRunning(ctx, box)
				woken <- err
			}()
			time.Sleep(150 * time.Millisecond) // the wake waits for the box
			close(goOn)
			if err := <-removed; err != nil {
				t.Errorf("Remove error = %v", err)
			}
			if err := <-woken; !errors.Is(err, types.ErrBoxNotFound) {
				t.Errorf("EnsureRunning error = %v", err)
			}
			if ids := fb.running(); len(ids) != 0 {
				t.Errorf("still running: %v", ids)
			}
			if _, err := st.GetBox(ctx, "gpu"); !errors.Is(err, types.ErrBoxNotFound) {
				t.Errorf("record: %v", err)
			}
		})
	}
}

// `rm --force` without credentials deletes the record without the box's lock.
func TestWakeOfABoxThatLosesItsRecord(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		replace, terminateFails bool
	}{
		"removed":                     {},
		"removed, cleanup fails":      {terminateFails: true},
		"replaced by another gpu box": {replace: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fb := newFakeBackend()
			st := openStateDB(t, dir)
			var inner sandboxBackend = fb
			if tc.terminateFails {
				inner = terminateFailsBackend{fb}
			}
			other := &types.Box{Name: "gpu", SandboxID: "sb-other", AuthToken: "other", Profile: types.ProfileGPU, Status: types.StatusRunning}
			client, err := NewModalClient(nil, WithStore(st), WithLockDir(dir), withBackend(createHook{inner, func() {
				if err := st.DeleteBox(ctx, "gpu"); err != nil {
					t.Error(err)
				}
				if tc.replace {
					if err := st.CreateBox(ctx, other); err != nil {
						t.Error(err)
					}
				}
			}}))
			if err != nil {
				t.Fatal(err)
			}
			box := &types.Box{Name: "gpu", SnapshotImageID: "im-1", AuthToken: "mine", Profile: types.ProfileGPU, GPU: "L4", Status: types.StatusPaused}
			if err := st.CreateBox(ctx, box); err != nil {
				t.Fatal(err)
			}
			_, err = client.EnsureRunning(ctx, box)
			if !errors.Is(err, types.ErrBoxNotFound) || !strings.Contains(err.Error(), "sb-001") || errors.Is(err, types.ErrSandboxLeftRunning) != tc.terminateFails {
				t.Errorf("error = %v", err)
			}
			if ids := fb.running(); (len(ids) != 0) != tc.terminateFails {
				t.Errorf("still running: %v", ids)
			}
			if got, err := st.GetBox(ctx, "gpu"); tc.replace && (err != nil || got.SandboxID != "sb-other") {
				t.Errorf("the other box's record: %+v, %v", got, err)
			}
		})
	}
}

type createHook struct {
	sandboxBackend
	onCreate func()
}

func (b createHook) CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error) {
	b.onCreate()
	return b.sandboxBackend.CreateSandbox(ctx, req)
}
