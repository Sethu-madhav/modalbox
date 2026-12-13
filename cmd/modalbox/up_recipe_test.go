package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// recipeFakeLifecycle records calls; exec results are scripted per argv
// match so provisioning can be driven without Modal.
type recipeFakeLifecycle struct {
	mu         sync.Mutex
	createErrs map[string]error // by GPU
	creates    []types.CreateOpts
	execs      [][]string
	execResult func(argv []string) (int, string, error)
	pauseErr   error
	paused     int
	terminated int
}

func (f *recipeFakeLifecycle) Create(_ context.Context, opts types.CreateOpts) (*types.Box, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, opts)
	if err := f.createErrs[opts.GPU]; err != nil {
		return nil, err
	}
	return &types.Box{Name: opts.Name, SandboxID: "sb-" + opts.GPU, Profile: opts.Profile, GPU: opts.GPU, Status: types.StatusRunning, IdleSecs: 300, Services: opts.Services}, nil
}

func (f *recipeFakeLifecycle) EnsureRunning(_ context.Context, b *types.Box) (*types.Box, error) {
	return b, nil
}

func (f *recipeFakeLifecycle) Pause(_ context.Context, b *types.Box) (*types.Box, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pauseErr != nil {
		return nil, f.pauseErr
	}
	f.paused++
	c := *b
	c.Status = types.StatusPaused
	return &c, nil
}

func (f *recipeFakeLifecycle) Snapshot(context.Context, *types.Box) (string, error) { return "", nil }

func (f *recipeFakeLifecycle) Terminate(context.Context, *types.Box) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated++
	return nil
}

func (f *recipeFakeLifecycle) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	return types.StatusRunning, nil
}
func (f *recipeFakeLifecycle) TunnelURL(context.Context, *types.Box) (string, error) { return "", nil }
func (f *recipeFakeLifecycle) CheckAuth(context.Context) error                       { return nil }

func (f *recipeFakeLifecycle) ExecStream(ctx context.Context, _ *types.Box, argv []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
	f.mu.Lock()
	f.execs = append(f.execs, append([]string(nil), argv...))
	f.mu.Unlock()
	code, output, err := 0, "", error(nil)
	if f.execResult != nil {
		code, output, err = f.execResult(argv)
	}
	if err != nil {
		return nil, err
	}
	return &types.ExecPipes{
		Stdout: io.NopCloser(strings.NewReader(output)),
		Stderr: io.NopCloser(strings.NewReader("")),
		WaitContextFunc: func(context.Context) (int, error) {
			return code, nil
		},
	}, nil
}

func (f *recipeFakeLifecycle) argvKinds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, a := range f.execs {
		out = append(out, execKind(a))
	}
	return out
}

func execKind(argv []string) string {
	joined := strings.Join(argv, " ")
	switch {
	case strings.Contains(joined, "recipe.toml"):
		return "write-files"
	case strings.Contains(joined, recipe.SetupScriptPath()):
		return "setup"
	case strings.Contains(joined, recipe.InstallServiceScriptPath()):
		return "install-service"
	}
	return joined
}

const testRecipe = `
name = "demo"
description = "demo"
status = "untested"
status_note = "test"

[box]
profile = "gpu"
gpu = ["L4", "A100"]
idle = "8m"
ports = [8188]
secrets = ["hf"]
volumes = ["models:/models", "cache:/cache"]

[env]
HF_HOME = "/models/hf"
SHARED = "recipe"

[image]
commands = ["RUN echo hi"]

[setup]
commands = ["echo setup"]

[service]
command = "exec sleep 1000"
port = 8188

[batch]
command = "echo batch"
output_dir = "/home/dev/out"
`

func mustRecipe(t *testing.T, src string) *recipe.Recipe {
	t.Helper()
	r, err := recipe.Parse([]byte(src), "test.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return r
}

func changedSet(names ...string) func(string) bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return func(n string) bool { return m[n] }
}

func TestApplyRecipeUsesRecipeWhenNoFlagsGiven(t *testing.T) {
	r := mustRecipe(t, testRecipe)
	opts := types.CreateOpts{Name: "b", Profile: types.ProfileDev}
	gpus := applyRecipe(&opts, r, changedSet())
	if opts.Profile != types.ProfileGPU || opts.IdleSecs != 480 || opts.GPU != "L4" {
		t.Errorf("profile/idle/gpu = %s/%d/%s", opts.Profile, opts.IdleSecs, opts.GPU)
	}
	if strings.Join(gpus, ",") != "L4,A100" {
		t.Errorf("gpu choices = %v", gpus)
	}
	if fmt.Sprint(opts.ExtraPorts) != "[8188]" || fmt.Sprint(opts.Secrets) != "[hf]" || len(opts.Volumes) != 2 {
		t.Errorf("ports %v secrets %v volumes %v", opts.ExtraPorts, opts.Secrets, opts.Volumes)
	}
	if opts.EnvVars["HF_HOME"] != "/models/hf" || fmt.Sprint(opts.Services) != "[demo]" {
		t.Errorf("env %v services %v", opts.EnvVars, opts.Services)
	}
	if len(opts.ImageBuild.Commands) != 1 || opts.ImageBuild.Base != "" {
		t.Errorf("image build = %+v", opts.ImageBuild)
	}
}

func TestApplyRecipeFlagsOverride(t *testing.T) {
	r := mustRecipe(t, testRecipe)
	opts := types.CreateOpts{
		Name:       "b",
		Profile:    types.ProfileGPU,
		GPU:        "H100",
		IdleSecs:   300,
		ExtraPorts: []int{9000, 8188},
		Secrets:    []string{"other"},
		Volumes:    []types.VolumeMount{{Name: "mine", MountPath: "/models"}, {Name: "x", MountPath: "/x"}},
		EnvVars:    map[string]string{"SHARED": "flag"},
		Services:   []string{"t3"},
		Image:      "ghcr.io/org/img:1",
	}
	gpus := applyRecipe(&opts, r, changedSet("profile", "gpu", "idle", "image"))
	if strings.Join(gpus, ",") != "H100" || opts.GPU != "H100" {
		t.Errorf("--gpu must replace the preference list: %v", gpus)
	}
	if opts.IdleSecs != 300 {
		t.Errorf("--idle overridden: %d", opts.IdleSecs)
	}
	if fmt.Sprint(opts.ExtraPorts) != "[8188 9000]" {
		t.Errorf("ports must be the union: %v", opts.ExtraPorts)
	}
	if fmt.Sprint(opts.Secrets) != "[hf other]" {
		t.Errorf("secrets must be the union: %v", opts.Secrets)
	}
	if fmt.Sprint(opts.Volumes) != fmt.Sprint([]types.VolumeMount{{Name: "mine", MountPath: "/models"}, {Name: "cache", MountPath: "/cache"}, {Name: "x", MountPath: "/x"}}) {
		t.Errorf("--volume at a recipe mount path must replace it: %v", opts.Volumes)
	}
	if opts.EnvVars["SHARED"] != "flag" || opts.EnvVars["HF_HOME"] != "/models/hf" {
		t.Errorf("--env-file keys must win: %v", opts.EnvVars)
	}
	if fmt.Sprint(opts.Services) != "[t3 demo]" {
		t.Errorf("services = %v", opts.Services)
	}
	if opts.ImageBuild.IsSet() || opts.Image != "ghcr.io/org/img:1" {
		t.Errorf("--image must replace the recipe image build: %+v %q", opts.ImageBuild, opts.Image)
	}

	// A non-gpu --profile drops the recipe's GPUs; --from also replaces the image.
	opts = types.CreateOpts{Name: "b", Profile: types.ProfileDev}
	gpus = applyRecipe(&opts, r, changedSet("profile", "from"))
	if opts.Profile != types.ProfileDev || opts.GPU != "" || len(gpus) != 1 || gpus[0] != "" || opts.ImageBuild.IsSet() {
		t.Errorf("--profile dev --from: profile %s gpu %q choices %v image %+v", opts.Profile, opts.GPU, gpus, opts.ImageBuild)
	}
	// --profile gpu without --gpu keeps the recipe's list.
	opts = types.CreateOpts{Name: "b", Profile: types.ProfileGPU}
	if gpus = applyRecipe(&opts, r, changedSet("profile")); strings.Join(gpus, ",") != "L4,A100" {
		t.Errorf("--profile gpu: choices %v", gpus)
	}
}

func TestUpHelpStatesRecipePrecedence(t *testing.T) {
	cmd := newUpCmd()
	for _, want := range []string{"--recipe NAME|PATH", "flags given on the command\nline win", "--env-file", "--skip-setup"} {
		if !strings.Contains(cmd.Long, want) {
			t.Errorf("up --help missing %q", want)
		}
	}
	for _, f := range []string{"recipe", "skip-setup"} {
		if cmd.Flags().Lookup(f) == nil {
			t.Errorf("flag --%s missing", f)
		}
	}
}

func TestUpRecipeArgumentErrorsBeforeAnyModalCall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MODALBOX_DIR", t.TempDir())
	cases := map[string][]string{
		"unknown recipe":           {"up", "b", "--recipe", "nosuch"},
		"skip-setup without":       {"up", "b", "--skip-setup"},
		"gpu flag invalid":         {"up", "b", "--recipe", "comfyui", "--gpu", "RTX9090"},
		"recipe idle beyond gpu":   {"up", "b", "--recipe", "comfyui", "--idle", "1h"},
		"profile dev keeps no gpu": {"up", "b", "--recipe", "comfyui", "--profile", "dev", "--gpu", "L4"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			root := newRootCmd()
			root.SetArgs(args)
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := root.Execute()
			if err == nil {
				t.Fatal("up accepted invalid arguments")
			}
			if strings.Contains(err.Error(), "credentials") || strings.Contains(err.Error(), "auth") {
				t.Fatalf("validation must happen before Modal is contacted: %v", err)
			}
		})
	}
}

func TestCreateWithGPUChoicesFallsBack(t *testing.T) {
	f := &recipeFakeLifecycle{createErrs: map[string]error{"L4": errors.New("no capacity for L4")}}
	var errOut bytes.Buffer
	box, err := createWithGPUChoices(context.Background(), f, types.CreateOpts{Name: "b"}, []string{"L4", "A100"}, &errOut)
	if err != nil || box.GPU != "A100" {
		t.Fatalf("box %+v err %v", box, err)
	}
	if !strings.Contains(errOut.String(), "Create with GPU L4 failed") {
		t.Errorf("fallback not reported: %s", errOut.String())
	}

	// Errors another GPU cannot fix stop at the first choice.
	for _, stop := range []error{
		fmt.Errorf("%w: bad", types.ErrInvalidConfig),
		errors.New("create modal sandbox: Image build for im-123 failed with the exception: boom"),
		errors.New("resolve modal secret \"hf\": not found"),
		context.Canceled,
	} {
		f := &recipeFakeLifecycle{createErrs: map[string]error{"L4": stop}}
		if _, err := createWithGPUChoices(context.Background(), f, types.CreateOpts{Name: "b"}, []string{"L4", "A100"}, io.Discard); !errors.Is(err, stop) {
			t.Errorf("err = %v, want %v", err, stop)
		}
		if len(f.creates) != 1 {
			t.Errorf("%v: %d creates, want 1", stop, len(f.creates))
		}
	}

	// All choices failing returns the last error.
	f = &recipeFakeLifecycle{createErrs: map[string]error{"L4": errors.New("a"), "A100": errors.New("b")}}
	if _, err := createWithGPUChoices(context.Background(), f, types.CreateOpts{Name: "b"}, []string{"L4", "A100"}, io.Discard); err == nil || err.Error() != "b" {
		t.Errorf("err = %v", err)
	}
}

func newRecipeTestStore(t *testing.T, box *types.Box) types.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreateBox(context.Background(), box); err != nil {
		t.Fatal(err)
	}
	return st
}

func testBox() *types.Box {
	return &types.Box{Name: "b", SandboxID: "sb-1", Profile: types.ProfileGPU, GPU: "L4", Runtime: types.RuntimeGVisor, Status: types.StatusRunning, IdleSecs: 300, CreatedAt: time.Now().UTC(), LastActiveAt: time.Now().UTC()}
}

func TestProvisionRecipeSuccess(t *testing.T) {
	r := mustRecipe(t, testRecipe)
	f := &recipeFakeLifecycle{execResult: func(argv []string) (int, string, error) {
		return 0, execKind(argv) + " ok\n", nil
	}}
	box := testBox()
	st := newRecipeTestStore(t, box)
	var errOut bytes.Buffer
	if err := provisionRecipe(context.Background(), f, st, box, r, false, &errOut); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if got := strings.Join(f.argvKinds(), ","); got != "write-files,setup" {
		t.Errorf("execs = %s, want write-files,setup (setup installs the service itself)", got)
	}
	if !strings.Contains(errOut.String(), "setup ok") || f.paused != 0 {
		t.Errorf("setup output must stream; paused %d\n%s", f.paused, errOut.String())
	}
	// Write-files runs as root (plain bash), setup as dev.
	if f.execs[0][0] != "/bin/bash" || !strings.Contains(strings.Join(f.execs[1], " "), "sudo -E -u dev") {
		t.Errorf("exec users wrong: %q / %q", f.execs[0][:2], f.execs[1])
	}
}

func TestProvisionRecipeSkipSetupInstallsService(t *testing.T) {
	r := mustRecipe(t, testRecipe)
	f := &recipeFakeLifecycle{}
	box := testBox()
	if err := provisionRecipe(context.Background(), f, newRecipeTestStore(t, box), box, r, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.argvKinds(), ","); got != "write-files,install-service" {
		t.Errorf("execs = %s", got)
	}
}

func TestProvisionRecipeSetupFailurePausesAndExplains(t *testing.T) {
	r := mustRecipe(t, testRecipe)
	f := &recipeFakeLifecycle{execResult: func(argv []string) (int, string, error) {
		if execKind(argv) == "setup" {
			return 3, "==> setup step 1/1 failed with exit status 3\n", nil
		}
		return 0, "", nil
	}}
	box := testBox()
	st := newRecipeTestStore(t, box)
	var errOut bytes.Buffer
	err := provisionRecipe(context.Background(), f, st, box, r, false, &errOut)
	if err == nil || !strings.Contains(err.Error(), "setup failed") || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v", err)
	}
	if f.paused != 1 || f.terminated != 0 {
		t.Errorf("paused %d terminated %d, want the box paused", f.paused, f.terminated)
	}
	got, _ := st.GetBox(context.Background(), "b")
	if got.Status != types.StatusPaused {
		t.Errorf("stored status = %s, want paused", got.Status)
	}
	for _, want := range []string{"modalbox ssh b", recipe.SetupLogPath(), "bash -l " + recipe.SetupScriptPath(), "modalbox rm b", "$0/hr"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("failure output missing %q:\n%s", want, errOut.String())
		}
	}
	events, _ := st.ListEvents(context.Background(), "b", 10)
	var sawError bool
	for _, e := range events {
		if e.Event == types.EventError && strings.Contains(e.Detail, "setup failed") {
			sawError = true
		}
	}
	if !sawError {
		t.Errorf("no error event logged: %+v", events)
	}
}

func TestProvisionRecipeTerminatesWhenPauseFails(t *testing.T) {
	r := mustRecipe(t, testRecipe)
	f := &recipeFakeLifecycle{
		pauseErr: errors.New("snapshot failed"),
		execResult: func([]string) (int, string, error) {
			return 0, "", errors.New("exec transport closed")
		},
	}
	box := testBox()
	st := newRecipeTestStore(t, box)
	var errOut bytes.Buffer
	if err := provisionRecipe(context.Background(), f, st, box, r, false, &errOut); err == nil {
		t.Fatal("want error")
	}
	if f.terminated != 1 {
		t.Errorf("terminated %d, want 1", f.terminated)
	}
	got, _ := st.GetBox(context.Background(), "b")
	if got.Status != types.StatusStopped {
		t.Errorf("stored status = %s, want stopped", got.Status)
	}
	if !strings.Contains(errOut.String(), "modalbox rm b") {
		t.Errorf("no removal hint:\n%s", errOut.String())
	}
}

func TestProvisionRecipeCancelledStillPauses(t *testing.T) {
	r := mustRecipe(t, testRecipe)
	ctx, cancel := context.WithCancel(context.Background())
	f := &recipeFakeLifecycle{execResult: func(argv []string) (int, string, error) {
		if execKind(argv) == "setup" {
			cancel()
			return 0, "", context.Canceled
		}
		return 0, "", nil
	}}
	box := testBox()
	if err := provisionRecipe(ctx, f, newRecipeTestStore(t, box), box, r, false, io.Discard); err == nil {
		t.Fatal("want error")
	}
	if f.paused != 1 {
		t.Errorf("Ctrl-C during setup must still pause the box (paused %d)", f.paused)
	}
}

func TestRecipeCommands(t *testing.T) {
	run := func(args ...string) (string, error) {
		root := newRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(args)
		err := root.Execute()
		return out.String(), err
	}
	out, err := run("recipe", "ls")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"comfyui", "blender", "trellis", "hunyuan3d", "untested"} {
		if !strings.Contains(out, n) {
			t.Errorf("recipe ls missing %q:\n%s", n, out)
		}
	}
	out, err = run("recipe", "show", "blender")
	if err != nil || !strings.Contains(out, `name = "blender"`) {
		t.Errorf("recipe show: %v\n%s", err, out)
	}
	out, err = run("recipe", "check", "comfyui", "nosuch")
	if err == nil || !strings.Contains(out, "comfyui: ok") || !strings.Contains(out, "nosuch:") {
		t.Errorf("recipe check: %v\n%s", err, out)
	}
	var _ *cobra.Command = newRecipeCmd()
}
