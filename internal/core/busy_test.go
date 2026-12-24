package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// slowSnapshot blocks snapshots until goOn is closed.
type slowSnapshot struct {
	*fakeBackend
	started, goOn chan struct{}
}

type slowSnapshotSandbox struct {
	sandboxHandle
	b slowSnapshot
}

func (b slowSnapshot) GetSandbox(ctx context.Context, id string) (sandboxHandle, error) {
	sb, err := b.fakeBackend.GetSandbox(ctx, id)
	return slowSnapshotSandbox{sb, b}, err
}

func (s slowSnapshotSandbox) SnapshotFilesystem(ctx context.Context, ttl time.Duration) (string, error) {
	s.b.started <- struct{}{}
	<-s.b.goOn
	return s.sandboxHandle.SnapshotFilesystem(ctx, ttl)
}

func TestRunningBoxIsUsableDuringASnapshot(t *testing.T) {
	for name, tc := range map[string]struct {
		opts      types.CreateOpts
		pause     bool // the lock is held by a pause, which must be waited for
		exited    bool // the sandbox has stopped, so the box has to be woken
		sameOwner bool
	}{
		"gpu":                 {opts: types.CreateOpts{Profile: types.ProfileGPU, GPU: "L4"}},
		"gpu, same process":   {opts: types.CreateOpts{Profile: types.ProfileGPU, GPU: "L4"}, sameOwner: true},
		"persistent":          {opts: types.CreateOpts{Profile: types.ProfileDev}},
		"gpu being paused":    {opts: types.CreateOpts{Profile: types.ProfileGPU, GPU: "L4"}, pause: true},
		"gpu that has exited": {opts: types.CreateOpts{Profile: types.ProfileGPU, GPU: "L4"}, exited: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			dir := t.TempDir()
			fb := newFakeBackend()
			slow := slowSnapshot{fb, make(chan struct{}, 1), make(chan struct{})}
			st := openStateDB(t, dir)
			owner, err := NewModalClient(nil, WithStore(st), WithLockDir(dir), withBackend(slow))
			if err != nil {
				t.Fatal(err)
			}
			other := owner
			if !tc.sameOwner {
				if other, err = NewModalClient(nil, WithStore(openStateDB(t, dir)), WithLockDir(dir), withBackend(slow)); err != nil {
					t.Fatal(err)
				}
			}
			tc.opts.Name = "b"
			box, err := owner.Create(ctx, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			box.SnapshotImageID = "im-old"
			if box.IsPersistent() {
				box.SnapshotImageID = ""
			}
			if err := st.CreateBox(ctx, box); err != nil {
				t.Fatal(err)
			}

			busy := make(chan error, 1)
			go func() {
				var err error
				if tc.pause {
					_, err = owner.Pause(ctx, box)
				} else {
					_, err = owner.Snapshot(ctx, box)
				}
				busy <- err
			}()
			<-slow.started
			if tc.exited {
				sb := fb.sandboxes[box.SandboxID]
				sb.mu.Lock()
				sb.terminated = true
				sb.mu.Unlock()
			}

			wctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()
			got, err := other.EnsureRunning(wctx, box)
			if tc.pause || tc.exited {
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "busy") {
					t.Errorf("EnsureRunning = %+v, %v; want it to wait", got, err)
				}
			} else if err != nil || got.SandboxID != box.SandboxID || got.Status != types.StatusRunning {
				t.Errorf("EnsureRunning = %+v, %v", got, err)
			}
			// Ending the sandbox still waits for the snapshot.
			tctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
			if err := other.Terminate(tctx, box); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Terminate error = %v", err)
			}

			close(slow.goOn)
			if err := <-busy; err != nil {
				t.Error(err)
			}
			if rec, err := st.GetBox(ctx, "b"); err != nil || rec.SnapshotImageID != "im-snap-"+box.SandboxID {
				t.Errorf("record = %+v, %v", rec, err)
			}
			if n := len(fb.createReqs); n != 1 {
				t.Errorf("%d sandboxes created", n)
			}
		})
	}
}

// A wake can begin to wait just before the snapshot says that it is one.
func TestWaitingWakeNoticesASnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := openStateDB(t, dir)
	client, err := NewModalClient(nil, WithStore(st), WithLockDir(dir), withBackend(newFakeBackend()))
	if err != nil {
		t.Fatal(err)
	}
	box, err := client.Create(ctx, types.CreateOpts{Name: "b", Profile: types.ProfileGPU, GPU: "L4"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	release, err := client.lockBox(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// Keep what markSnapshotting returns: without it the garbage collector may
	// close the lock file, and that ends the lock.
	marked := make(chan func(), 1)
	defer func() { (<-marked)() }()
	time.AfterFunc(300*time.Millisecond, func() { marked <- client.markSnapshotting(ctx, "b") })
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := client.EnsureRunning(wctx, box); err != nil {
		t.Error(err)
	}
}

func TestWaitIsAnnounced(t *testing.T) {
	ctx := context.Background()
	said := make(chan string, 10)
	client, err := NewModalClient(nil, WithLockDir(t.TempDir()), withBackend(newFakeBackend()), WithWaitNotice(func(msg string) { said <- msg }))
	if err != nil {
		t.Fatal(err)
	}
	box, err := client.Create(ctx, types.CreateOpts{Name: "b", Profile: types.ProfileGPU, GPU: "L4"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.EnsureRunning(ctx, box); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		wait func(ctx context.Context) error
		mark bool
		want string
	}{
		{func(ctx context.Context) error { _, err := client.EnsureRunning(ctx, box); return err }, false, "another modalbox operation"},
		{func(ctx context.Context) error { return client.Terminate(ctx, box) }, true, "a snapshot of it"},
	} {
		release, err := client.lockBox(ctx, "b")
		if err != nil {
			t.Fatal(err)
		}
		done := func() {}
		if tc.mark {
			done = client.markSnapshotting(ctx, "b")
		}
		wctx, cancel := context.WithTimeout(ctx, waitNoticeDelay+500*time.Millisecond)
		if err := tc.wait(wctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v", err)
		}
		cancel()
		done()
		release()
		if len(said) != 1 {
			t.Fatalf("%d notices", len(said))
		}
		if msg := <-said; !strings.Contains(msg, `"b"`) || !strings.Contains(msg, tc.want) {
			t.Errorf("notice = %q", msg)
		}
	}
}
