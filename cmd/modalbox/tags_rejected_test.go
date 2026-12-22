package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestRejectedTagsAreShown(t *testing.T) {
	now := time.Now().UTC()
	box := &types.Box{
		Name: "ml", SandboxID: "sb-1", Profile: types.ProfileGPU, GPU: "T4", Runtime: types.RuntimeGVisor,
		Tags: map[string]string{"team": "vfx"}, TagsRejected: true, ExitSnapshotRejected: true,
		Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now,
	}

	var out bytes.Buffer
	rep := &fakeCostReporter{report: &core.CostReport{App: "modalbox", AppFound: true, Groups: []core.CostGroup{}, Total: "0"}}
	opts, err := parseCostFlags("24h", "box", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runCost(context.Background(), rep, []*types.Box{box}, opts, now, false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "these boxes (ml)") || !strings.Contains(out.String(), "no --filter includes it") {
		t.Errorf("cost output = %s", out.String())
	}

	out.Reset()
	if err := runReap(context.Background(), &fakeInventory{}, newReapStore(t, box), "modalbox", reapOptions{OlderThan: time.Hour}, now, false, &out, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "these boxes (ml)") {
		t.Errorf("reap output = %s", out.String())
	}

	if got := formatTagsCell(box); got != "team=vfx (rejected)" {
		t.Errorf("tags cell = %q", got)
	}
	out.Reset()
	printSandboxWarnings(&out, box)
	if s := out.String(); !strings.Contains(s, "rejected the tags of sandbox sb-1") || !strings.Contains(s, "modalbox pause ml") {
		t.Errorf("warnings = %q", s)
	}
	box.Status = types.StatusPaused
	if w := types.SandboxWarnings(box); w != nil {
		t.Errorf("warnings for a paused box = %q", w)
	}
}

func TestForkOfABoxWithTheMaximumOfTags(t *testing.T) {
	source := map[string]string{}
	for i := range core.MaxUserTags {
		source[fmt.Sprintf("k%d", i)] = "v"
	}
	if _, err := core.NormalizeUserTags(forkTags(source, nil, "r1")); err != nil {
		t.Error(err)
	}
	if _, err := core.NormalizeUserTags(forkTags(source, map[string]string{"extra": "v"}, "r1")); err == nil {
		t.Error("17 caller tags were accepted")
	}
}
