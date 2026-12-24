package main

import (
	"bytes"
	"context"
	"regexp"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func requireLines(t *testing.T, out string, patterns ...string) {
	t.Helper()
	for _, p := range patterns {
		if !regexp.MustCompile(`(?m)^` + p + `$`).MatchString(out) {
			t.Errorf("no line matches %s:\n%s", p, out)
		}
	}
}

func TestRunSummaryShowsTerminationReasons(t *testing.T) {
	code := func(n int) *int { return &n }
	member := func(name string) *fanout.Member {
		return &fanout.Member{Name: name, SandboxID: "sb-" + name, Status: fanout.StateRemoved, Box: &types.Box{Name: name}}
	}
	var out bytes.Buffer
	renderRunSummary(&out, &batch.Result{RunID: "x", Mode: batch.ModePerSandbox, Count: 4, After: "rm", Sandboxes: []*batch.Sandbox{
		{Member: member("a"), Ran: true, ExitCode: code(137), CommandError: "preempted", TerminationReason: "preempted", ReplacedBy: "a-r1"},
		{Member: member("a-r1"), Ran: true, ExitCode: code(0), Replaces: "a"},
		{Member: member("b"), Ran: true, ExitCode: code(137), CommandError: "out of memory", TerminationReason: "memory_limit"},
		{Member: member("c"), Ran: true, CommandError: "max runtime exceeded", TerminationReason: "timeout"},
		{Member: member("d"), Ran: true, ExitCode: code(0), TerminationReason: "preempted"},
	}})
	requireLines(t, out.String(),
		`Run x: 4 sandboxes and 1 replacement for lost ones from .*`,
		`a\s+sb-a\s+removed\s+preempted; replaced by a-r1\s.*`,
		`a-r1\s+sb-a-r1\s+removed\s+0\s.*`,
		`b\s+sb-b\s+removed\s+out of memory\s.*`,
		`c\s+sb-c\s+removed\s+max runtime exceeded\s.*`,
		`d\s+sb-d\s+removed\s+0 \(then preempted\)\s.*`)

	out.Reset()
	renderRunSummary(&out, &batch.Result{RunID: "x", Mode: batch.ModeItems, Count: 1, After: "rm",
		Sandboxes: []*batch.Sandbox{
			{Member: member("a"), ItemsDone: 1, TerminationReason: "preempted", Retired: "preempted", ReplacedBy: "a-r1"},
			{Member: member("a-r1"), ItemsFailed: 1, TerminationReason: "memory_limit", Retired: "out of memory", Replaces: "a"},
		},
		Items: []*fanout.Item{
			{Index: 0, Value: "ok", Status: fanout.ItemDone, Attempts: []fanout.Attempt{{Sandbox: "a", ExitCode: code(0)}}},
			{Index: 1, Value: "big", Status: fanout.ItemFailed, Attempts: []fanout.Attempt{
				{Sandbox: "a", TerminationReason: "preempted", Error: "preempted"}, {Sandbox: "a-r1", ExitCode: code(137), TerminationReason: "memory_limit", Error: "out of memory"}}},
		}})
	requireLines(t, out.String(),
		`a\s+sb-a\s+removed\s+1 done, 0 failed \(preempted; replaced by a-r1\)`,
		`a-r1\s+sb-a-r1\s+removed\s+0 done, 1 failed \(out of memory\)`,
		`0\s+ok\s+done\s+0\s+1\s+a\s.*`,
		`1\s+big\s+failed\s+out of memory\s+2\s+a-r1\s.*`)
}

type inspectOnly struct {
	types.LifecycleClient
	info *types.TerminationInfo
}

func (i inspectOnly) InspectTermination(context.Context, *types.Box) (*types.TerminationInfo, error) {
	return i.info, nil
}

func TestTTLSnapshotsForwardsInspectTermination(t *testing.T) {
	want := &types.TerminationInfo{Terminated: true}
	if got, err := types.InspectTermination(context.Background(), ttlSnapshots{LifecycleClient: inspectOnly{info: want}}, &types.Box{}); got != want || err != nil {
		t.Errorf("got %+v, %v", got, err)
	}
}
