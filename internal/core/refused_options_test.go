package core

import (
	"context"
	"fmt"
	"strings"
	"testing"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func warningEvents(t *testing.T, st types.Store, box string) string {
	t.Helper()
	events, err := st.ListEvents(context.Background(), box, 50)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range events {
		if e.Event == types.EventWarning {
			out = append(out, e.Detail)
		}
	}
	return strings.Join(out, "\n")
}

func TestRefusedOptionsAreRecordedUntilTheNextSandbox(t *testing.T) {
	ctx := context.Background()
	client, fb, st := newTestGPUClient(t)
	fb.createErrs = []error{
		modal.InvalidError{Exception: "invalid sandbox tag"},
		modal.InvalidError{Exception: "unknown experimental option enable_exit_snapshot"},
	}
	box, err := client.Create(ctx, types.CreateOpts{Name: "ml", Profile: types.ProfileGPU, GPU: "T4", Tags: map[string]string{"team": "vfx"}})
	if err != nil {
		t.Fatal(err)
	}
	if !box.TagsRejected || !box.ExitSnapshotRejected || box.Tags["team"] != "vfx" {
		t.Fatalf("box = %+v, want both refusals recorded and the tags kept for the next sandbox", box)
	}
	if w := warningEvents(t, st, "ml"); !strings.Contains(w, "rejected the tags") || !strings.Contains(w, "rejected enable_exit_snapshot") {
		t.Errorf("events = %q", w)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	if got := mustGetBox(t, st, "ml"); !got.TagsRejected || !got.ExitSnapshotRejected {
		t.Fatalf("stored box lost the refusals: %+v", got)
	}

	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.EnsureRunning(ctx, paused); err != nil {
		t.Fatal(err)
	}
	if got := mustGetBox(t, st, "ml"); got.TagsRejected || got.ExitSnapshotRejected || len(types.SandboxWarnings(got)) != 0 {
		t.Errorf("the new sandbox has its tags and exit snapshot, but the box says %+v", got)
	}

	paused, err = client.Pause(ctx, mustGetBox(t, st, "ml"))
	if err != nil {
		t.Fatal(err)
	}
	fb.createErrs = []error{modal.InvalidError{Exception: "invalid sandbox tag"}}
	if _, err := client.EnsureRunning(ctx, paused); err != nil {
		t.Fatal(err)
	}
	if got := mustGetBox(t, st, "ml"); !got.TagsRejected || got.ExitSnapshotRejected {
		t.Errorf("refusal at wake not recorded: %+v", got)
	}
}

func TestRunTagsDoNotCountTowardsTheLimit(t *testing.T) {
	tags := map[string]string{TagRun: "r1", TagRecipe: "demo"}
	for i := range MaxUserTags {
		tags[fmt.Sprintf("k%d", i)] = "v"
	}
	if got, err := NormalizeUserTags(tags); err != nil || len(got) != MaxUserTags+2 {
		t.Fatalf("NormalizeUserTags = (%d tags, %v)", len(got), err)
	}
	tags["one-more"] = "v"
	if _, err := NormalizeUserTags(tags); err == nil || !strings.Contains(err.Error(), "17 tags given (at most 16)") {
		t.Fatalf("error = %v", err)
	}
}
