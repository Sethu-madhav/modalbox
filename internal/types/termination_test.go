package types

import (
	"context"
	"strings"
	"testing"
)

func TestTerminationInfoClassification(t *testing.T) {
	for reason, want := range map[TerminationReason]struct {
		summary              string
		infra, oom, replaced bool
	}{
		TerminationPreempted:         {"preempted", true, false, true},
		TerminationPlatformError:     {"platform error", true, false, true},
		TerminationMemoryContention:  {"out of memory (host contention)", true, true, true},
		TerminationMemoryLimit:       {"out of memory", false, true, true},
		TerminationMemoryThrashing:   {"out of memory (thrashing)", false, true, true},
		TerminationTimeout:           {"max runtime exceeded", false, false, false},
		TerminationIdleTimeout:       {"idle timeout", false, false, false},
		TerminationSpendLimit:        {"spend limit reached", false, false, false},
		TerminationSchedulingTimeout: {"scheduling timeout", false, false, false},
		TerminationAppStopped:        {"app stopped", false, false, false},
		TerminationSecurityPolicy:    {"security policy violation", false, false, false},
		TerminationUserTerminated:    {"terminated by user", false, false, false},
		TerminationStartFailed:       {"sandbox failed to start", false, false, false},
		TerminationExited:            {"sandbox exited", false, false, false},
		TerminationFailed:            {"sandbox exited with an error", false, false, false},
		TerminationUnknown:           {"sandbox terminated for an unknown reason", false, false, false},
	} {
		i := &TerminationInfo{Terminated: true, Reason: reason, RawReason: string(reason)}
		if i.Summary() != want.summary || i.Code() != string(reason) {
			t.Errorf("%s: summary %q, code %q", reason, i.Summary(), i.Code())
		}
		if i.IsInfrastructureLoss() != want.infra || i.IsOOM() != want.oom || i.ShouldReplaceWorker() != want.replaced {
			t.Errorf("%s: infrastructure loss %v, OOM %v, replace %v", reason, i.IsInfrastructureLoss(), i.IsOOM(), i.ShouldReplaceWorker())
		}
	}
	if len(terminationTexts) != 16 {
		t.Errorf("%d reasons have a text; add new ones to this test", len(terminationTexts))
	}
}

func TestTerminationInfoSummary(t *testing.T) {
	for _, tc := range []struct {
		info *TerminationInfo
		want string
	}{
		{nil, ""},
		{&TerminationInfo{Reason: TerminationPreempted}, ""}, // still running
		{&TerminationInfo{Terminated: true, Reason: TerminationPreempted, Message: " Preempted. "}, "preempted"},
		{&TerminationInfo{Terminated: true, Reason: TerminationMemoryLimit, RawReason: "memory_limit", Message: "used 17 GiB\n of 16 GiB"}, "out of memory: used 17 GiB of 16 GiB"},
		{&TerminationInfo{Terminated: true, Reason: TerminationUnknown, RawReason: "gpu_fell_off"}, "gpu fell off"},
		{&TerminationInfo{Terminated: true}, "sandbox terminated for an unknown reason"},
	} {
		if got := tc.info.Summary(); got != tc.want {
			t.Errorf("Summary(%+v) = %q, want %q", tc.info, got, tc.want)
		}
	}
	long := &TerminationInfo{Terminated: true, Reason: TerminationPlatformError, Message: strings.Repeat("ä", 500)}
	if got := long.Summary(); len([]rune(got)) > 200 || !strings.HasSuffix(got, "ä...") {
		t.Errorf("long message: %q", got)
	}
	// None of it may be true of a sandbox that runs, or of which nothing is known.
	for _, i := range []*TerminationInfo{nil, {Reason: TerminationPreempted}, {Reason: TerminationMemoryLimit}} {
		if i.IsInfrastructureLoss() || i.IsOOM() || i.ShouldReplaceWorker() || i.Code() != "" {
			t.Errorf("%+v counts as ended", i)
		}
	}
}

func TestInspectTerminationWithoutCapability(t *testing.T) {
	var lc struct{ LifecycleClient }
	if info, err := InspectTermination(context.Background(), lc, &Box{SandboxID: "sb-1"}); info != nil || err != nil {
		t.Errorf("got %+v, %v; want nothing", info, err)
	}
}
