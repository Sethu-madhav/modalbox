package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// hookBackend runs a function right after what it is named for has happened on
// Modal. An error from it is the result of the call.
type hookBackend struct {
	*imageBackend
	created, snapshotted, terminated func(ctx context.Context) error
}

type hookSandbox struct {
	sandboxHandle
	b *hookBackend
}

func runHook(ctx context.Context, hook func(context.Context) error) error {
	if hook == nil {
		return nil
	}
	return hook(ctx)
}

func (b *hookBackend) CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error) {
	sb, err := b.imageBackend.CreateSandbox(ctx, req)
	if err == nil {
		err = runHook(ctx, b.created)
	}
	return hookSandbox{sb, b}, err
}

func (b *hookBackend) GetSandbox(ctx context.Context, id string) (sandboxHandle, error) {
	sb, err := b.imageBackend.GetSandbox(ctx, id)
	return hookSandbox{sb, b}, err
}

func (s hookSandbox) SnapshotFilesystem(ctx context.Context, ttl time.Duration) (string, error) {
	id, err := s.sandboxHandle.SnapshotFilesystem(ctx, ttl)
	if err == nil {
		err = runHook(ctx, s.b.snapshotted)
	}
	return id, err
}

func (s hookSandbox) Terminate(ctx context.Context, wait bool) (int, error) {
	code, err := s.sandboxHandle.Terminate(ctx, wait)
	if err == nil {
		err = runHook(ctx, s.b.terminated)
	}
	return code, err
}

func newHookedBox(t *testing.T) (*ModalClient, *hookBackend, types.Store, *types.Box) {
	t.Helper()
	fb := &hookBackend{imageBackend: newImageBackend()}
	client, st := newStoreClient(t, fb)
	return client, fb, st, createGPUBox(t, client, st, "ml")
}

// lockedOps are the operations that change Modal first and then save the box.
// during is where another process gets in between.
var lockedOps = []struct {
	name       string
	paused     bool // before
	during     func(*hookBackend) *func(context.Context) error
	run        func(context.Context, *ModalClient, *types.Box) error
	wantStatus types.BoxStatus
}{
	{"pause", false, func(b *hookBackend) *func(context.Context) error { return &b.terminated },
		func(ctx context.Context, c *ModalClient, box *types.Box) error {
			_, err := c.Pause(ctx, box)
			return err
		}, types.StatusPaused},
	{"snapshot", false, func(b *hookBackend) *func(context.Context) error { return &b.snapshotted },
		func(ctx context.Context, c *ModalClient, box *types.Box) error {
			_, err := c.Snapshot(ctx, box)
			return err
		}, types.StatusRunning},
	{"wake", true, func(b *hookBackend) *func(context.Context) error { return &b.created },
		func(ctx context.Context, c *ModalClient, box *types.Box) error {
			_, err := c.EnsureRunning(ctx, box)
			return err
		}, types.StatusRunning},
}

// `modalbox ls --refresh` and `status` hold no lock. What they save while the
// holder of the lock is at work must not make its own save fail.
func TestStatusRefreshDoesNotSpoilALockedSave(t *testing.T) {
	ctx := context.Background()
	for _, op := range lockedOps {
		t.Run(op.name, func(t *testing.T) {
			client, fb, st, box := newHookedBox(t)
			if op.paused {
				if _, err := client.Pause(ctx, box); err != nil {
					t.Fatal(err)
				}
			}
			before := mustGetBox(t, st, "ml")
			seen := mustGetBox(t, st, "ml") // by ls
			refreshed := false
			*op.during(fb) = func(context.Context) error {
				refreshed = true
				if err := st.UpdateBoxStatus(ctx, seen, types.StatusStopped, time.Time{}); err != nil {
					t.Errorf("status refresh: %v", err)
				}
				return nil
			}
			if err := op.run(ctx, client, box); err != nil || !refreshed {
				t.Fatalf("error = %v, refreshed = %v", err, refreshed)
			}
			got := mustGetBox(t, st, "ml")
			if got.Status != op.wantStatus {
				t.Errorf("status = %s, want %s", got.Status, op.wantStatus)
			}
			if op.paused == (got.SandboxID == before.SandboxID) || op.paused != (got.SnapshotImageID == before.SnapshotImageID) || got.SnapshotImageID == "" {
				t.Errorf("sandbox %s -> %s, image %q -> %q", before.SandboxID, got.SandboxID, before.SnapshotImageID, got.SnapshotImageID)
			}

			// What ls saw before is out of date now.
			if err := st.UpdateBoxStatus(ctx, seen, types.StatusStopped, time.Time{}); !errors.Is(err, types.ErrBoxConflict) {
				t.Errorf("late status refresh: %v", err)
			}
		})
	}
}

// An UpdateBox without the lock is older news than the result of a pause,
// snapshot or wake, unless it is about another sandbox.
func TestLockedSaveAfterAConflict(t *testing.T) {
	ctx := context.Background()
	for _, op := range lockedOps {
		for _, otherSandbox := range []bool{false, true} {
			name := op.name
			if otherSandbox {
				name += ", other sandbox"
			}
			t.Run(name, func(t *testing.T) {
				client, fb, st, box := newHookedBox(t)
				if op.paused {
					if _, err := client.Pause(ctx, box); err != nil {
						t.Fatal(err)
					}
				}
				other := mustGetBox(t, st, "ml")
				if otherSandbox {
					other.SandboxID = "sb-other"
				}
				*op.during(fb) = func(context.Context) error { return st.UpdateBox(ctx, other) }

				err := op.run(ctx, client, box)
				got := mustGetBox(t, st, "ml")
				if !otherSandbox {
					if err != nil || got.Status != op.wantStatus || got.SandboxID == other.SandboxID == op.paused || got.SnapshotImageID == "" {
						t.Errorf("error %v, record %+v", err, got)
					}
					return
				}
				if !errors.Is(err, types.ErrBoxConflict) || got.SandboxID != "sb-other" {
					t.Fatalf("error %v, record %+v", err, got)
				}
				if op.paused { // the new sandbox bills and nothing points at it
					fb.mu.Lock()
					defer fb.mu.Unlock()
					for id, sb := range fb.sandboxes {
						if !sb.terminated {
							t.Errorf("sandbox %s still runs", id)
						}
					}
					return
				}
				image := fb.sandboxes[box.SandboxID].snapshotID
				if !strings.Contains(err.Error(), "--from "+image) {
					t.Errorf("error %q does not lead to image %s", err, image)
				}
				if op.name == "pause" != errors.Is(err, types.ErrPausedNotSaved) {
					t.Errorf("error = %v", err)
				}
			})
		}
	}
}

func TestPauseSaysWhereTheFilesAreWhenItCannotSave(t *testing.T) {
	client, fb, st, box := newHookedBox(t)
	client.store = &failingUpdateStore{Store: st, updateErr: errors.New("disk full")}
	_, err := client.Pause(context.Background(), box)
	image := fb.sandboxes[box.SandboxID].snapshotID
	if !errors.Is(err, types.ErrPausedNotSaved) || !strings.Contains(err.Error(), "disk full") || !strings.Contains(err.Error(), "--from "+image) {
		t.Errorf("error = %v", err)
	}
}

type unreadableStore struct {
	types.Store
	err error
}

func (s unreadableStore) GetBox(context.Context, string) (*types.Box, error) { return nil, s.err }

// What this client remembers of a box is no substitute for its record.
func TestPauseAndSnapshotNeedTheRecord(t *testing.T) {
	ctx := context.Background()
	broken := errors.New("database is broken")
	for name, tc := range map[string]struct {
		spoil func(*ModalClient, types.Store) error
		want  error
	}{
		"removed": {func(_ *ModalClient, st types.Store) error { return st.DeleteBox(ctx, "ml") }, types.ErrBoxNotFound},
		"unreadable": {func(c *ModalClient, st types.Store) error {
			c.store = unreadableStore{st, broken}
			return nil
		}, broken},
	} {
		t.Run(name, func(t *testing.T) {
			client, fb, st, box := newHookedBox(t)
			if _, err := client.EnsureRunning(ctx, box); err != nil { // remembers it
				t.Fatal(err)
			}
			if err := tc.spoil(client, st); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Pause(ctx, box); !errors.Is(err, tc.want) {
				t.Errorf("Pause error = %v", err)
			}
			if _, err := client.Snapshot(ctx, box); !errors.Is(err, tc.want) {
				t.Errorf("Snapshot error = %v", err)
			}
			sb := fb.sandboxes[box.SandboxID]
			if sb.snapCalls.Load() != 0 || sb.termCalls.Load() != 0 {
				t.Errorf("%d snapshots, %d terminates", sb.snapCalls.Load(), sb.termCalls.Load())
			}

			// Ending the sandbox works without a record, but still waits for
			// whoever has the box's lock.
			release, err := client.lockBox(ctx, "ml")
			if err != nil {
				t.Fatal(err)
			}
			wctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			if err := client.Terminate(wctx, box); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Terminate of a busy box: %v", err)
			}
			release()
			if err := client.Terminate(ctx, box); err != nil || !sb.terminated {
				t.Errorf("Terminate = %v, terminated = %v", err, sb.terminated)
			}
		})
	}
}

func TestPauseFinishesAfterItsSnapshot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, fb, st, box := newHookedBox(t)
	fb.snapshotted = func(context.Context) error { cancel(); return nil }
	fb.terminated = func(ctx context.Context) error { // as Modal would
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the terminate has no deadline")
		}
		return ctx.Err()
	}
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatal(err)
	}
	got := mustGetBox(t, st, "ml")
	if got.Status != types.StatusPaused || got.SnapshotImageID == "" || got.SnapshotImageID != paused.SnapshotImageID || !got.SnapshotIsFinal() {
		t.Errorf("record = %+v", got)
	}
}

func TestPauseWhenTheSandboxCannotBeTerminated(t *testing.T) {
	ctx := context.Background()
	client, fb, st, box := newHookedBox(t)
	down := errors.New("modal is down")
	fb.terminated = func(context.Context) error {
		fb.sandboxes[box.SandboxID].terminated = false
		return down
	}
	_, err := client.Pause(ctx, box)
	image := fb.sandboxes[box.SandboxID].snapshotID
	if !errors.Is(err, types.ErrSandboxLeftRunning) || !errors.Is(err, down) {
		t.Fatalf("error = %v", err)
	}
	for _, want := range []string{box.SandboxID, `"ml"`, image, "modalbox rm ml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "--force") {
		t.Errorf("error %q suggests --force", err)
	}
	got := mustGetBox(t, st, "ml")
	if got.Status != types.StatusRunning || got.SandboxID != box.SandboxID || got.SnapshotImageID != image {
		t.Errorf("record = %+v", got)
	}

	// The sandbox went on and stopped by itself later. The next wake must not
	// take the snapshot of the failed pause for its last state.
	exitByItself(fb.sandboxes[box.SandboxID], "im-exit")
	woken, err := client.EnsureRunning(ctx, got)
	if err != nil || woken.SourceImageID != "im-exit" {
		t.Errorf("wake = %+v, %v; want it to start from im-exit", woken, err)
	}
}
