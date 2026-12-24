package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// removerLifecycle can remove a box under its lock, like the real client. The
// box was woken since the caller read it, so it has the sandbox sb-woken.
type removerLifecycle struct {
	*mockLifecycle
	termErr error
	locked  bool
}

func (l *removerLifecycle) TerminateThen(_ context.Context, box *types.Box, then func(*types.Box, error) error) error {
	l.locked = true
	defer func() { l.locked = false }()
	latest := cloneBox(box)
	latest.SandboxID = "sb-woken"
	return then(latest, l.termErr)
}

type lockCheckStore struct {
	*memStore
	lc        *removerLifecycle
	deleteErr error
	unlocked  int // deletes without the lock
}

func (s *lockCheckStore) DeleteBox(ctx context.Context, name string) error {
	if !s.lc.locked {
		s.unlocked++
	}
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.memStore.DeleteBox(ctx, name)
}

func TestMCPRmForgetsTheBoxUnderItsLock(t *testing.T) {
	t.Setenv("MODALBOX_DIR", t.TempDir())
	const running = "may still be running and billing"
	down, broken := errors.New("modal is down"), errors.New("disk full")
	for name, tc := range map[string]struct {
		termErr, deleteErr error
		force, isErr, kept bool
		want               []string
	}{
		"removed":                {},
		"forced":                 {force: true},
		"not terminated":         {termErr: down, isErr: true, kept: true, want: []string{running, "stays on record", "modal is down"}},
		"not terminated, forced": {termErr: down, force: true, want: []string{running, `"warnings"`, "modal is down"}},
		"record stays":           {deleteErr: broken, isErr: true, kept: true, want: []string{"disk full", "was terminated"}},
		"both fail, forced":      {termErr: down, deleteErr: broken, force: true, isErr: true, kept: true, want: []string{"disk full", running}},
	} {
		lc := &removerLifecycle{mockLifecycle: &mockLifecycle{}, termErr: tc.termErr}
		st := &lockCheckStore{memStore: newMemStore(), lc: lc, deleteErr: tc.deleteErr}
		_ = st.CreateBox(context.Background(), &types.Box{Name: "b", SandboxID: "sb-woken", AuthToken: "one"})
		res := NewServer(st, lc, nil).callTool(context.Background(), "modalbox_rm", json.RawMessage(fmt.Sprintf(`{"name":"b","confirm":true,"force":%v}`, tc.force)))
		text := res.Content[0].Text
		if res.IsError != tc.isErr || !strings.Contains(text, "sb-woken") {
			t.Errorf("%s: error %v: %s", name, res.IsError, text)
		}
		for _, want := range tc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s: answer lacks %q: %s", name, want, text)
			}
		}
		if tc.termErr == nil && strings.Contains(text, running) {
			t.Errorf("%s: %s", name, text)
		}
		if _, err := st.GetBox(context.Background(), "b"); (err == nil) != tc.kept {
			t.Errorf("%s: record kept: %v", name, err == nil)
		}
		if st.unlocked != 0 || lc.terminateCalls != 0 {
			t.Errorf("%s: the record was deleted without the box's lock", name)
		}
	}
}

// Runs wrap the client, which must not hide that it can remove under the lock.
func TestRunsRemoveUnderTheBoxLock(t *testing.T) {
	t.Setenv("MODALBOX_DIR", t.TempDir())
	ctx := context.Background()
	for _, deleteErr := range []error{nil, errors.New("disk full")} {
		lc := &removerLifecycle{mockLifecycle: &mockLifecycle{}}
		st := &lockCheckStore{memStore: newMemStore(), lc: lc, deleteErr: deleteErr}
		deps := batch.Deps{Store: st, Lifecycle: lc}
		boxes := trackBoxes(&deps)
		if _, ok := deps.Lifecycle.(types.BoxRemover); !ok {
			t.Error("the wrapped client is no BoxRemover")
		}
		box := &types.Box{Name: "b", SandboxID: "sb-woken", AuthToken: "one"}
		_ = st.CreateBox(ctx, box)
		boxes.add(box)
		if err := deps.Remove(ctx, box, io.Discard); (err != nil) != (deleteErr != nil) {
			t.Errorf("remove = %v", err)
		}
		if st.unlocked != 0 || lc.terminateCalls != 0 {
			t.Error("the record was deleted without the box's lock")
		}
		// The sandbox is gone in both cases, and nothing in it can be kept.
		if left := boxes.running(); len(left) != 0 {
			t.Errorf("delete error %v: running = %v", deleteErr, left)
		}
		if _, err := deps.Pause(ctx, box); !errors.Is(err, fanout.ErrAlreadyRemoved) {
			t.Errorf("delete error %v: pause = %v", deleteErr, err)
		}
	}
}

// The hook runs before a sandbox is paused or removed, and the tracker still sees
// how that ends.
func TestTrackBoxesCallsBeforeTeardown(t *testing.T) {
	t.Setenv("MODALBOX_DIR", t.TempDir())
	ctx := context.Background()
	lc := &mockLifecycle{}
	st := &lockCheckStore{memStore: newMemStore(), lc: &removerLifecycle{}, deleteErr: errors.New("disk full")}
	var before []string
	deps := batch.Deps{Store: st, Lifecycle: lc, BeforeTeardown: func(_ context.Context, b *types.Box) {
		before = append(before, fmt.Sprintf("%s after %d", b.Name, lc.pauseCalls+lc.terminateCalls))
	}}
	boxes := trackBoxes(&deps)
	for _, name := range []string{"paused", "removed"} {
		box := &types.Box{Name: name, SandboxID: "sb-" + name}
		_ = st.CreateBox(ctx, box)
		boxes.add(box)
	}
	if _, err := deps.Pause(ctx, boxes.find("paused").member.Box); err != nil {
		t.Fatal(err)
	}
	gone := boxes.find("removed").member.Box
	if err := deps.Remove(ctx, gone, io.Discard); err == nil {
		t.Error("the failed removal was reported as done")
	}
	if got := strings.Join(before, ", "); got != "paused after 0, removed after 1" {
		t.Errorf("hook calls: %s", got)
	}
	if left := boxes.running(); len(left) != 0 {
		t.Errorf("running = %v", left)
	}
	if _, err := deps.Pause(ctx, gone); !errors.Is(err, fanout.ErrAlreadyRemoved) {
		t.Errorf("pause = %v, want ErrAlreadyRemoved", err)
	}
}

// Another process saves a snapshot of the running box while it is "woken".
func TestMCPWakeKeepsASnapshotSavedMeanwhile(t *testing.T) {
	for tool, args := range map[string]string{
		"modalbox_wake": `{"name":"b"}`,
		"modalbox_exec": `{"name":"b","command":"true"}`,
	} {
		ctx := context.Background()
		st := newMemStore()
		_ = st.CreateBox(ctx, &types.Box{Name: "b", SandboxID: "sb-b", Status: types.StatusRunning, SnapshotImageID: "im-old"})
		stale := true
		lc := &mockLifecycle{
			ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
				updated := cloneBox(box)
				updated.Warning = "limits were rejected"
				saved := cloneBox(box)
				saved.SnapshotImageID = "im-new"
				return updated, st.UpdateBox(ctx, saved)
			},
			execStreamF: func(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
				if stale {
					stale = false
					return nil, types.ErrSandboxStopped
				}
				return exitPipes("", func(context.Context) (int, error) { return 0, nil }), nil
			},
		}
		res := NewServer(st, lc, nil).callTool(ctx, tool, json.RawMessage(args))
		if res.IsError || lc.ensureCalls != 1 || !strings.Contains(fmt.Sprint(res.Content), "limits were rejected") {
			t.Errorf("%s: %d wakes, answer %+v", tool, lc.ensureCalls, res)
		}
		if box, err := st.GetBox(ctx, "b"); err != nil || box.SnapshotImageID != "im-new" || box.LastActiveAt.IsZero() {
			t.Errorf("%s: record = %+v, %v", tool, box, err)
		}
	}
}
