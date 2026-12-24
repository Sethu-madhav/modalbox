package boxops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestSourceOfABoxThatStoppedByItself(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	images := map[string]string{"im-saved": "sb-1", "im-pause": "sb-2"}
	for id, sandbox := range images {
		kind := types.ImageKindSaved
		if id == "im-pause" {
			kind = types.ImageKindPause
		}
		if err := st.RecordSnapshotImage(ctx, &types.ImageInfo{ImageID: id, Kind: kind, SandboxID: sandbox, NoExpiry: true}); err != nil {
			t.Fatal(err)
		}
	}
	for name, box := range map[string]*types.Box{
		"stopped": {SandboxID: "sb-1", SnapshotImageID: "im-saved"},
		"paused":  {SandboxID: "sb-2", SnapshotImageID: "im-pause"},
		"legacy":  {SandboxID: "sb-3", SnapshotImageID: "im-unrecorded"},
	} {
		box.Name, box.Status, box.Profile, box.Runtime = name, types.StatusPaused, types.ProfileGPU, types.RuntimeGVisor
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatal(err)
		}
	}

	// Only the box whose last state is missing has to ask Modal.
	for name, want := range map[string]string{"stopped": "", "paused": "im-pause", "legacy": "im-unrecorded"} {
		imageID, box, err := ResolveSource(ctx, name, st)
		if err != nil || imageID != want || (box != nil) != (want == "") {
			t.Errorf("ResolveSource(%s) = (%q, %v, %v), want %q", name, imageID, box, err, want)
		}
	}
	if w := SourceWarning(ctx, st, "stopped", "im-saved"); !strings.Contains(w, "im-saved was taken before that") {
		t.Errorf("warning = %q", w)
	}
	if w := SourceWarning(ctx, st, "paused", "im-pause"); w != "" {
		t.Errorf("warning = %q", w)
	}
	stopped, err := st.GetBox(ctx, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	if w := types.BoxSnapshotWarning(stopped, time.Now()); !strings.Contains(w, "no snapshot of its last state") {
		t.Errorf("box warning = %q", w)
	}
}

type fakeTerminate struct {
	types.LifecycleClient
	err      error
	deadline time.Duration
	got      []string
}

func (f *fakeTerminate) Terminate(ctx context.Context, box *types.Box) error {
	if d, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(d)
	}
	f.got = append(f.got, box.SandboxID)
	return f.err
}

func TestPersistCreatedWhenTheNameIsTaken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	theirs := &types.Box{Name: "b", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusRunning}
	if err := st.CreateBox(ctx, theirs); err != nil {
		t.Fatal(err)
	}
	ours := &types.Box{Name: "b", SandboxID: "sb-2", AuthToken: "2", Status: types.StatusRunning}
	cancel()

	var errOut strings.Builder
	lc := &fakeTerminate{}
	err = PersistCreated(ctx, st, lc, ours, "", &errOut)
	if err == nil || errors.Is(err, types.ErrSandboxLeftRunning) || !strings.Contains(err.Error(), "sb-2 was terminated") {
		t.Errorf("error = %v", err)
	}
	if len(lc.got) != 1 || lc.got[0] != "sb-2" || lc.deadline < time.Minute {
		t.Errorf("terminated %v within %s", lc.got, lc.deadline)
	}
	lc.err = errors.New("unavailable")
	if err := PersistCreated(ctx, st, lc, ours, "", &errOut); !errors.Is(err, types.ErrSandboxLeftRunning) || !strings.Contains(errOut.String(), "sb-2") {
		t.Errorf("error = %v, output %q", err, errOut.String())
	}

	// Removing a box whose name was reused keeps the other box's record.
	ctx = context.Background()
	lc.err = nil
	t.Setenv("MODALBOX_DIR", t.TempDir())
	if err := Remove(ctx, ours, st, lc); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetBox(ctx, "b"); err != nil || got.SandboxID != "sb-1" {
		t.Errorf("record = %+v, %v", got, err)
	}
	if err := Remove(ctx, theirs, st, lc); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetBox(ctx, "b"); !errors.Is(err, types.ErrBoxNotFound) {
		t.Errorf("record still there: %v", err)
	}
}

// A caller that terminates and forgets in two steps must not delete the record of
// a sandbox that was started in between.
func TestForgetKeepsTheRecordOfANewerSandbox(t *testing.T) {
	ctx := context.Background()
	t.Setenv("MODALBOX_DIR", t.TempDir())
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box := &types.Box{Name: "b", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusRunning}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	woken := *box
	woken.SandboxID = "sb-2"
	if err := st.UpdateBox(ctx, &woken); err != nil {
		t.Fatal(err)
	}
	if err := Forget(ctx, box, st); err == nil || !strings.Contains(err.Error(), "sb-2") {
		t.Errorf("error = %v", err)
	}
	if _, err := st.GetBox(ctx, "b"); err != nil {
		t.Errorf("record: %v", err)
	}
	if err := Forget(ctx, &woken, st); err != nil {
		t.Error(err)
	}
}

func TestSaveWokenKeepsASnapshotSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box := &types.Box{Name: "b", SandboxID: "sb-1", AuthToken: "1", TunnelURL: "u", Status: types.StatusRunning, SnapshotImageID: "im-old"}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	snapshotted := *box
	snapshotted.SnapshotImageID = "im-new"
	if err := st.UpdateBox(ctx, &snapshotted); err != nil {
		t.Fatal(err)
	}
	active := *box
	active.LastActiveAt = time.Now().Add(time.Hour)
	if err := SaveWoken(ctx, st, nil, *box, &active); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetBox(ctx, "b"); err != nil || got.SnapshotImageID != "im-new" || !got.LastActiveAt.Equal(active.LastActiveAt) {
		t.Errorf("record = %+v, %v", got, err)
	}
	woken := *box
	woken.SandboxID = "sb-2"
	if err := SaveWoken(ctx, st, nil, *box, &woken); !errors.Is(err, types.ErrBoxConflict) {
		t.Errorf("saving a wake from before the snapshot: %v", err)
	}
	woken.Revision = snapshotted.Revision
	if err := SaveWoken(ctx, st, nil, *box, &woken); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetBox(ctx, "b"); err != nil || got.SandboxID != "sb-2" {
		t.Errorf("record = %+v, %v", got, err)
	}
}

// Every box has its own SSH host key. If a box of this name was removed on
// another machine, the key of that one is still in known_hosts here.
func TestPersistCreatedForgetsTheHostKeyOfAnEarlierBox(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MODALBOX_DIR", dir)
	knownHosts := filepath.Join(dir, "known_hosts")
	const other = "modalbox-other ssh-ed25519 AAAAother\n"
	if err := os.WriteFile(knownHosts, []byte("modalbox-b ssh-ed25519 AAAAold\n"+other), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	box := &types.Box{Name: "b", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusRunning}
	var errOut strings.Builder
	if err := PersistCreated(context.Background(), st, &fakeTerminate{}, box, "", &errOut); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(knownHosts); err != nil || string(got) != other {
		t.Errorf("known_hosts = %q, %v; want only %q", got, err, other)
	}
}

// savingLifecycle saves to st like core.ModalClient, if saves is set. Before the
// call returns, another process uses the box.
type savingLifecycle struct {
	types.LifecycleClient
	st    types.Store
	saves bool
	then  func()
}

func (l *savingLifecycle) PersistsTo(st types.Store) bool { return l.saves && l.st == st }

func (l *savingLifecycle) result(ctx context.Context, box types.Box) (*types.Box, error) {
	if l.saves {
		if err := l.st.UpdateBox(ctx, &box); err != nil {
			return nil, err
		}
	}
	if l.then != nil {
		l.then()
	}
	return &box, nil
}

func (l *savingLifecycle) Pause(ctx context.Context, box *types.Box) (*types.Box, error) {
	paused := *box
	paused.Status, paused.SnapshotImageID = types.StatusPaused, "im-pause"
	return l.result(ctx, paused)
}

func (l *savingLifecycle) EnsureRunning(ctx context.Context, box *types.Box) (*types.Box, error) {
	woken := *box
	woken.Status, woken.SandboxID = types.StatusRunning, "sb-2"
	return l.result(ctx, woken)
}

// Once a pause or wake has given up the box's lock, another process can wake the
// box. Its new sandbox bills, so the record must keep pointing at it.
func TestNothingIsWrittenOverALaterWake(t *testing.T) {
	ctx := context.Background()
	for _, op := range []string{"pause", "wake"} {
		for _, saves := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, client saves %v", op, saves), func(t *testing.T) {
				st, err := store.Open(":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				box := &types.Box{Name: "b", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusRunning}
				if op == "wake" {
					box.Status, box.SnapshotImageID = types.StatusPaused, "im-0"
				}
				if err := st.CreateBox(ctx, box); err != nil {
					t.Fatal(err)
				}
				lc := &savingLifecycle{st: st, saves: saves, then: func() {
					later, err := st.GetBox(ctx, "b")
					if err != nil {
						t.Fatal(err)
					}
					later.Status, later.SandboxID = types.StatusRunning, "sb-later"
					if err := st.UpdateBox(ctx, later); err != nil {
						t.Fatal(err)
					}
				}}
				if op == "pause" {
					_, err = Pause(ctx, box, st, lc)
				} else {
					before := *box
					var woken *types.Box
					if woken, err = lc.EnsureRunning(ctx, box); err == nil {
						err = SaveWoken(ctx, st, lc, before, woken)
					}
				}
				if saves && err != nil || !saves && !errors.Is(err, types.ErrBoxConflict) {
					t.Errorf("error = %v", err)
				}
				if op == "pause" && !saves && !strings.Contains(err.Error(), "--from im-pause") {
					t.Errorf("error %q does not lead to the snapshot", err)
				}
				if got, err := st.GetBox(ctx, "b"); err != nil || got.SandboxID != "sb-later" || got.Status != types.StatusRunning {
					t.Errorf("record = %+v, %v", got, err)
				}
			})
		}
	}
}
