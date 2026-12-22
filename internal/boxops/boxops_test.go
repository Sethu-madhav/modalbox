package boxops

import (
	"context"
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
