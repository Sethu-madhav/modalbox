package core

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestNormalizeGPUList(t *testing.T) {
	cases := map[string][]string{
		"L4":                   {"L4"},
		" l4 , a10g ,A100 ":    {"L4", "A10G", "A100"},
		"a100-80gb:2,H100:2":   {"A100-80GB:2", "H100:2"},
		"L4,L4,A10G":           {"L4", "A10G"},
		"l40s,a10g":            {"L40S", "A10G"},
		"T4,L4,A10G,L40S,A100": {"T4", "L4", "A10G", "L40S", "A100"},
	}
	for in, want := range cases {
		got, err := NormalizeGPUList(in)
		if err != nil {
			t.Errorf("NormalizeGPUList(%q) error = %v", in, err)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("NormalizeGPUList(%q) = %v, want %v", in, got, want)
		}
	}

	invalid := []string{"", ",", "L4,", ",L4", "L4,,A10G", "L4,V100", "L4,A100:0", "T4,L4,A10G,L40S,A100,H100,H200,B200,A100-80GB"}
	for _, in := range invalid {
		if _, err := NormalizeGPUList(in); !errors.Is(err, types.ErrInvalidProfile) {
			t.Errorf("NormalizeGPUList(%q) error = %v, want ErrInvalidProfile", in, err)
		}
	}
}

func TestResolveCreateOptsGPUListAndTags(t *testing.T) {
	opts, _, err := ResolveCreateOpts(types.CreateOpts{
		Name:    "render",
		Profile: types.ProfileGPU,
		GPU:     "l4, a10g,a100-80gb",
		Tags:    map[string]string{" team ": " vfx ", "run": "r1"},
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts error = %v", err)
	}
	if opts.GPU != "L4,A10G,A100-80GB" {
		t.Fatalf("GPU = %q, want L4,A10G,A100-80GB", opts.GPU)
	}
	if !reflect.DeepEqual(opts.Tags, map[string]string{"team": "vfx", "run": "r1"}) {
		t.Fatalf("Tags = %v", opts.Tags)
	}

	// A single type is normalized exactly as before.
	single, _, err := ResolveCreateOpts(types.CreateOpts{Name: "one", Profile: types.ProfileGPU, GPU: "a100-80gb:2"})
	if err != nil || single.GPU != "A100-80GB:2" || single.Tags != nil {
		t.Fatalf("single GPU resolved = %q tags=%v err=%v", single.GPU, single.Tags, err)
	}

	if _, _, err := ResolveCreateOpts(types.CreateOpts{Name: "lite", Profile: types.ProfileLite, GPU: "L4,A10G"}); !errors.Is(err, types.ErrInvalidProfile) {
		t.Fatalf("GPU list on lite error = %v, want ErrInvalidProfile", err)
	}
	if _, _, err := ResolveCreateOpts(types.CreateOpts{Name: "bad", Profile: types.ProfileGPU, GPU: "L4", Tags: map[string]string{TagBox: "x"}}); !errors.Is(err, types.ErrInvalidConfig) {
		t.Fatalf("reserved tag error = %v, want ErrInvalidConfig", err)
	}
}

func TestNormalizeUserTags(t *testing.T) {
	if got, err := NormalizeUserTags(nil); err != nil || got != nil {
		t.Fatalf("NormalizeUserTags(nil) = %v, %v", got, err)
	}
	ok := map[string]string{"team": "", "run.id": "r-1", "modalbox_run": "abc", "A_b-c": strings.Repeat("v", 256)}
	if _, err := NormalizeUserTags(ok); err != nil {
		t.Fatalf("NormalizeUserTags(valid) error = %v", err)
	}
	bad := []map[string]string{
		{"": "x"},
		{"-lead": "x"},
		{"has space": "x"},
		{"modalbox": "1"},
		{"MODALBOX_BOX": "x"},
		{"modalbox_created": "1"},
		{"k": strings.Repeat("v", 257)},
		{"k": "line\nbreak"},
	}
	for _, m := range bad {
		if _, err := NormalizeUserTags(m); !errors.Is(err, types.ErrInvalidConfig) {
			t.Errorf("NormalizeUserTags(%v) error = %v, want ErrInvalidConfig", m, err)
		}
	}
	many := map[string]string{}
	for i := 0; i <= MaxUserTags; i++ {
		many[string(rune('a'+i))+"k"] = "v"
	}
	if _, err := NormalizeUserTags(many); !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("too many tags error = %v", err)
	}
}

func TestParseTagAssignments(t *testing.T) {
	got, err := ParseTagAssignments([]string{"team=vfx", "empty=", " run = r1 "})
	if err != nil {
		t.Fatalf("ParseTagAssignments error = %v", err)
	}
	if !reflect.DeepEqual(got, map[string]string{"team": "vfx", "empty": "", "run": "r1"}) {
		t.Fatalf("ParseTagAssignments = %v", got)
	}
	for _, bad := range [][]string{{"novalue"}, {"=v"}, {"a=1", "a=2"}} {
		if _, err := ParseTagAssignments(bad); err == nil {
			t.Errorf("ParseTagAssignments(%v) expected error", bad)
		}
	}
}

func TestSanitizeHostTag(t *testing.T) {
	cases := map[string]string{
		"Sethus-Mac-mini.local": "sethus-mac-mini",
		"":                      "unknown",
		"a b/c":                 "a-b-c",
		"---":                   "unknown",
		strings.Repeat("x", 80): strings.Repeat("x", 63),
	}
	for in, want := range cases {
		if got := sanitizeHostTag(in); got != want {
			t.Errorf("sanitizeHostTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGPUParams(t *testing.T) {
	if g, gs := gpuParams(""); g != "" || gs != nil {
		t.Fatalf("gpuParams(\"\") = %q %v", g, gs)
	}
	if g, gs := gpuParams("A100-80GB:2"); g != "A100-80GB:2" || gs != nil {
		t.Fatalf("gpuParams(single) = %q %v", g, gs)
	}
	if g, gs := gpuParams("L4,A10G"); g != "" || !reflect.DeepEqual(gs, []string{"L4", "A10G"}) {
		t.Fatalf("gpuParams(list) = %q %v", g, gs)
	}
}

func TestGrantedGPUFromNvidiaSMI(t *testing.T) {
	cases := map[string]string{
		"NVIDIA L4\n":             "L4",
		"Tesla T4\n":              "T4",
		"NVIDIA A10G\n":           "A10G",
		"NVIDIA L40S\n":           "L40S",
		"NVIDIA A100-SXM4-40GB\n": "A100-40GB",
		"NVIDIA A100-SXM4-80GB\nNVIDIA A100-SXM4-80GB\n": "A100-80GB:2",
		"NVIDIA A100-PCIE-80GB":                          "A100-80GB",
		"NVIDIA H100 80GB HBM3\n":                        "H100",
		"NVIDIA H100 80GB HBM3\nNVIDIA H100 80GB HBM3\nNVIDIA H100 80GB HBM3\nNVIDIA H100 80GB HBM3\n": "H100:4",
		"NVIDIA H200\n":             "H200",
		"NVIDIA B200\n":             "B200",
		"":                          "",
		"NVIDIA GeForce RTX 4090\n": "",
		"NVIDIA L4\nNVIDIA A10G\n":  "",
		"No devices were found\n":   "",
	}
	for in, want := range cases {
		if got := grantedGPUFromNvidiaSMI(in); got != want {
			t.Errorf("grantedGPUFromNvidiaSMI(%q) = %q, want %q", in, got, want)
		}
	}
}

func nvidiaSMIHandler(output string, code int) func(ctx context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error) {
	return func(ctx context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error) {
		out := ""
		if len(cmd) > 0 && cmd[0] == "nvidia-smi" {
			out = output
		}
		return &types.ExecPipes{
			Stdin:  nopWriteCloser{},
			Stdout: io.NopCloser(strings.NewReader(out)),
			Stderr: io.NopCloser(strings.NewReader("")),
			WaitContextFunc: func(context.Context) (int, error) {
				return code, nil
			},
		}, nil
	}
}

func newTestGPUClient(t *testing.T) (*ModalClient, *fakeBackend, *store.SQLiteStore) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fb := newFakeBackend()
	client, err := NewModalClient(&types.Config{AppName: "modalbox"}, WithStore(st), WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}
	return client, fb, st
}

func TestCreateSingleGPUUnchangedAndTagged(t *testing.T) {
	ctx := context.Background()
	client, fb, _ := newTestGPUClient(t)

	box, err := client.Create(ctx, types.CreateOpts{
		Name:    "ml",
		Profile: types.ProfileGPU,
		GPU:     "l4",
		Tags:    map[string]string{"team": "vfx"},
	})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	req := fb.createReqs[0]
	if req.Params.GPU != "L4" || req.Params.GPUs != nil {
		t.Fatalf("single GPU params = GPU %q GPUs %v, want GPU L4 and no GPUs", req.Params.GPU, req.Params.GPUs)
	}
	if n := len(fb.sandboxes[box.SandboxID].execCalls); n != 0 {
		t.Fatalf("single GPU create ran %d execs, want 0 (no probe)", n)
	}
	if box.GPU != "L4" || box.GPUGranted != "" {
		t.Fatalf("box GPU = %q granted %q", box.GPU, box.GPUGranted)
	}
	tags := req.Params.Tags
	if tags[TagMarker] != TagMarkerValue || tags[TagBox] != "ml" || tags[TagGPU] != "L4" || tags[TagProfile] != "gpu" ||
		tags[TagHost] != LocalHostTag() || tags[TagCreated] == "" || tags["team"] != "vfx" {
		t.Fatalf("create tags = %v", tags)
	}
	if !reflect.DeepEqual(box.Tags, map[string]string{"team": "vfx"}) {
		t.Fatalf("box.Tags = %v, want only the caller's tags", box.Tags)
	}
}

func TestCreateGPUPreferenceListProbesGrantedType(t *testing.T) {
	ctx := context.Background()
	client, fb, _ := newTestGPUClient(t)
	fb.nextExecHandler = nvidiaSMIHandler("NVIDIA A10G\n", 0)

	box, err := client.Create(ctx, types.CreateOpts{Name: "render", Profile: types.ProfileGPU, GPU: "L4,A10G,A100"})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	req := fb.createReqs[0]
	if req.Params.GPU != "" || !reflect.DeepEqual(req.Params.GPUs, []string{"L4", "A10G", "A100"}) {
		t.Fatalf("list params = GPU %q GPUs %v", req.Params.GPU, req.Params.GPUs)
	}
	if req.Params.Tags[TagGPU] != "L4,A10G,A100" {
		t.Fatalf("gpu tag = %q", req.Params.Tags[TagGPU])
	}
	calls := fb.sandboxes[box.SandboxID].execCalls
	if len(calls) != 1 || calls[0].cmd[0] != "nvidia-smi" {
		t.Fatalf("exec calls = %+v, want one nvidia-smi probe", calls)
	}
	if box.GPU != "L4,A10G,A100" || box.GPUGranted != "A10G" {
		t.Fatalf("box GPU = %q granted = %q", box.GPU, box.GPUGranted)
	}
}

func TestCreateGPUPreferenceListProbeFailureIsNotFatal(t *testing.T) {
	ctx := context.Background()
	client, fb, _ := newTestGPUClient(t)
	fb.nextExecHandler = nvidiaSMIHandler("", 127)

	box, err := client.Create(ctx, types.CreateOpts{Name: "render", Profile: types.ProfileGPU, GPU: "L4,A10G"})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	if box.GPUGranted != "" {
		t.Fatalf("GPUGranted = %q, want empty when nvidia-smi fails", box.GPUGranted)
	}
	if !types.EstimateIsUpperBound(box) || types.EstimateHourlyRate(box) != 0.99 {
		t.Fatalf("estimate = %v upper=%v, want upper bound 0.99", types.EstimateHourlyRate(box), types.EstimateIsUpperBound(box))
	}
}

// Half of the answer names fewer GPUs than there are.
func TestGPUProbeRejectsBrokenOutput(t *testing.T) {
	client, fb, _ := newTestGPUClient(t)
	fb.nextExecHandler = func(context.Context, []string, *modal.SandboxExecParams) (*types.ExecPipes, error) {
		r, w := io.Pipe()
		go func() {
			_, _ = io.WriteString(w, "NVIDIA H100 80GB HBM3\n")
			_ = w.CloseWithError(errors.New("stream reset"))
		}()
		return &types.ExecPipes{Stdout: r, WaitContextFunc: func(context.Context) (int, error) { return 0, nil }}, nil
	}
	box, err := client.Create(context.Background(), types.CreateOpts{Name: "render", Profile: types.ProfileGPU, GPU: "H100:2,A100:2"})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	if box.GPUGranted != "" {
		t.Errorf("GPUGranted = %q, want it unknown", box.GPUGranted)
	}
}

func TestCreatePersistentSkipsTagsButKeepsThemOnBox(t *testing.T) {
	ctx := context.Background()
	client, fb, _ := newTestGPUClient(t)

	box, err := client.Create(ctx, types.CreateOpts{Name: "dev1", Profile: types.ProfileDev, Tags: map[string]string{"team": "core"}})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	if !box.IsPersistent() {
		t.Fatalf("expected persistent sandbox, got %s", box.SandboxID)
	}
	if fb.createReqs[0].Params.Tags != nil {
		t.Fatalf("persistent create sent tags %v; they are only recorded locally", fb.createReqs[0].Params.Tags)
	}
	if box.Tags["team"] != "core" {
		t.Fatalf("box.Tags = %v", box.Tags)
	}
}

func TestCreateRetriesWithoutTagsWhenModalRejectsThem(t *testing.T) {
	ctx := context.Background()
	client, fb, _ := newTestGPUClient(t)
	fb.createErrs = []error{modal.InvalidError{Exception: "Invalid sandbox tag name: modalbox_created"}}

	box, err := client.Create(ctx, types.CreateOpts{Name: "ml", Profile: types.ProfileGPU, GPU: "T4"})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	if len(fb.createReqs) != 2 {
		t.Fatalf("create requests = %d, want 2", len(fb.createReqs))
	}
	if fb.createReqs[0].Params.Tags == nil || fb.createReqs[1].Params.Tags != nil {
		t.Fatalf("expected tagged first attempt and untagged retry")
	}
	if fb.createReqs[1].Params.ExperimentalOptions["enable_exit_snapshot"] != true {
		t.Fatalf("tag retry must keep enable_exit_snapshot")
	}
	if box.SandboxID == "" {
		t.Fatalf("no sandbox id")
	}

	// Errors that merely contain "tag" inside another word are not tag errors.
	if isTagsRejectedError(modal.InvalidError{Exception: "GPU not available at this stage"}) {
		t.Fatalf("\"stage\" must not count as a tag error")
	}
	if isTagsRejectedError(errors.New("tags are bad")) {
		t.Fatalf("non-InvalidError must not count as a tag error")
	}
}

func TestWakeRecreatesGPUListWithTagsAndReprobes(t *testing.T) {
	ctx := context.Background()
	client, fb, st := newTestGPUClient(t)
	fb.nextExecHandler = nvidiaSMIHandler("NVIDIA L4\n", 0)

	box, err := client.Create(ctx, types.CreateOpts{Name: "render", Profile: types.ProfileGPU, GPU: "L4,A10G", Tags: map[string]string{"run": "r7"}})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("CreateBox error = %v", err)
	}
	if box.GPUGranted != "L4" {
		t.Fatalf("granted = %q, want L4", box.GPUGranted)
	}
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause error = %v", err)
	}

	fb.nextExecHandler = nvidiaSMIHandler("NVIDIA A10G\n", 0)
	woken, err := client.EnsureRunning(ctx, paused)
	if err != nil {
		t.Fatalf("EnsureRunning error = %v", err)
	}
	if woken.SandboxID == box.SandboxID {
		t.Fatalf("expected a recreated sandbox")
	}
	req := fb.createReqs[len(fb.createReqs)-1]
	if req.Params.GPU != "" || !reflect.DeepEqual(req.Params.GPUs, []string{"L4", "A10G"}) {
		t.Fatalf("recreate GPU params = %q %v", req.Params.GPU, req.Params.GPUs)
	}
	if req.Params.Tags[TagBox] != "render" || req.Params.Tags["run"] != "r7" || req.Params.Tags[TagMarker] != TagMarkerValue {
		t.Fatalf("recreate tags = %v", req.Params.Tags)
	}
	if woken.GPUGranted != "A10G" {
		t.Fatalf("granted after wake = %q, want A10G", woken.GPUGranted)
	}
	stored, err := st.GetBox(ctx, "render")
	if err != nil {
		t.Fatalf("GetBox error = %v", err)
	}
	if stored.GPUGranted != "A10G" || stored.Tags["run"] != "r7" || stored.GPU != "L4,A10G" {
		t.Fatalf("stored box = gpu %q granted %q tags %v", stored.GPU, stored.GPUGranted, stored.Tags)
	}
}

func TestWakeSingleGPUKeepsSingleParamWithoutProbe(t *testing.T) {
	ctx := context.Background()
	client, fb, st := newTestGPUClient(t)

	box, err := client.Create(ctx, types.CreateOpts{Name: "ml", Profile: types.ProfileGPU, GPU: "H100"})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("CreateBox error = %v", err)
	}
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause error = %v", err)
	}
	woken, err := client.EnsureRunning(ctx, paused)
	if err != nil {
		t.Fatalf("EnsureRunning error = %v", err)
	}
	req := fb.createReqs[len(fb.createReqs)-1]
	if req.Params.GPU != "H100" || req.Params.GPUs != nil {
		t.Fatalf("recreate params = %q %v, want H100 single", req.Params.GPU, req.Params.GPUs)
	}
	if n := len(fb.sandboxes[woken.SandboxID].execCalls); n != 0 {
		t.Fatalf("single-GPU wake ran %d execs, want 0", n)
	}
}
