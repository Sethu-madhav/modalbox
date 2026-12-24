package core

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestWakeOnOtherGPUs(t *testing.T) {
	ctx := context.Background()
	client, fb, st := newTestGPUClient(t)
	box, err := client.Create(ctx, types.CreateOpts{Name: "render", Profile: types.ProfileGPU, GPU: "L4"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}

	// Only a new sandbox can get another GPU.
	if _, err := client.WakeWith(ctx, box, WakeOpts{GPU: "A10G"}); !errors.Is(err, types.ErrInvalidConfig) || !strings.Contains(err.Error(), "modalbox pause render") {
		t.Fatalf("wake of a running box = %v", err)
	}
	if woken, err := client.WakeWith(ctx, box, WakeOpts{GPU: "l4"}); err != nil || woken.SandboxID != box.SandboxID {
		t.Fatalf("wake of a running box with the GPU it has = (%+v, %v)", woken, err)
	}
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatal(err)
	}

	// Modal has none: the error says what to do, and the box stays as it was.
	fb.createErrs = []error{modal.ResourceExhaustedError{Exception: "Insufficient capacity to create sandbox."}}
	_, err = client.EnsureRunning(ctx, paused)
	if err == nil || !strings.Contains(err.Error(), "modalbox wake render --gpu L4,") || !errors.As(err, &modal.ResourceExhaustedError{}) {
		t.Fatalf("wake without capacity = %v", err)
	}
	fb.createErrs = []error{errors.New("boom")}
	if _, err = client.WakeWith(ctx, paused, WakeOpts{GPU: "L4,A10G"}); err == nil || strings.Contains(err.Error(), "--gpu") {
		t.Fatalf("other errors must not suggest --gpu: %v", err)
	}
	if got := mustGetBox(t, st, "render"); got.GPU != "L4" || got.SnapshotImageID != paused.SnapshotImageID {
		t.Fatalf("a failed wake changed the box: gpu %q snapshot %q", got.GPU, got.SnapshotImageID)
	}

	fb.nextExecHandler = nvidiaSMIHandler("NVIDIA A10G\n", 0)
	woken, err := client.WakeWith(ctx, paused, WakeOpts{GPU: " l4, a10g"})
	if err != nil {
		t.Fatal(err)
	}
	req := fb.createReqs[len(fb.createReqs)-1]
	if req.Params.GPU != "" || !reflect.DeepEqual(req.Params.GPUs, []string{"L4", "A10G"}) || req.Image.ImageID != paused.SnapshotImageID {
		t.Fatalf("request = gpu %q gpus %v image %q", req.Params.GPU, req.Params.GPUs, req.Image.ImageID)
	}
	if got := mustGetBox(t, st, "render"); got.GPU != "L4,A10G" || got.GPUGranted != "A10G" || got.SandboxID != woken.SandboxID {
		t.Fatalf("stored box = gpu %q granted %q", got.GPU, got.GPUGranted)
	}

	// Later wakes keep the list, and a single type drops the granted one.
	if paused, err = client.Pause(ctx, woken); err != nil {
		t.Fatal(err)
	}
	if woken, err = client.EnsureRunning(ctx, paused); err != nil || woken.GPU != "L4,A10G" {
		t.Fatalf("next wake = (%+v, %v)", woken, err)
	}
	if paused, err = client.Pause(ctx, woken); err != nil {
		t.Fatal(err)
	}
	if woken, err = client.WakeWith(ctx, paused, WakeOpts{GPU: "T4"}); err != nil || woken.GPU != "T4" || woken.GPUGranted != "" {
		t.Fatalf("wake on a single type = (%+v, %v)", woken, err)
	}
}

func TestWakeRejectsBadGPUsBeforeModalIsAsked(t *testing.T) {
	client, fb, _ := newTestGPUClient(t)
	gpu := &types.Box{Name: "ml", Profile: types.ProfileGPU, GPU: "L4", SandboxID: "sb-x", SnapshotImageID: "im-x"}
	if _, err := client.WakeWith(context.Background(), gpu, WakeOpts{GPU: "V100"}); !errors.Is(err, types.ErrInvalidProfile) {
		t.Errorf("unknown type: %v", err)
	}
	lite := &types.Box{Name: "l", Profile: types.ProfileLite, SandboxID: "sx-x"}
	if _, err := client.WakeWith(context.Background(), lite, WakeOpts{GPU: "L4"}); !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("box without a GPU: %v", err)
	}
	if len(fb.createReqs) != 0 {
		t.Errorf("%d sandboxes were created", len(fb.createReqs))
	}
}
