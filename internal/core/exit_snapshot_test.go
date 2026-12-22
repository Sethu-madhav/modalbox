package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var errPending = modal.TimeoutError{Exception: "exit snapshot still pending"}

// exitWithError makes sb look like it stopped by itself, with err as the answer
// to a lookup of its exit snapshot.
func exitWithError(sb *fakeSandbox, err error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.terminated = true
	sb.exitSnapshotErr = err
}

// newBoxWithOlderSnapshot returns a box that was snapshotted while it ran, and
// its sandbox.
func newBoxWithOlderSnapshot(t *testing.T) (*ModalClient, *imageBackend, types.Store, *types.Box, *fakeSandbox) {
	t.Helper()
	fb := newImageBackend()
	client, st := newStoreClient(t, fb)
	createGPUBox(t, client, st, "ml")
	if _, err := client.Snapshot(context.Background(), mustGetBox(t, st, "ml")); err != nil {
		t.Fatal(err)
	}
	box := mustGetBox(t, st, "ml")
	if box.SnapshotImageID == "" {
		t.Fatal("no snapshot recorded")
	}
	return client, fb, st, box, fb.sandboxes[box.SandboxID]
}

func TestFindExitSnapshotTellsNoneFromUnknown(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want error
	}{
		{modal.SnapshotCreationError{Exception: "gone"}, errNoExitSnapshot},
		{modal.InvalidError{Exception: "not enabled"}, errNoExitSnapshot},
		{modal.NotFoundError{Exception: "no sandbox"}, errNoExitSnapshot},
		{errPending, types.ErrExitSnapshotUnknown},
		{modal.ExecutionError{Exception: "internal"}, types.ErrExitSnapshotUnknown},
		{errors.New("connection reset"), types.ErrExitSnapshotUnknown},
		{context.DeadlineExceeded, types.ErrExitSnapshotUnknown}, // of one RPC, not of ctx
	} {
		if _, err := findExitSnapshot(context.Background(), &fakeSandbox{exitSnapshotErr: tc.err}, 0); !errors.Is(err, tc.want) || !errors.Is(err, tc.err) {
			t.Errorf("%T: %v, want %v", tc.err, err, tc.want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := findExitSnapshot(ctx, &fakeSandbox{exitSnapshotErr: errPending}, 0); err != context.Canceled {
		t.Errorf("cancelled lookup = %v", err)
	}
}

func TestWakeRefusesToLoseWorkWhenTheLookupFails(t *testing.T) {
	ctx := context.Background()
	client, _, st, box, sb := newBoxWithOlderSnapshot(t)
	exitWithError(sb, errPending)

	_, err := client.EnsureRunning(ctx, box)
	if !errors.Is(err, types.ErrExitSnapshotUnknown) {
		t.Fatalf("wake error = %v", err)
	}
	for _, want := range []string{"modalbox wake ml` again", "--accept-older-snapshot", box.SnapshotImageID} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	got := mustGetBox(t, st, "ml")
	if got.SandboxID != box.SandboxID || got.SnapshotImageID != box.SnapshotImageID || got.Status != types.StatusPaused {
		t.Fatalf("failed wake changed the box: %+v", got)
	}
	if !types.LastStateMissing(got) {
		t.Error("the box does not show that its last state is missing")
	}

	// The next try finds it.
	exitWithError(sb, nil)
	exitByItself(sb, "im-exit")
	woken, err := client.EnsureRunning(ctx, got)
	if err != nil || woken.SourceImageID != "im-exit" || woken.Warning != "" {
		t.Fatalf("second wake = (%+v, %v), want im-exit", woken, err)
	}
}

func TestWakeFromOlderSnapshot(t *testing.T) {
	ctx := context.Background()

	client, _, st, box, sb := newBoxWithOlderSnapshot(t)
	exitWithError(sb, errPending)
	woken, err := client.WakeFromOlderSnapshot(ctx, box)
	if err != nil || woken.SourceImageID != box.SnapshotImageID || woken.SandboxID == box.SandboxID {
		t.Fatalf("wake = (%+v, %v)", woken, err)
	}
	if !strings.Contains(woken.Warning, box.SandboxID) || !strings.Contains(woken.Warning, "is lost") {
		t.Errorf("warning = %q", woken.Warning)
	}
	if w := warningEvents(t, st, "ml"); !strings.Contains(w, box.SandboxID) {
		t.Errorf("events = %q, want the ID of the lost sandbox", w)
	}

	// The last state is used when it can be had.
	client, _, _, box, sb = newBoxWithOlderSnapshot(t)
	exitByItself(sb, "im-exit")
	if woken, err = client.WakeFromOlderSnapshot(ctx, box); err != nil || woken.SourceImageID != "im-exit" || woken.Warning != "" {
		t.Fatalf("wake = (%+v, %v), want im-exit", woken, err)
	}

	// An exit snapshot that is gone.
	client, fb, _, box, sb := newBoxWithOlderSnapshot(t)
	exitByItself(sb, "im-exit")
	fb.gone["im-exit"] = true
	if _, err = client.EnsureRunning(ctx, box); !errors.Is(err, types.ErrSnapshotExpired) || !strings.Contains(err.Error(), "--accept-older-snapshot") {
		t.Fatalf("wake error = %v", err)
	}
	if woken, err = client.WakeFromOlderSnapshot(ctx, box); err != nil || woken.SnapshotImageID != box.SnapshotImageID || woken.Warning == "" {
		t.Fatalf("wake = (%+v, %v), want the older snapshot", woken, err)
	}

	// Nothing older to accept.
	fb = newImageBackend()
	client, st = newStoreClient(t, fb)
	box = createGPUBox(t, client, st, "new")
	exitWithError(fb.sandboxes[box.SandboxID], errPending)
	if _, err = client.WakeFromOlderSnapshot(ctx, box); !errors.Is(err, types.ErrExitSnapshotUnknown) || strings.Contains(err.Error(), "--accept-older-snapshot") {
		t.Fatalf("wake error = %v", err)
	}
	if got := mustGetBox(t, st, "new"); got.Status != types.StatusPaused || got.SandboxID != box.SandboxID {
		t.Errorf("box = %+v, want it paused with its sandbox ID", got)
	}
}

func TestWakeWarnsWhenThereIsNoExitSnapshot(t *testing.T) {
	client, _, _, box, sb := newBoxWithOlderSnapshot(t)
	exitWithError(sb, modal.SnapshotCreationError{Exception: "TIMEOUT"})
	woken, err := client.EnsureRunning(context.Background(), box)
	if err != nil || woken.SourceImageID != box.SnapshotImageID || !strings.Contains(woken.Warning, "is lost") {
		t.Fatalf("wake = (%+v, %v), want the older snapshot and a warning", woken, err)
	}
}

func TestWakeKeepsAskingWhenThePauseSnapshotIsGone(t *testing.T) {
	ctx := context.Background()
	fb := newImageBackend()
	client, st := newStoreClient(t, fb)
	box := createGPUBox(t, client, st, "ml")
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatal(err)
	}
	fb.gone[paused.SnapshotImageID] = true
	exitWithError(fb.sandboxes[box.SandboxID], errPending)
	if _, err := client.EnsureRunning(ctx, paused); !errors.Is(err, types.ErrExitSnapshotUnknown) || strings.Contains(err.Error(), "modalbox rm") {
		t.Fatalf("wake error = %v", err)
	}
}

func TestPauseOfAStoppedBox(t *testing.T) {
	ctx := context.Background()
	client, _, st, box, sb := newBoxWithOlderSnapshot(t)
	exitWithError(sb, errPending)
	paused, err := client.Pause(ctx, box)
	if err != nil || paused.Status != types.StatusPaused || paused.SandboxID != box.SandboxID || paused.Warning == "" {
		t.Fatalf("pause = (%+v, %v)", paused, err)
	}
	if !paused.LastActiveAt.Equal(box.LastActiveAt) {
		t.Error("LastActiveAt moved, which would postpone the expiry of the exit snapshot")
	}

	// Pausing again picks up the last state once Modal has it.
	exitWithError(sb, nil)
	exitByItself(sb, "im-exit")
	paused, err = client.Pause(ctx, mustGetBox(t, st, "ml"))
	if err != nil || paused.SnapshotImageID != "im-exit" || !paused.SnapshotIsFinal() || paused.Warning != "" {
		t.Fatalf("second pause = (%+v, %v), want im-exit", paused, err)
	}

	// No older snapshot: the box is still not lost.
	fb := newImageBackend()
	client, st = newStoreClient(t, fb)
	box = createGPUBox(t, client, st, "new")
	exitWithError(fb.sandboxes[box.SandboxID], errPending)
	if paused, err = client.Pause(ctx, box); err != nil || paused.Status != types.StatusPaused || paused.Warning == "" {
		t.Fatalf("pause = (%+v, %v)", paused, err)
	}
	exitWithError(fb.sandboxes[box.SandboxID], modal.SnapshotCreationError{Exception: "TIMEOUT"})
	if _, err = client.Pause(ctx, mustGetBox(t, st, "new")); !errors.Is(err, types.ErrSandboxStopped) {
		t.Fatalf("pause without any snapshot = %v", err)
	}
}

func TestSnapshotAndStatusOfAStoppedBox(t *testing.T) {
	ctx := context.Background()
	client, _, st, box, sb := newBoxWithOlderSnapshot(t)
	exitWithError(sb, errPending)
	if id, err := client.Snapshot(ctx, box); !errors.Is(err, types.ErrExitSnapshotUnknown) || !strings.Contains(err.Error(), "--from "+box.SnapshotImageID) {
		t.Fatalf("Snapshot = (%q, %v)", id, err)
	}
	exitWithError(sb, modal.SnapshotCreationError{Exception: "TIMEOUT"})
	if id, err := client.Snapshot(ctx, box); err != nil || id != box.SnapshotImageID {
		t.Fatalf("Snapshot = (%q, %v), want the older image", id, err)
	}
	if !types.LastStateMissing(mustGetBox(t, st, "ml")) {
		t.Error("the box does not show that its snapshot is older")
	}

	fb := newImageBackend()
	client, st = newStoreClient(t, fb)
	box = createGPUBox(t, client, st, "new")
	exitWithError(fb.sandboxes[box.SandboxID], errPending)
	if status, err := client.RefreshStatus(ctx, box); err != nil || status != types.StatusPaused {
		t.Errorf("status while the exit snapshot is pending = (%q, %v), want paused", status, err)
	}
	exitWithError(fb.sandboxes[box.SandboxID], modal.SnapshotCreationError{Exception: "TIMEOUT"})
	if status, err := client.RefreshStatus(ctx, box); err != nil || status != types.StatusStopped {
		t.Errorf("status without an exit snapshot = (%q, %v), want stopped", status, err)
	}
}
