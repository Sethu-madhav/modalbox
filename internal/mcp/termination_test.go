package mcp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// inspectingLifecycle can say why a sandbox has ended.
type inspectingLifecycle struct {
	types.LifecycleClient
	inspect func(box *types.Box) (*types.TerminationInfo, error)
}

func (l inspectingLifecycle) InspectTermination(_ context.Context, box *types.Box) (*types.TerminationInfo, error) {
	return l.inspect(box)
}

func TestTerminateObserverForwardsInspectTermination(t *testing.T) {
	want, wantErr := &types.TerminationInfo{Terminated: true, Reason: types.TerminationPreempted}, errors.New("half an answer")
	box := &types.Box{SandboxID: "sb-1"}
	inner := inspectingLifecycle{&mockLifecycle{}, func(b *types.Box) (*types.TerminationInfo, error) {
		if b != box {
			t.Errorf("asked about %+v", b)
		}
		return want, wantErr
	}}
	observer := terminateObserver{LifecycleClient: inner}
	// batch.Run gets the second one, and only sees a types.LifecycleClient.
	for _, lc := range []types.LifecycleClient{observer, trackedLifecycle{terminateObserver: observer}} {
		if got, err := types.InspectTermination(context.Background(), lc, box); got != want || err != wantErr {
			t.Errorf("%T: got %+v, %v", lc, got, err)
		}
	}
	if got, err := types.InspectTermination(context.Background(), terminateObserver{LifecycleClient: &mockLifecycle{}}, box); got != nil || err != nil {
		t.Errorf("client without the capability: %+v, %v", got, err)
	}
}

func TestRunSurvivesPreemption(t *testing.T) {
	h := newRunHarness(t)
	close(h.release)
	ended := map[string]bool{} // only one sandbox at a time, so no lock
	work := h.lc.execStreamF
	h.lc.execStreamF = func(ctx context.Context, box *types.Box, cmd []string, o *types.ExecOpts) (*types.ExecPipes, error) {
		if slices.Contains(cmd, "user-command") && !strings.HasSuffix(box.Name, "-r1") {
			ended[box.Name] = true
			return exitPipes("", func(context.Context) (int, error) { return 137, nil }), nil
		}
		return work(ctx, box, cmd, o)
	}
	h.srv.runs.cfg.Deps.Lifecycle = inspectingLifecycle{h.lc, func(box *types.Box) (*types.TerminationInfo, error) {
		return &types.TerminationInfo{Terminated: ended[box.Name], Reason: types.TerminationPreempted}, nil
	}}
	id := h.start(t, map[string]any{"count": 1, "gpu": "L4", "collect_dir": h.dir})
	st := h.waitDone(t, id)
	if st["state"] != runSucceeded || st["may_still_be_billed"] != nil {
		t.Fatalf("status = %v", st)
	}
	boxes := st["sandboxes"].([]any)
	lost := boxes[0].(map[string]any)
	if len(boxes) != 2 || lost["termination_reason"] != "preempted" || lost["replaced_by"] != "run-"+id+"-0-r1" || lost["status"] != "removed" {
		t.Errorf("sandboxes = %v", boxes)
	}
	h.requireNoneLeft(t)
}

// If Modal has no disk of a sandbox that ended, there is nothing left to keep, and
// its record must not stay as if it held the output.
func TestRunForgetsEndedSandboxWithoutDisk(t *testing.T) {
	h := newRunHarness(t)
	close(h.release)
	ended := false
	work := h.lc.execStreamF
	h.lc.execStreamF = func(ctx context.Context, box *types.Box, cmd []string, o *types.ExecOpts) (*types.ExecPipes, error) {
		if ended = ended || slices.Contains(cmd, "modalbox-run-collect"); ended {
			return nil, errors.New("the task is not running")
		}
		return work(ctx, box, cmd, o)
	}
	h.srv.runs.cfg.Deps.Lifecycle = noDisk{inspectingLifecycle{h.lc, func(*types.Box) (*types.TerminationInfo, error) {
		return &types.TerminationInfo{Terminated: ended, Reason: types.TerminationPreempted}, nil
	}}}
	st := h.waitDone(t, h.start(t, map[string]any{"count": 1, "gpu": "L4", "collect_dir": h.dir}))
	box := st["sandboxes"].([]any)[0].(map[string]any)
	if st["state"] != runFailed || box["status"] != "removed" || box["unsaved_output"] != nil || st["may_still_be_billed"] != nil {
		t.Errorf("status = %v", st)
	}
	h.requireNoneLeft(t)
}

type noDisk struct{ inspectingLifecycle }

func (noDisk) Pause(context.Context, *types.Box) (*types.Box, error) {
	return nil, types.ErrSandboxStopped
}
