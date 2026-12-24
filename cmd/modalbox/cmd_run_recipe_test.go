package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const runRecipeTOML = `name = "demo"
description = "d"
status = "untested"
status_note = "n"
licence = "GPL"

[box]
profile = "gpu"
gpu = ["L4", "A10G"]
ports = [8188]
volumes = ["weights:/weights"]
secrets = ["hf"]

[env]
MODE = "fast"

[image]
base = "ubuntu:24.04"
commands = ["RUN echo hi"]

[setup]
timeout = "30m"
commands = ["echo setup"]

[service]
port = 8188
command = "sleep 1"

[batch]
output_dir = "/home/dev/batch-out"
command = '''
d={}
echo "$MODALBOX_RUN_INDEX/$MODALBOX_RUN_COUNT ${MODALBOX_ITEM:-none} $d" > "$MODALBOX_OUTPUT/r.txt"
'''
`

// recipeRunLifecycle answers the recipe's own execs (write files, setup) with
// scripted exit codes; everything else runs for real through runFakeLifecycle.
type recipeRunLifecycle struct {
	*runFakeLifecycle
	mu         sync.Mutex
	setupCode  int
	setups     int
	snapErr    error
	termErr    error
	snapshots  []string // box names
	duringSnap func()
	onSetup    func()
}

func (f *recipeRunLifecycle) ExecStream(ctx context.Context, box *types.Box, argv []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
	joined := strings.Join(argv, " ")
	switch {
	case strings.Contains(joined, recipe.SetupScriptPath()):
		f.mu.Lock()
		f.setups++
		code, hook := f.setupCode, f.onSetup
		f.mu.Unlock()
		if hook != nil {
			hook()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		if code != 0 {
			return localExecPipes(ctx, []string{"/bin/bash", "-c", "exit 7"}, nil)
		}
		return localExecPipes(ctx, []string{"true"}, nil)
	case strings.Contains(joined, recipe.BoxDir):
		return localExecPipes(ctx, []string{"true"}, nil)
	}
	return f.runFakeLifecycle.ExecStream(ctx, box, argv, opts)
}

func (f *recipeRunLifecycle) Snapshot(ctx context.Context, box *types.Box) (string, error) {
	if f.duringSnap != nil {
		f.duringSnap()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshots = append(f.snapshots, box.Name)
	if f.snapErr != nil {
		return "", f.snapErr
	}
	return "im-prep" + strings.Repeat("x", len(f.snapshots)), nil
}

func (f *recipeRunLifecycle) Terminate(ctx context.Context, box *types.Box) error {
	if f.termErr != nil && strings.HasPrefix(box.Name, "prep-") {
		return f.termErr
	}
	return f.runFakeLifecycle.Terminate(ctx, box)
}

type recipeRunHarness struct {
	*runHarness
	rl   *recipeRunLifecycle
	path string
}

func newRecipeRunHarness(t *testing.T) *recipeRunHarness {
	t.Helper()
	h := newRunHarness(t)
	rh := &recipeRunHarness{runHarness: h, rl: &recipeRunLifecycle{runFakeLifecycle: h.lc}, path: filepath.Join(t.TempDir(), "demo.toml")}
	rh.write(t, runRecipeTOML)
	return rh
}

func (h *recipeRunHarness) write(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(h.path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (h *recipeRunHarness) deps() runDeps {
	d := h.runHarness.deps()
	d.Lifecycle = h.rl
	d.NewRunID = nil
	return d
}

func (h *recipeRunHarness) snapshots(t *testing.T) []*types.Snapshot {
	t.Helper()
	snaps, err := h.st.ListSnapshots(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return snaps
}

func (h *recipeRunHarness) requireNothingLeft(t *testing.T) {
	t.Helper()
	boxes, err := h.st.ListBoxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range boxes {
		t.Errorf("box %s left behind", b.Name)
	}
	if got, want := len(h.rl.terminated), len(h.rl.createOpts); got != want {
		t.Errorf("%d sandboxes created, %d terminated", want, got)
	}
}

func (h *recipeRunHarness) run(t *testing.T, mut func(*runOptions)) error {
	t.Helper()
	h.out.Reset()
	h.errOut.Reset()
	o := runOptions{Recipe: h.path}
	if mut != nil {
		mut(&o)
	}
	return runRun(context.Background(), h.deps(), o)
}

func (h *recipeRunHarness) planPrepare(t *testing.T) *batch.PreparePlan {
	t.Helper()
	plan, err := batch.PlanPrepare(context.Background(), h.deps(), runOptions{Recipe: h.path})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestRunRecipePreparesOnceThenReuses(t *testing.T) {
	h := newRecipeRunHarness(t)
	collect := t.TempDir()
	before := h.planPrepare(t)
	if before.Saved != nil || len(before.Notice) != 4 || len(h.rl.createOpts) != 0 {
		t.Errorf("plan before = %+v", before)
	}
	if err := h.run(t, func(o *runOptions) { o.Count = 2; o.CollectDir = collect; o.RunID = "first" }); err != nil {
		t.Fatalf("%v\n%s", err, h.errOut)
	}
	if !strings.Contains(h.errOut.String(), strings.Join(before.Notice, "\n")) {
		t.Errorf("the run did not announce what was planned, %q:\n%s", before.Notice, h.errOut)
	}
	if after := h.planPrepare(t); after.Saved == nil || after.Saved.ImageID != "im-prepx" || after.Notice != nil {
		t.Errorf("plan after = %+v", after)
	}
	if h.rl.setups != 1 || len(h.rl.createOpts) != 3 {
		t.Fatalf("setups=%d creates=%d", h.rl.setups, len(h.rl.createOpts))
	}
	prep := h.rl.createOpts[0]
	if !strings.HasPrefix(prep.Name, "prep-demo-") || !prep.ImageBuild.IsSet() || prep.GPU != "L4,A10G" || len(prep.Services) != 0 ||
		prep.Tags["modalbox_run"] != "first" || prep.SessionSecs != 60*60 || len(prep.ExtraPorts) != 0 {
		t.Errorf("prepare create opts = %+v", prep)
	}
	for _, c := range h.rl.createOpts[1:] {
		if c.Image != "im-prepx" || c.ImageBuild.IsSet() || c.GPU != "L4,A10G" || len(c.Services) != 0 || len(c.ExtraPorts) != 0 || c.EnvVars["MODE"] != "fast" ||
			len(c.Volumes) != 1 || c.Secrets[0] != "hf" || c.Tags["modalbox_run"] != "first" || c.Tags["modalbox_recipe"] != "demo" {
			t.Errorf("run create opts = %+v", c)
		}
	}
	// The user's variables are removed from the disk before the snapshot.
	last := h.lc.execs[0]
	if last.box != prep.Name || !strings.Contains(strings.Join(last.argv, " "), "/home/dev/.modalbox_env /weights") {
		t.Errorf("finalize exec = %+v", last)
	}
	plan := h.errOut.String()
	costAt, createAt := strings.Index(plan, "This costs extra"), strings.Index(plan, "creating to prepare")
	if !strings.Contains(plan, "Licence of recipe \"demo\":\n  GPL\n") {
		t.Errorf("the licence is not shown before preparing:\n%s", plan)
	}
	if costAt < 0 || createAt < costAt || !strings.Contains(plan, "at most 30m: up to ~$") {
		t.Errorf("cost must be announced before the prepare sandbox is created:\n%s", plan)
	}
	if !strings.Contains(h.out.String(), "modalbox cost --filter modalbox_run=first") || !strings.Contains(h.out.String(), "not what Modal billed") {
		t.Errorf("summary lacks cost lines:\n%s", h.out)
	}
	// {} in a recipe's script is code, not a placeholder.
	if got := readFile(t, filepath.Join(collect, "first", "run-first-1", "r.txt")); got != "1/2 none {}\n" {
		t.Errorf("output = %q", got)
	}
	h.requireNothingLeft(t)

	// Second run, with batch, GPU, idle and comments edited: straight to work.
	edited := strings.NewReplacer(`"L4", "A10G"`, `"A10G"`, "echo \"$MODALBOX", "echo  \"$MODALBOX", `description = "d"`, "description = \"e\" # c", `"GPL"`, `"MIT"`).Replace(runRecipeTOML)
	h.write(t, edited)
	if err := h.run(t, func(o *runOptions) { o.Items = []string{"a.png"}; o.CollectDir = collect; o.RunID = "second" }); err != nil {
		t.Fatalf("%v\n%s", err, h.errOut)
	}
	if h.rl.setups != 1 || len(h.rl.createOpts) != 4 || h.rl.createOpts[3].Image != "im-prepx" {
		t.Errorf("second run prepared again: setups=%d creates=%d", h.rl.setups, len(h.rl.createOpts))
	}
	if s := h.errOut.String(); strings.Contains(s, "costs extra") || strings.Contains(s, "Licence") {
		t.Errorf("cached run announces a prepare:\n%s", h.errOut)
	}
	if got := readFile(t, filepath.Join(collect, "second", "item-0-a.png", "r.txt")); got != "0/1 a.png {}\n" {
		t.Errorf("item output = %q", got)
	}
}

func TestRunRecipeEditsGetTheirOwnSnapshot(t *testing.T) {
	h := newRecipeRunHarness(t)
	envFile := filepath.Join(t.TempDir(), "x.env")
	if err := os.WriteFile(envFile, []byte("MODE=slow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	otherKey := filepath.Join(t.TempDir(), "y.env")
	if err := os.WriteFile(otherKey, []byte("TOKEN=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := 0
	step := func(name, text string, fresh bool, mut func(*runOptions)) {
		t.Helper()
		h.write(t, text)
		if err := h.run(t, mut); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, h.errOut)
		}
		if fresh {
			want++
		}
		if h.rl.setups != want {
			t.Errorf("%s: %d setups so far, want %d", name, h.rl.setups, want)
			want = h.rl.setups
		}
	}
	rep := func(a, b string) string {
		if !strings.Contains(runRecipeTOML, a) {
			t.Fatalf("recipe has no %q", a)
		}
		return strings.Replace(runRecipeTOML, a, b, 1)
	}
	step("first", runRecipeTOML, true, nil)
	step("setup", rep("echo setup", "echo setup2"), true, nil)
	step("image", rep("RUN echo hi", "RUN echo ho"), true, nil)
	step("service", rep("sleep 1", "sleep 2"), false, nil)
	step("env", rep(`"fast"`, `"best"`), true, nil)
	step("volume", rep("weights:/weights", "other:/weights"), true, nil)
	step("--volume", runRecipeTOML, true, func(o *runOptions) { o.Volumes = []string{"mine:/weights"} })
	step("--env-file, recipe key", runRecipeTOML, true, func(o *runOptions) { o.EnvFile = envFile })
	step("--env-file, other key", runRecipeTOML, false, func(o *runOptions) { o.EnvFile = otherKey })
	step("--image", runRecipeTOML, true, func(o *runOptions) { o.Image = "debian:12" })
	step("--gpu", runRecipeTOML, false, func(o *runOptions) { o.GPU = "H100" })
	step("unchanged", runRecipeTOML, false, nil)
	step("--rebuild", runRecipeTOML, true, func(o *runOptions) { o.Rebuild = true })
	step("after rebuild", runRecipeTOML, false, nil)
	step("--skip-setup", runRecipeTOML, false, func(o *runOptions) { o.SkipSetup = true })
	if last := h.rl.createOpts[len(h.rl.createOpts)-1]; !last.ImageBuild.IsSet() {
		t.Errorf("--skip-setup must start from the recipe's image: %+v", last)
	}
}

func TestRunRecipeExpiredSnapshotIsReplaced(t *testing.T) {
	h := newRecipeRunHarness(t)
	if err := h.run(t, nil); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	snap := h.snapshots(t)[0]
	if err := h.st.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatal(err)
	}
	snap.CreatedAt = time.Now().Add(-31 * 24 * time.Hour)
	if err := h.st.CreateSnapshot(ctx, snap); err != nil {
		t.Fatal(err)
	}
	// A rebuild that fails keeps the old record.
	h.rl.setupCode = 7
	if err := h.run(t, nil); err == nil {
		t.Fatal("want an error")
	}
	if s := h.snapshots(t); len(s) != 1 || s[0].ImageID != "im-prepx" {
		t.Errorf("failed rebuild changed the record: %+v", s)
	}
	h.rl.setupCode = 0
	if err := h.run(t, nil); err != nil {
		t.Fatal(err)
	}
	if s := h.snapshots(t); len(s) != 1 || s[0].ImageID != "im-prepxx" || !strings.Contains(h.errOut.String(), "has expired on Modal") {
		t.Errorf("snapshots = %+v\n%s", s, h.errOut)
	}
}

// Snapshots that core records as never expiring are used however old they are,
// and one replaced by --rebuild stays listed so its image can be deleted.
func TestRunRecipeKeptSnapshotAndRebuild(t *testing.T) {
	h := newRecipeRunHarness(t)
	ctx := context.Background()
	images := h.st.(types.SnapshotImageStore)
	for _, id := range []string{"im-prepx", "im-prepxx"} {
		if err := images.RecordSnapshotImage(ctx, &types.ImageInfo{ImageID: id, Kind: types.ImageKindSaved, NoExpiry: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.run(t, nil); err != nil {
		t.Fatal(err)
	}
	snap := h.snapshots(t)[0]
	if err := h.st.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatal(err)
	}
	snap.CreatedAt = time.Now().Add(-400 * 24 * time.Hour)
	if err := h.st.CreateSnapshot(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err := h.run(t, nil); err != nil || h.rl.setups != 1 {
		t.Fatalf("err=%v setups=%d", err, h.rl.setups)
	}

	h.out.Reset()
	if err := runRecipePrepare(ctx, h.deps(), runOptions{Recipe: h.path, Rebuild: true}); err != nil {
		t.Fatal(err)
	}
	byID := map[string]string{}
	for _, s := range h.snapshots(t) {
		byID[s.ID] = s.ImageID
	}
	replaced := ""
	for id := range byID {
		if strings.HasPrefix(id, snap.ID+"-replaced-") {
			replaced = id
		}
	}
	if len(byID) != 2 || byID[snap.ID] != "im-prepxx" || byID[replaced] != "im-prepx" || !strings.Contains(h.errOut.String(), "modalbox snapshot rm "+replaced) {
		t.Errorf("snapshots = %v\n%s", byID, h.errOut)
	}
	if strings.Contains(h.out.String(), "prepared again after") {
		t.Errorf("snapshot without expiry reported as expiring:\n%s", h.out)
	}
}

func TestRunRecipeFailedPrepareLeavesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		mut  func(h *recipeRunHarness)
		want string
	}{
		"setup":    {func(h *recipeRunHarness) { h.rl.setupCode = 7 }, "setup failed: exit status 7"},
		"snapshot": {func(h *recipeRunHarness) { h.rl.snapErr = errors.New("snap boom") }, "snap boom"},
		"finalize": {func(h *recipeRunHarness) {
			h.lc.execErr = func(*types.Box, []string) error { return errors.New("exec boom") }
		}, "exec boom"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecipeRunHarness(t)
			tc.mut(h)
			err := h.run(t, func(o *runOptions) { o.Count = 3 })
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "sandbox was removed and no snapshot was saved") {
				t.Fatalf("err = %v", err)
			}
			if len(h.rl.createOpts) != 1 {
				t.Errorf("%d sandboxes created after a failed prepare", len(h.rl.createOpts))
			}
			if s := h.snapshots(t); len(s) != 0 {
				t.Errorf("snapshot recorded: %+v", s[0])
			}
			if !strings.Contains(h.errOut.String(), "Cost of the failed preparation") {
				t.Errorf("no cost of the failure:\n%s", h.errOut)
			}
			h.requireNothingLeft(t)
		})
	}
}

func TestRunRecipePrepareInterrupted(t *testing.T) {
	h := newRecipeRunHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.rl.onSetup = cancel
	err := runRun(ctx, h.deps(), runOptions{Recipe: h.path})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v", err)
	}
	if len(h.snapshots(t)) != 0 {
		t.Error("snapshot recorded after an interrupt")
	}
	h.requireNothingLeft(t)

	// Interrupted once the snapshot exists: it is kept, no run sandbox is made.
	h = newRecipeRunHarness(t)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	h.rl.duringSnap = cancel
	err = runRun(ctx, h.deps(), runOptions{Recipe: h.path})
	if err == nil || !strings.Contains(err.Error(), "interrupted after preparing") {
		t.Fatalf("err = %v", err)
	}
	if len(h.snapshots(t)) != 1 || len(h.rl.createOpts) != 1 {
		t.Errorf("snapshots=%d creates=%d", len(h.snapshots(t)), len(h.rl.createOpts))
	}
	h.requireNothingLeft(t)
}

func TestRunRecipePrepareBoxNotRemoved(t *testing.T) {
	h := newRecipeRunHarness(t)
	h.rl.termErr = errors.New("modal down")
	err := h.run(t, nil)
	if err == nil || !strings.Contains(err.Error(), "may still be billing") || !strings.Contains(err.Error(), "modalbox rm prep-demo-") {
		t.Fatalf("err = %v", err)
	}
	// The leftover box also stops a second prepare from paying again.
	h.rl.termErr = nil
	err = h.run(t, func(o *runOptions) { o.Rebuild = true })
	if !errors.Is(err, types.ErrBoxExists) || h.rl.setups != 1 {
		t.Errorf("err = %v setups = %d", err, h.rl.setups)
	}
}

func TestRunRecipeFrom(t *testing.T) {
	h := newRecipeRunHarness(t)
	src := forkSourceBox("dev1")
	if err := h.st.CreateBox(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if err := h.run(t, func(o *runOptions) { o.From = "dev1" }); err == nil || !strings.Contains(err.Error(), "--skip-setup") || len(h.rl.createOpts) != 0 {
		t.Fatalf("err = %v", err)
	}
	if err := h.run(t, func(o *runOptions) { o.From = "dev1"; o.SkipSetup = true }); err != nil {
		t.Fatalf("%v\n%s", err, h.errOut)
	}
	if h.rl.setups != 0 || h.rl.createOpts[0].Image != "im-prepx" {
		t.Errorf("setups %d opts %+v", h.rl.setups, h.rl.createOpts[0])
	}
}

func TestRunRecipeOptionErrors(t *testing.T) {
	h := newRecipeRunHarness(t)
	for name, tc := range map[string]struct {
		o    runOptions
		want string
	}{
		"rebuild without recipe":    {runOptions{Command: []string{"true"}, Rebuild: true}, "require --recipe"},
		"skip-setup without recipe": {runOptions{Command: []string{"true"}, SkipSetup: true}, "require --recipe"},
		"both":                      {runOptions{Recipe: h.path, Rebuild: true, SkipSetup: true}, "cannot combine"},
		"output on recipe volume":   {runOptions{Recipe: h.path, OutputPath: "/weights/out"}, "Modal Volume"},
		"own tag":                   {runOptions{Command: []string{"true"}, Tags: map[string]string{"modalbox_run": "x"}}, "set by modalbox"},
		"reserved tag":              {runOptions{Command: []string{"true"}, Tags: map[string]string{"modalbox_box": "x"}}, "reserved"},
		"unknown recipe":            {runOptions{Recipe: "nope"}, "nope"},
	} {
		if err := runRun(context.Background(), h.deps(), tc.o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if len(h.rl.createOpts) != 0 {
		t.Error("invalid options created a sandbox")
	}
}

func TestRunRecipeJSONAndPrepareCommand(t *testing.T) {
	h := newRecipeRunHarness(t)
	if err := runRecipePrepare(context.Background(), h.deps(), runOptions{Recipe: h.path, JSON: true, RunID: "prep1"}); err != nil {
		t.Fatalf("%v\n%s", err, h.errOut)
	}
	var p batch.Prepared
	if err := json.Unmarshal(h.out.Bytes(), &p); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, h.out)
	}
	if p.Cached || p.ImageID != "im-prepx" || p.Estimate == nil || p.BilledCostCommand != "modalbox cost --filter modalbox_run=prep1" ||
		p.UsableUntil == nil || p.UsableUntil.Sub(p.CreatedAt).Round(time.Minute) != 29*24*time.Hour {
		t.Errorf("prepared = %+v", p)
	}
	h.requireNothingLeft(t)

	if err := h.run(t, func(o *runOptions) { o.JSON = true; o.RunID = "r2"; o.Tags = map[string]string{"team": "x"} }); err != nil {
		t.Fatal(err)
	}
	var res struct {
		Recipe   string            `json:"recipe"`
		Prepared *batch.Prepared   `json:"prepared"`
		Tags     map[string]string `json:"tags"`
		Cost     struct {
			USD     *float64 `json:"usd"`
			Seconds float64  `json:"sandbox_seconds"`
			Note    string   `json:"note"`
			Upper   bool     `json:"upper_bound"`
		} `json:"cost_estimate"`
		Billed    string           `json:"billed_cost_command"`
		Sandboxes []map[string]any `json:"sandboxes"`
	}
	if err := json.Unmarshal(h.out.Bytes(), &res); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, h.out)
	}
	if h.rl.setups != 1 || res.Recipe != "demo" || res.Prepared == nil || !res.Prepared.Cached || res.Tags["team"] != "x" || res.Tags["modalbox_run"] != "r2" {
		t.Errorf("result = %+v", res)
	}
	if res.Cost.USD == nil || *res.Cost.USD <= 0 || res.Cost.Seconds <= 0 || !res.Cost.Upper || !strings.Contains(res.Cost.Note, "estimate") ||
		res.Billed != "modalbox cost --filter modalbox_run=r2" || res.Sandboxes[0]["running_secs"].(float64) <= 0 {
		t.Errorf("cost = %+v", res)
	}
}

func TestForkTagsAndEstimate(t *testing.T) {
	src := forkSourceBox("dev1")
	src.Tags = map[string]string{"team": "gfx", "modalbox_run": "old", "stage": "a"}
	h := newForkHarness(t, src)
	deps := h.deps()
	deps.NewRunID = func() (string, error) { return "fk1", nil }
	if err := runFork(context.Background(), deps, forkOptions{Source: "dev1", Count: 2, Parallel: 2, JSON: true, Tags: map[string]string{"stage": "b"}}); err != nil {
		t.Fatal(err)
	}
	for _, o := range h.lc.createOpts {
		if len(o.Tags) != 3 || o.Tags["team"] != "gfx" || o.Tags["stage"] != "b" || o.Tags["modalbox_run"] != "fk1" {
			t.Errorf("tags = %v", o.Tags)
		}
	}
	var res forkResult
	if err := json.Unmarshal(h.out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.RunID != "fk1" || res.BilledCostCommand != "modalbox cost --filter modalbox_run=fk1" || res.Estimate.StillRunning != 2 ||
		!strings.Contains(res.BilledCostNote, "2 persistent (sx-) sandboxes cannot carry tags") {
		t.Errorf("result = %+v", res)
	}
	if src.Tags["modalbox_run"] != "old" {
		t.Error("source box's tags were modified")
	}
	if err := runFork(context.Background(), deps, forkOptions{Source: "dev1", Count: 1, Parallel: 1, Tags: map[string]string{"modalbox_run": "x"}}); err == nil {
		t.Error("--tag modalbox_run accepted")
	}
}
