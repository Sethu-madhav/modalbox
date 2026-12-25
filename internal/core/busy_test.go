package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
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

// gatedBackend calls enter at the start of every look at a sandbox.
type gatedBackend struct {
	*fakeBackend
	enter func(ctx context.Context) error
}

func (b gatedBackend) GetSandbox(ctx context.Context, id string) (sandboxHandle, error) {
	if err := b.enter(ctx); err != nil {
		return nil, err
	}
	return b.fakeBackend.GetSandbox(ctx, id)
}

// newRunningBox records a running box and returns a function that makes clients
// for it which share only files, like modalbox processes.
func newRunningBox(t *testing.T, profile types.ProfileName) (*types.Box, *fakeBackend, types.Store, func(sandboxBackend) *ModalClient) {
	t.Helper()
	dir := t.TempDir()
	process := func(b sandboxBackend) *ModalClient {
		client, err := NewModalClient(nil, WithStore(openStateDB(t, dir)), WithLockDir(dir), withBackend(b))
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	fb := newFakeBackend()
	client := process(fb)
	opts := types.CreateOpts{Name: "b", Profile: profile}
	if profile == types.ProfileGPU {
		opts.GPU = "L4"
	}
	box, err := client.Create(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.store.CreateBox(context.Background(), box); err != nil {
		t.Fatal(err)
	}
	return box, fb, client.store, process
}

// Connections to a running box must not queue behind each other: each check here
// ends only after all have begun.
func TestWakesCheckARunningBoxTogether(t *testing.T) {
	const wakes = 8
	for _, profile := range []types.ProfileName{types.ProfileDev, types.ProfileGPU} {
		t.Run(string(profile), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			box, fb, st, process := newRunningBox(t, profile)
			var begun atomic.Int32
			all := make(chan struct{})
			gated := gatedBackend{fb, func(ctx context.Context) error {
				if begun.Add(1) == wakes {
					close(all)
				}
				select {
				case <-all:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			// What a caller read before may be out of date. The activity has to
			// be saved all the same.
			stale := *box
			stale.Status = types.StatusPaused
			before := time.Now().UTC().Add(-time.Second)
			if err := st.UpdateBoxStatus(ctx, box, box.Status, before.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			errs := make(chan error, wakes)
			for range wakes {
				client := process(gated)
				go func() {
					got, err := client.EnsureRunning(ctx, &stale)
					if err == nil && (got.SandboxID != box.SandboxID || got.Status != types.StatusRunning) {
						err = fmt.Errorf("got %+v", got)
					}
					errs <- err
				}()
			}
			for range wakes {
				if err := <-errs; err != nil {
					t.Error(err)
				}
			}
			if rec := mustGetBox(t, st, "b"); rec.Status != types.StatusRunning || rec.LastActiveAt.Before(before) {
				t.Errorf("record = %+v", rec)
			}
			if n := begun.Load(); n != wakes {
				t.Errorf("%d looks at the sandbox, want one per wake", n)
			}
		})
	}
}

func TestManyWakesOfAStoppedBoxStartItOnce(t *testing.T) {
	const wakes = 16
	for name, tc := range map[string]struct {
		profile types.ProfileName
		stop    func(context.Context, *ModalClient, *types.Box, *fakeSandbox) error
	}{
		"persistent, paused": {types.ProfileDev, func(ctx context.Context, c *ModalClient, box *types.Box, _ *fakeSandbox) error {
			_, err := c.Pause(ctx, box)
			return err
		}},
		"persistent, paused without a record": {types.ProfileDev, func(ctx context.Context, _ *ModalClient, _ *types.Box, sb *fakeSandbox) error {
			return sb.ExperimentalPause(ctx)
		}},
		"gpu, paused": {types.ProfileGPU, func(ctx context.Context, c *ModalClient, box *types.Box, _ *fakeSandbox) error {
			_, err := c.Pause(ctx, box)
			return err
		}},
		"gpu, stopped by itself": {types.ProfileGPU, func(ctx context.Context, _ *ModalClient, _ *types.Box, sb *fakeSandbox) error {
			sb.mu.Lock()
			sb.exitSnapshotID = "im-exit"
			sb.mu.Unlock()
			_, err := sb.Terminate(ctx, true)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			box, fb, st, process := newRunningBox(t, tc.profile)
			first := fb.sandboxes[box.SandboxID]
			if err := tc.stop(ctx, process(fb), box, first); err != nil {
				t.Fatal(err)
			}
			first.resumeDelay = 200 * time.Millisecond
			ids := make(chan string, wakes)
			client := process(fb)
			for i := range wakes {
				if i%4 != 0 { // some of them in the same process
					client = process(fb)
				}
				go func(client *ModalClient) {
					got, err := client.EnsureRunning(ctx, box)
					if err != nil {
						t.Error(err)
						got = &types.Box{}
					}
					ids <- got.SandboxID
				}(client)
			}
			rec := <-ids
			for range wakes - 1 {
				if id := <-ids; id != rec {
					t.Errorf("wakes returned sandboxes %q and %q", rec, id)
				}
			}
			if got := mustGetBox(t, st, "b"); got.SandboxID != rec || got.Status != types.StatusRunning {
				t.Errorf("record = %+v, want sandbox %s", got, rec)
			}
			creates, resumes := len(fb.createReqs)-1, int(first.resumeCalls.Load())
			if creates+resumes != 1 {
				t.Errorf("%d creates and %d resumes, want one of them once", creates, resumes)
			}
		})
	}
}

// A check that begins while a pause or a removal waits would make it wait longer,
// and with a steady stream of connections for ever. Here such a check does not
// end before the pause or the removal has.
func TestNewChecksDoNotDelayAPauseOrRemoval(t *testing.T) {
	for name, tc := range map[string]struct {
		run  func(context.Context, *ModalClient, *types.Box) error
		wake string // the error of the wake after it
	}{
		"pause": {func(ctx context.Context, c *ModalClient, box *types.Box) error {
			_, err := c.Pause(ctx, box)
			return err
		}, ""},
		"rm": {func(ctx context.Context, c *ModalClient, box *types.Box) error {
			return c.TerminateThen(ctx, box, func(latest *types.Box, err error) error {
				return errors.Join(err, c.store.DeleteBox(ctx, latest.Name))
			})
		}, "removed"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			box, fb, _, process := newRunningBox(t, types.ProfileDev)
			begun, goOn := make(chan struct{}), make(chan struct{})
			first := process(gatedBackend{fb, func(context.Context) error {
				close(begun)
				<-goOn
				return nil
			}})
			ended := make(chan struct{})
			second := process(gatedBackend{fb, func(ctx context.Context) error {
				select {
				case <-ended:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}})
			other := process(fb)

			wakes := make(chan error, 2)
			go func() { _, err := first.EnsureRunning(ctx, box); wakes <- err }()
			<-begun
			result := make(chan error, 1)
			go func() {
				err := tc.run(ctx, other, box)
				close(ended)
				result <- err
			}()
			for !lockWanted(other.lockDir, "b") {
				if ctx.Err() != nil {
					t.Fatal("nothing says that the lock is wanted")
				}
				time.Sleep(5 * time.Millisecond)
			}
			go func() { _, err := second.EnsureRunning(ctx, box); wakes <- err }()
			// Give the second wake time to begin a check, if it does.
			time.Sleep(3 * lockPollInterval)
			close(goOn)
			if err := <-wakes; err != nil {
				t.Errorf("first wake: %v", err)
			}
			if err := <-result; err != nil {
				t.Errorf("%s: %v", name, err)
			}
			err := <-wakes
			if tc.wake == "" && err != nil || tc.wake != "" && (err == nil || !strings.Contains(err.Error(), tc.wake)) {
				t.Errorf("second wake: %v, want %q", err, tc.wake)
			}
			sb := fb.sandboxes[box.SandboxID]
			if resumes := sb.resumeCalls.Load(); (resumes == 1) != (tc.wake == "") {
				t.Errorf("%d resumes", resumes)
			}
		})
	}
}

// modalbox versions from before the shared check only know the exclusive lock.
func TestSharedCheckAndOlderVersionsExcludeEachOther(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	box, fb, _, process := newRunningBox(t, types.ProfileDev)
	dir := process(fb).lockDir
	var looks atomic.Int32
	client := process(gatedBackend{fb, func(context.Context) error {
		looks.Add(1)
		if release, err := tryFileLock(dir, "b", false); !errors.Is(err, errLockHeld) {
			t.Errorf("an older version got the lock during a check: %v", err)
			if release != nil {
				release()
			}
		}
		return nil
	}})
	older, err := tryFileLock(dir, "b", false)
	if err != nil {
		t.Fatal(err)
	}
	wctx, stop := context.WithTimeout(ctx, 4*lockPollInterval)
	defer stop()
	if _, err := client.EnsureRunning(wctx, box); !errors.Is(err, context.DeadlineExceeded) || looks.Load() != 0 {
		t.Errorf("error = %v after %d looks at the sandbox, want it to wait", err, looks.Load())
	}
	older()
	if _, err := client.EnsureRunning(ctx, box); err != nil || looks.Load() != 1 {
		t.Errorf("error = %v after %d looks at the sandbox", err, looks.Load())
	}
}

// If Modal cannot be reached, asking again with the exclusive lock would only
// make everyone else wait.
func TestFailedCheckOfARunningBoxIsNotRepeated(t *testing.T) {
	box, fb, st, process := newRunningBox(t, types.ProfileGPU)
	var looks atomic.Int32
	client := process(gatedBackend{fb, func(context.Context) error {
		looks.Add(1)
		return errors.New("connection reset")
	}})
	_, err := client.EnsureRunning(context.Background(), box)
	if err == nil || !strings.Contains(err.Error(), "connection reset") || looks.Load() != 1 {
		t.Errorf("error = %v after %d looks at the sandbox", err, looks.Load())
	}
	if rec := mustGetBox(t, st, "b"); rec.Status != types.StatusRunning || rec.SandboxID != box.SandboxID || len(fb.createReqs) != 1 {
		t.Errorf("record = %+v, %d creates", rec, len(fb.createReqs))
	}
}
