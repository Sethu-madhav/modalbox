package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
)

func TestReapKeepsSandboxesOfBoxesInProgress(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	inv := &fakeInventory{sandboxes: []core.ManagedSandbox{
		tagged("sb-building", "building", "mac", now.Add(-time.Hour)),
		tagged("sb-woken", "woken", "mac", now.Add(-time.Hour)),
		tagged("sb-orphan", "orphan", "mac", now.Add(-time.Hour)),
	}}
	asked := map[string]int{}
	opts := reapOptions{OlderThan: core.DefaultReapMinAge, LocalHost: "mac", Yes: true, InProgress: func(box string) bool {
		asked[box]++
		// "woken" is only taken after the plan was made.
		return box == "building" || box == "woken" && asked[box] > 1
	}}
	var out, errOut bytes.Buffer
	if err := runReap(context.Background(), inv, newReapStore(t), "modalbox", opts, now, false, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if strings.Join(inv.terminated, ",") != "sb-orphan" {
		t.Errorf("terminated %v, want only sb-orphan", inv.terminated)
	}
	for _, want := range []string{"keep: " + core.ReapInProgressReason, "skipped sb-woken: " + core.ReapInProgressReason} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}
