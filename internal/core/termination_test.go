package core

import (
	"context"
	"errors"
	"testing"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newInspectClient(t *testing.T, sb *fakeSandbox) *ModalClient {
	t.Helper()
	fb := newFakeBackend()
	fb.sandboxes[sb.id] = sb
	c, err := NewModalClient(&types.Config{}, WithLockDir(t.TempDir()), withBackend(fb))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestInspectTermination(t *testing.T) {
	code, yes := 137, true
	ended := func(state modal.SandboxState, reason modal.SandboxTerminationReason) *modal.SandboxStatus {
		return &modal.SandboxStatus{State: state, TerminationReason: reason, TerminationReasonName: string(reason), ExitCode: &code, Message: "details",
			IsRunning: state == modal.SandboxStateTerminating}
	}
	for name, tc := range map[string]struct {
		st   *modal.SandboxStatus
		want types.TerminationReason // "" if it has not ended
		none bool                    // nothing is known
	}{
		"preempted":         {st: ended(modal.SandboxStateTerminated, modal.SandboxTerminationReasonPreempted), want: types.TerminationPreempted},
		"being preempted":   {st: ended(modal.SandboxStateTerminating, modal.SandboxTerminationReasonPreempted), want: types.TerminationPreempted},
		"memory limit":      {st: ended(modal.SandboxStateTerminated, modal.SandboxTerminationReasonMemoryLimit), want: types.TerminationMemoryLimit},
		"memory contention": {st: ended(modal.SandboxStateTerminated, modal.SandboxTerminationReasonMemoryContention), want: types.TerminationMemoryContention},
		"memory thrashing":  {st: ended(modal.SandboxStateTerminated, modal.SandboxTerminationReasonMemoryThrashing), want: types.TerminationMemoryThrashing},
		"timeout":           {st: ended(modal.SandboxStateTerminated, modal.SandboxTerminationReasonTimeout), want: types.TerminationTimeout},
		"idle timeout":      {st: ended(modal.SandboxStateTerminated, modal.SandboxTerminationReasonIdleTimeout), want: types.TerminationIdleTimeout},
		"spend limit":       {st: ended(modal.SandboxStateTerminated, modal.SandboxTerminationReasonSpendLimit), want: types.TerminationSpendLimit},
		"reason of the SDK that this table lacks": {st: ended(modal.SandboxStateTerminated, "brand_new"), want: types.TerminationUnknown},
		"running":                {st: &modal.SandboxStatus{State: modal.SandboxStateReady, IsRunning: true}},
		"not yet placed":         {st: &modal.SandboxStatus{State: modal.SandboxStateCreated}},
		"scheduled":              {st: &modal.SandboxStatus{State: modal.SandboxStateScheduled}},
		"new state, running":     {st: &modal.SandboxStatus{State: modal.SandboxStateUnknown, IsRunning: true}},
		"new state, not running": {st: &modal.SandboxStatus{State: modal.SandboxStateUnknown}, none: true},
		"new state, ended":       {st: &modal.SandboxStatus{State: modal.SandboxStateUnknown, TerminatedWithError: &yes}, want: types.TerminationUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			c := newInspectClient(t, &fakeSandbox{id: "sb-1", status: tc.st})
			info, err := c.InspectTermination(context.Background(), &types.Box{Name: "b", SandboxID: "sb-1"})
			switch {
			case err != nil:
				t.Fatal(err)
			case tc.none:
				if info != nil {
					t.Errorf("info = %+v, want nil", info)
				}
			case info == nil || info.Terminated != (tc.want != "") || info.Reason != tc.want:
				t.Errorf("info = %+v, want reason %q", info, tc.want)
			case info.Terminated && (info.RawReason != tc.st.TerminationReasonName || info.ExitCode != tc.st.ExitCode || info.Message != tc.st.Message):
				t.Errorf("info = %+v lacks what Modal said: %+v", info, tc.st)
			}
		})
	}
}

// Every reason of the SDK must have an entry; an unknown one is never replaced.
func TestTerminationReasonsKeepTheirNames(t *testing.T) {
	if len(terminationReasons) != 15 {
		t.Errorf("%d reasons are mapped", len(terminationReasons))
	}
	for sdk, ours := range terminationReasons {
		if string(sdk) != string(ours) {
			t.Errorf("%s is mapped to %s", sdk, ours)
		}
	}
}

func TestInspectTerminationWithoutAnswer(t *testing.T) {
	ctx := context.Background()
	sx := &fakeSandbox{id: "sx-1", persistent: true}
	if info, err := newInspectClient(t, sx).InspectTermination(ctx, &types.Box{SandboxID: "sx-1"}); info != nil || err != nil {
		t.Errorf("persistent: %+v, %v", info, err)
	}
	if n := sx.statusCalls.Load(); n != 0 {
		t.Errorf("asked %d times for the status of a persistent sandbox, which has none", n)
	}

	sb := &fakeSandbox{id: "sb-1", statusErr: modal.InvalidError{Exception: "Status isn't supported"}}
	c := newInspectClient(t, sb)
	for name, box := range map[string]*types.Box{"nil box": nil, "no sandbox": {Name: "b"}, "not supported": {SandboxID: "sb-1"}} {
		if info, err := c.InspectTermination(ctx, box); info != nil || err != nil {
			t.Errorf("%s: %+v, %v", name, info, err)
		}
	}

	sb.statusErr = errors.New("connection reset")
	if info, err := c.InspectTermination(ctx, &types.Box{SandboxID: "sb-1"}); info != nil || err == nil {
		t.Errorf("failed request: %+v, %v; want an error", info, err)
	}
	if _, err := c.InspectTermination(ctx, &types.Box{SandboxID: "sb-gone"}); err == nil {
		t.Error("a sandbox that Modal does not know must be an error")
	}
}
