package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// resumeHarness does runs r1, r2, ... that share a store.
type resumeHarness struct {
	t      *testing.T
	lc     *runFake
	deps   Deps
	st     types.RunStore
	errOut bytes.Buffer
	runs   int

	mu   sync.Mutex
	envs []map[string]string // of the commands since the last run began
	fail map[string]bool     // items, or run indexes, that exit with 3
}

func newResumeHarness(t *testing.T) *resumeHarness {
	h := &resumeHarness{t: t, lc: &runFake{}, fail: map[string]bool{}}
	h.lc.work = func(_ context.Context, env map[string]string) (string, string, int, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.envs = append(h.envs, env)
		key := env["MODALBOX_ITEM"]
		if key == "" {
			key = env["MODALBOX_RUN_INDEX"]
		}
		code := 0
		if h.fail[key] {
			code = 3
		}
		return key + " in " + env["MODALBOX_RUN_ID"] + "\n", "", code, nil
	}
	h.deps, h.st = historyDeps(t, h.lc)
	h.deps.ErrOut = &h.errOut
	h.deps.LockDir = filepath.Join(t.TempDir(), "locks")
	h.deps.NewRunID = func() (string, error) { h.runs++; return fmt.Sprintf("r%d", h.runs), nil }
	return h
}

func (h *resumeHarness) run(opts Options) (*Result, error) {
	h.envs, h.lc.opts = nil, nil
	h.errOut.Reset()
	return Run(context.Background(), h.deps, opts)
}

// mustRun is run for one that has to end with ok.
func (h *resumeHarness) mustRun(ok bool, opts Options) *Result {
	h.t.Helper()
	res, err := h.run(opts)
	if res == nil || res.OK != ok || (err == nil) != ok {
		h.t.Fatalf("res = %+v, err = %v, want ok = %v\n%s", res, err, ok, h.errOut.String())
	}
	return res
}

// refused is run for one that must fail before it creates anything.
func (h *resumeHarness) refused(opts Options, want string) {
	h.t.Helper()
	res, err := h.run(opts)
	if err == nil || res != nil || !strings.Contains(err.Error(), want) {
		h.t.Errorf("res = %+v, err = %v, want %q", res, err, want)
	}
	if len(h.lc.opts) != 0 {
		h.t.Errorf("%d sandboxes were created", len(h.lc.opts))
	}
}

// ran lists the values of a variable in the commands of the last run, sorted.
func (h *resumeHarness) ran(name string) string {
	var out []string
	for _, env := range h.envs {
		out = append(out, env[name])
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

func (h *resumeHarness) record(id string) (*types.RunRecord, []*types.RunItemRecord) {
	h.t.Helper()
	run, err := h.st.GetRun(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	items, err := h.st.ListRunItems(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return run, items
}

func letters(n int) []string {
	var out []string
	for i := range n {
		out = append(out, string(rune('a'+i)))
	}
	return out
}

func mustWrite(t *testing.T, text string, elem ...string) string {
	t.Helper()
	name := filepath.Join(elem...)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return strings.Join(out, " ")
}

func TestResumeItems(t *testing.T) {
	h, dir := newResumeHarness(t), t.TempDir()
	h.fail["b"], h.fail["k"] = true, true
	h.mustRun(false, Options{Count: 3, Items: letters(12), CollectDir: dir, Command: []string{"work", "{}"}})
	root := filepath.Join(dir, "r1")
	keep := mustWrite(t, "mine", root, "item-00-a", "note.txt")
	mustWrite(t, "old", root, "item-01-b", "stale.txt")

	h.fail["k"] = false
	h.fail["b"] = true
	res := h.mustRun(false, Options{Resume: "r1"})
	if got := h.ran("MODALBOX_ITEM") + " " + h.ran("MODALBOX_ITEM_INDEX"); got != "b,k 1,10" {
		t.Errorf("ran %s", got)
	}
	if len(h.lc.opts) != 2 || res.Count != 2 || res.RunID != "r2" || res.ParentRunID != "r1" || res.Skipped != 10 || len(res.Items) != 12 || res.CollectDir != root {
		t.Errorf("%d creates, res = %+v", len(h.lc.opts), res)
	}
	if !strings.Contains(h.errOut.String(), "Continuing run r1: 10 of 12 items already complete, 2 to run.") || strings.Contains(h.errOut.String(), "reduced") {
		t.Errorf("progress:\n%s", h.errOut.String())
	}
	if got := names(t, dir); got != "r1" {
		t.Errorf("collected into %s", got)
	}
	if got := names(t, root); len(strings.Fields(got)) != 12 || !strings.HasPrefix(got, "item-00-a item-01-b ") {
		t.Errorf("outputs: %s", got)
	}
	if mustRead(t, keep) != "mine" {
		t.Error("the output of a finished item was touched")
	}
	if got := names(t, filepath.Join(root, "item-01-b")); got != "out.txt" {
		t.Errorf("the output of the first attempt is still there: %s", got)
	}
	run, items := h.record("r2")
	if run.ParentRunID != "r1" || run.ItemsTotal != 12 || run.ItemsDone != 11 || run.ItemsFailed != 1 || run.CollectDir != root || len(items) != 12 {
		t.Errorf("run = %+v, %d items", run, len(items))
	}
	if it := items[0]; it.Status != "done" || it.Output != filepath.Join(root, "item-00-a") || !strings.Contains(it.AttemptsJSON, "run-r1-") {
		t.Errorf("item from the first run = %+v", it)
	}

	// The first run's logs are not needed to show the second.
	if err := os.RemoveAll(filepath.Join(h.deps.RunsDir, "r1")); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, run.LogDir, items[0].LogFile); !strings.Contains(got, "a in r1\n") {
		t.Errorf("log of item 0 = %q", got)
	}
	if got := mustRead(t, run.LogDir, items[1].LogFile); !strings.Contains(got, "b in r2\n") || strings.Contains(got, "r1") {
		t.Errorf("log of item 1 = %q", got)
	}

	// The first run would do "k" again, and replace its output.
	h.refused(Options{Resume: "r1"}, "already continued by run r2, which has the results of both; use --resume r2")

	h.fail["b"] = false
	res = h.mustRun(true, Options{Resume: "r2"})
	if h.ran("MODALBOX_ITEM_INDEX") != "1" || res.ParentRunID != "r2" || res.Skipped != 11 || res.CollectDir != root {
		t.Errorf("ran %s, res = %+v", h.ran("MODALBOX_ITEM_INDEX"), res)
	}
	h.refused(Options{Resume: "r1"}, "use --resume r3")

	res = h.mustRun(true, Options{Resume: "r3"})
	if len(h.lc.opts) != 0 || res.RunID != "" || res.ParentRunID != "r3" || res.Skipped != 12 || res.Count != 0 || len(res.Items) != 12 {
		t.Errorf("%d creates, res = %+v", len(h.lc.opts), res)
	}
	if data, err := json.Marshal(res); err != nil || !strings.Contains(string(data), `"sandboxes":[]`) {
		t.Errorf("JSON: %s, %v", data, err)
	}
	if _, err := h.st.GetRun(context.Background(), "r4"); !errors.Is(err, types.ErrRunNotFound) {
		t.Errorf("a run without work is on record: %v", err)
	}
}

// What a killed run left: only an item whose output has certainly arrived is done.
func TestResumeRunsUnfinishedItemsAgain(t *testing.T) {
	h, root := newResumeHarness(t), filepath.Join(t.TempDir(), "r0")
	items := []types.RunItemRecord{
		{Status: "done", Output: filepath.Join(root, "item-0-a")},
		{Status: "done", CollectNote: "no output files"},
		{Status: "done"},
		{Status: "done", CollectError: "stream reset"},
		{Status: "done", Output: filepath.Join(root, "item-4-e")}, // deleted since
		{Status: types.RunItemCollecting},
		{Status: "running"},
		{Status: "pending"},
		{Status: "failed"},
		// The last one was never written.
	}
	ctx := context.Background()
	if err := h.st.CreateRun(ctx, &types.RunRecord{ID: "r0", Mode: ModeItems, Status: types.RunStatusRunning, SandboxesCount: 2, Spec: &types.RunSpec{
		Mode: ModeItems, Command: []string{"work"}, Profile: "dev", Count: 2, BaseName: "run", Parallel: 2, CollectBaseDir: filepath.Dir(root), CollectDir: root,
		OutputPath: "/home/dev/outputs", Workdir: "/home/dev/workspace", After: "rm", MaxRuntimeSecs: 3600, Items: letters(10)}}); err != nil {
		t.Fatal(err)
	}
	for i, it := range items {
		it.RunID, it.Index, it.Value = "r0", i, letters(10)[i]
		if err := h.st.UpsertRunItem(ctx, &it); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, "good", root, "item-0-a", "out.txt")
	mustWrite(t, "half", root, "item-3-d.partial", "out.txt")
	mustWrite(t, "half", root, ".item-5-f.tmp-123", "out.txt")
	mustWrite(t, "old", root, "item-8-i", "old.txt")
	if err := h.deps.Store.CreateBox(ctx, &types.Box{Name: "run-r0-1", SandboxID: "sb-left", Status: types.StatusRunning}); err != nil {
		t.Fatal(err)
	}

	h.mustRun(true, Options{Resume: "r0"})
	if got := h.ran("MODALBOX_ITEM"); got != "c,d,e,f,g,h,i,j" {
		t.Errorf("ran %s", got)
	}
	if got := names(t, root); got != "item-0-a item-2-c item-3-d item-4-e item-5-f item-6-g item-7-h item-8-i item-9-j" {
		t.Errorf("outputs: %s", got)
	}
	if mustRead(t, root, "item-0-a", "out.txt") != "good" || names(t, filepath.Join(root, "item-8-i")) != "out.txt" {
		t.Error("wrong output")
	}
	for _, want := range []string{"1 item had succeeded, but the collected output is not there any more", "run r0 left 1 sandbox: run-r0-1 (running)"} {
		if !strings.Contains(h.errOut.String(), want) {
			t.Errorf("no %q in:\n%s", want, h.errOut.String())
		}
	}
}

// An old output goes away only when there is a complete new one.
func TestResumeKeepsOldOutputUntilTheNewOneIsThere(t *testing.T) {
	h, dir := newResumeHarness(t), t.TempDir()
	h.fail["a"] = true
	h.mustRun(false, Options{Items: []string{"a"}, CollectDir: dir, Command: []string{"work"}})
	old := mustWrite(t, "old", dir, "r1", "item-0-a", "old.txt")
	h.fail["a"] = false
	h.lc.collect = func(string) error { return fanout.Permanent(errors.New("disk full")) }
	h.mustRun(false, Options{Resume: "r1"})
	if mustRead(t, old) != "old" {
		t.Error("the old output is gone")
	}
	if len(h.lc.paused) != 1 {
		t.Errorf("paused %v, want the sandbox with the only copy", h.lc.paused)
	}
	h.lc.collect = nil
	h.mustRun(true, Options{Resume: "r2"})
	if got := names(t, filepath.Dir(old)); got != "out.txt" {
		t.Errorf("output = %s", got)
	}
}

func TestResumePerSandbox(t *testing.T) {
	h, dir := newResumeHarness(t), t.TempDir()
	h.fail["1"], h.fail["3"] = true, true
	h.mustRun(false, Options{Count: 4, CollectDir: dir, Command: []string{"work"}})
	h.refused(Options{Resume: "r1", Count: 2}, "-n cannot be changed")

	h.fail["3"] = false
	res := h.mustRun(false, Options{Resume: "r1", Count: 4})
	if h.ran("MODALBOX_RUN_INDEX") != "1,3" || h.ran("MODALBOX_RUN_COUNT") != "4,4" || h.ran("MODALBOX_RUN_NAME") != "run-r2-1,run-r2-3" {
		t.Errorf("ran %v", h.envs)
	}
	if len(h.lc.opts) != 2 || res.Count != 2 || res.Skipped != 2 || len(res.Problems) != 1 {
		t.Errorf("%d creates, res = %+v", len(h.lc.opts), res)
	}
	var got []string
	for _, s := range res.Sandboxes {
		got = append(got, fmt.Sprint(s.Index, s.Name, s.FromRun))
	}
	if strings.Join(got, " ") != "0run-r1-0r1 1run-r2-1 2run-r1-2r1 3run-r2-3" {
		t.Errorf("sandboxes: %v", got)
	}
	run, _ := h.record("r2")
	if run.SandboxesCount != 2 || run.Spec.Count != 4 || strings.Join(SandboxNames(run), " ") != "run-r1-0 run-r2-1 run-r1-2 run-r2-3" {
		t.Errorf("run = %+v, sandboxes %v", run, SandboxNames(run))
	}
	if log := mustRead(t, run.LogDir, SandboxLogFile("run-r1-2")); !strings.Contains(log, "2 in r1") {
		t.Errorf("log = %q", log)
	}
	run.ResultJSON = ""
	if got := strings.Join(SandboxNames(run), " "); got != "run-r2-1 run-r2-3" {
		t.Errorf("sandboxes of the run if it had been killed: %s", got)
	}
	if got := names(t, filepath.Join(dir, "r1")); got != "run-r1-0 run-r1-1 run-r1-2 run-r1-3 run-r2-1 run-r2-3" {
		t.Errorf("outputs: %s", got)
	}

	// Output that is gone is made again.
	if err := os.RemoveAll(filepath.Join(dir, "r1", "run-r1-2")); err != nil {
		t.Fatal(err)
	}
	h.fail["1"] = false
	res = h.mustRun(true, Options{Resume: "r2"})
	if h.ran("MODALBOX_RUN_INDEX") != "1,2" || res.Sandboxes[0].FromRun != "r1" || res.Sandboxes[3].FromRun != "r2" {
		t.Errorf("ran %v, res = %+v", h.envs, res)
	}
	res = h.mustRun(true, Options{Resume: "r3"})
	if len(h.lc.opts) != 0 || res.RunID != "" || res.Skipped != 4 || len(res.Sandboxes) != 4 {
		t.Errorf("%d creates, res = %+v", len(h.lc.opts), res)
	}
}

func TestResumeOfAKilledRunPerSandbox(t *testing.T) {
	h := newResumeHarness(t)
	h.fail["0"] = true
	h.mustRun(false, Options{Count: 2, Command: []string{"work"}})
	run, _ := h.record("r1")
	killed := *run
	killed.ID, killed.ParentRunID, killed.Status, killed.ResultJSON, killed.FinishedAt = "k1", "r1", types.RunStatusRunning, "", time.Time{}
	killed.StartedAt = time.Now()
	if err := h.st.CreateRun(context.Background(), &killed); err != nil {
		t.Fatal(err)
	}
	h.refused(Options{Resume: "k1"}, "killed before it could save how its sandboxes ended")
	h.refused(Options{Resume: "k1"}, "modalbox run show k1")
	h.refused(Options{Resume: "k1"}, "--resume r1")
	// Nothing goes on from there, so its parent can still be continued.
	h.fail["0"] = false
	h.mustRun(true, Options{Resume: "r1"})
}

func TestResumeRefusals(t *testing.T) {
	h := newResumeHarness(t)
	h.fail["a"] = true
	opts := Options{Items: []string{"a"}, Command: []string{"work"}}

	// While a run is going on, and while one continues it.
	work := h.lc.work
	var during []error
	h.lc.work = func(ctx context.Context, env map[string]string) (string, string, int, error) {
		for _, id := range []string{"r1", "r2"} {
			release, err := core.LockRun(h.deps.LockDir, id)
			if err == nil {
				release()
			}
			during = append(during, err)
		}
		return work(ctx, env)
	}
	h.mustRun(false, opts)
	h.mustRun(false, Options{Resume: "r1"})
	if len(during) != 4 || !errors.Is(during[0], core.ErrRunLocked) || during[1] != nil || !errors.Is(during[2], core.ErrRunLocked) || !errors.Is(during[3], core.ErrRunLocked) {
		t.Errorf("locks during the runs: %v", during)
	}

	release, err := core.LockRun(h.deps.LockDir, "r2")
	if err != nil {
		t.Fatalf("a finished run is still locked: %v", err)
	}
	h.refused(Options{Resume: "r2"}, "run r2 is still running (or already being resumed) in another process")
	release()

	h.refused(Options{Resume: "nope"}, "run not found: nope (see `modalbox run ls`)")
	if _, err := os.Stat(filepath.Join(h.deps.LockDir, "run_nope.lock")); err == nil {
		t.Error("a lock file for a run that does not exist")
	}
	if err := h.st.CreateRun(context.Background(), &types.RunRecord{ID: "nospec"}); err != nil {
		t.Fatal(err)
	}
	h.refused(Options{Resume: "nospec"}, "does not say what the run was asked to do")
	h.refused(Options{Resume: "nospec"}, "does not say") // the lock was released

	h.deps.LockDir = ""
	h.refused(Options{Resume: "r2"}, "directory for locks")
}

func TestResumeFromAnotherDirectory(t *testing.T) {
	h, dir := newResumeHarness(t), t.TempDir()
	mustWrite(t, "x", dir, "in", "scene.blend")
	env := mustWrite(t, "TOKEN=one\n", dir, "conf", ".env")
	mustWrite(t, demoRecipe, dir, "demo.toml")
	t.Chdir(dir)
	h.fail["0"] = true
	h.mustRun(false, Options{Recipe: "./demo.toml", SkipSetup: true, EnvFile: "conf/.env", CollectDir: "out", Inputs: []string{"in/scene.blend:/home/dev/in/s.blend"}, Command: []string{"work"}})
	run, _ := h.record("r1")

	t.Chdir(t.TempDir())
	if err := os.Rename(env, env+"x"); err != nil {
		t.Fatal(err)
	}
	h.refused(Options{Resume: "r1"}, "open env file")
	if err := os.Rename(env+"x", env); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "in"), filepath.Join(dir, "in2")); err != nil {
		t.Fatal(err)
	}
	h.refused(Options{Resume: "r1"}, "--input "+filepath.Join(run.Spec.LocalDir, "in", "scene.blend"))
	if err := os.Rename(filepath.Join(dir, "in2"), filepath.Join(dir, "in")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "out", "r1")); err != nil {
		t.Errorf("a refused resume deleted the collect directory: %v", err)
	}

	h.fail["0"] = false
	res := h.mustRun(true, Options{Resume: "r1"})
	if len(res.Inputs) != 1 || !filepath.IsAbs(res.Inputs[0].Local) || res.Inputs[0].Remote != "/home/dev/in/s.blend" || h.lc.opts[0].EnvVars["TOKEN"] != "one" || res.Recipe != "demo" {
		t.Errorf("res = %+v, create = %+v", res, h.lc.opts[0])
	}
	if got := names(t, filepath.Join(dir, "out", "r1")); got != "run-r1-0 run-r2-0" {
		t.Errorf("outputs: %s", got)
	}
	if got := names(t, "."); got != "" {
		t.Errorf("written to the new directory: %s", got)
	}
}

const demoRecipe = `name = "demo"
description = "d"
status = "untested"
status_note = "n"
licence = "GPL"

[box]
profile = "gpu"
gpu = ["L4"]
volumes = ["weights:/weights"]
secrets = ["hf"]

[env]
MODE = "fast"

[image]
base = "ubuntu:24.04"

[setup]
timeout = "30m"
commands = ["echo setup"]

[batch]
output_dir = "/home/dev/batch-out"
command = 'work "$MODALBOX_ITEM" {}'
`

// A run goes on from the image that --from or the recipe's setup had led to.
func TestResumeFromThePinnedImage(t *testing.T) {
	h, dir := newResumeHarness(t), t.TempDir()
	file := mustWrite(t, demoRecipe, dir, "demo.toml")
	spec := types.RunSpec{Mode: ModeItems, Profile: "gpu", GPU: "L4", Count: 2, BaseName: "job", Parallel: 4, OutputPath: "/home/dev/outputs", Workdir: "/home/dev/workspace",
		After: "rm", MaxRuntimeSecs: 3600, Items: []string{"a", "b"}, Image: "im-pinned", Command: []string{"/bin/bash", "-c", "old command {}"}}
	for id, change := range map[string]func(s *types.RunSpec){
		"from":   func(s *types.RunSpec) { s.From = "dev1" },
		"recipe": func(s *types.RunSpec) { s.Recipe, s.BatchCommand = file, true },
		"both":   func(s *types.RunSpec) { s.Recipe, s.BatchCommand, s.From = file, true, "dev1" },
	} {
		s := spec
		change(&s)
		if err := h.st.CreateRun(context.Background(), &types.RunRecord{ID: id, Mode: ModeItems, Spec: &s}); err != nil {
			t.Fatal(err)
		}
		h.fail["b"] = true
		res := h.mustRun(false, Options{Resume: id})
		if len(h.lc.opts) != 2 { // none for the setup
			t.Fatalf("%s: %d creates", id, len(h.lc.opts))
		}
		o := h.lc.opts[0]
		if o.Image != "im-pinned" || o.ImageBuild.IsSet() || h.lc.snapshots != 0 || !strings.HasPrefix(o.Name, "job-") {
			t.Errorf("%s: create = %+v", id, o)
		}
		if s.Recipe != "" && (o.EnvVars["MODE"] != "fast" || !slices.Contains(o.Secrets, "hf") || len(o.Volumes) != 1) {
			t.Errorf("%s: the recipe was not applied: %+v", id, o)
		}
		run, _ := h.record(res.RunID)
		if run.From != s.From || run.Spec.From != s.From || run.Spec.Image != "im-pinned" || run.Spec.SkipSetup || run.Spec.BatchCommand != s.BatchCommand || run.Spec.Command[2] != "old command {}" {
			t.Errorf("%s: spec = %+v", id, run.Spec)
		}
		h.fail["b"] = false
		if h.mustRun(true, Options{Resume: res.RunID}); h.lc.opts[0].Image != "im-pinned" || h.ran("MODALBOX_ITEM") != "b" {
			t.Errorf("%s: second resume from %q ran %s", id, h.lc.opts[0].Image, h.ran("MODALBOX_ITEM"))
		}
	}
}

func TestResumeOverrides(t *testing.T) {
	h := newResumeHarness(t)
	for _, it := range letters(5) {
		h.fail[it] = it != "a"
	}
	h.mustRun(false, Options{Count: 1, Items: letters(5), Retries: 1, Timeout: time.Minute, Tags: map[string]string{"team": "x"}, Command: []string{"work"}})
	run, _ := h.record("r1")

	var out bytes.Buffer
	h.deps.Out = &out
	res := h.mustRun(false, Options{Resume: "r1", JSON: true, Count: 9, GPU: "L4", After: "pause", MaxRuntime: 2 * time.Hour, NoTimeout: true, NoRetries: true, BaseName: "again"})
	if out.Len() != 0 || res.Count != 4 || res.GPU != "L4" || res.Profile != "gpu" || res.After != "pause" || res.MaxRuntimeSecs != 7200 || res.TimeoutSecs != 0 || res.Retries != 0 || len(h.envs) != 4 {
		t.Errorf("stdout %q, %d commands, res = %+v", out.String(), len(h.envs), res)
	}
	if o := h.lc.opts[0]; o.Tags["team"] != "x" || o.Tags[fanout.TagRun] != "r2" || !strings.HasPrefix(o.Name, "again-r2-") {
		t.Errorf("create = %+v", o)
	}
	if !strings.Contains(h.errOut.String(), "-n 9 reduced to 4: only 4 items are left") {
		t.Errorf("progress:\n%s", h.errOut.String())
	}
	if run.Spec.Retries != 1 || run.Spec.TimeoutSecs != 60 {
		t.Errorf("spec = %+v", run.Spec)
	}

	// Without flags, the values of the run that is continued.
	res = h.mustRun(false, Options{Resume: "r2", Retries: 2, After: "rm"})
	if res.GPU != "L4" || res.MaxRuntimeSecs != 7200 || res.Retries != 2 || res.After != "rm" || len(h.envs) != 12 || !strings.HasPrefix(h.lc.opts[0].Name, "again-r3-") {
		t.Errorf("%d commands, res = %+v", len(h.envs), res)
	}
	h.refused(Options{Resume: "r3", After: "nuke"}, "--after must be")
}

// lostRuns does runs r1, r2, ... whose sandboxes can be lost.
func lostRuns(t *testing.T, f *lostFake) (Deps, types.RunStore, *bytes.Buffer) {
	t.Helper()
	st, log, n := forkStore(t), &bytes.Buffer{}, 0
	deps := lostDeps(st, f, log)
	deps.NewRunID = func() (string, error) { n++; return fmt.Sprintf("r%d", n), nil }
	deps.RunsDir, deps.LockDir = filepath.Join(t.TempDir(), "runs"), filepath.Join(t.TempDir(), "locks")
	return deps, st.(types.RunStore), log
}

func sandboxList(res *Result) string {
	var out []string
	for _, s := range res.Sandboxes {
		text := fmt.Sprintf("%d:%s", s.Index, s.Name)
		if s.FromRun != "" {
			text += "(" + s.FromRun + ")"
		}
		out = append(out, text)
	}
	return strings.Join(out, " ")
}

func TestResumeAfterReplacementsPerSandbox(t *testing.T) {
	f, dir := newLostFake(), t.TempDir()
	// In the first run 0 is lost and its replacement succeeds, and 2 fails. In the
	// second, 2 is lost and replaced too.
	f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
		switch box {
		case "run-r1-0", "run-r2-2":
			return f.lose(box, types.TerminationPreempted)
		case "run-r1-2":
			return 3, nil
		}
		return 0, nil
	}
	deps, st, log := lostRuns(t, f)
	ctx := context.Background()
	res, err := Run(ctx, deps, Options{Count: 3, CollectDir: dir, Command: []string{"work"}})
	if err == nil || sandboxList(res) != "0:run-r1-0 0:run-r1-0-r1 1:run-r1-1 2:run-r1-2" {
		t.Fatalf("first run: %s, %v", sandboxList(res), err)
	}
	// As if the first run had left a replacement behind.
	if err := deps.Store.CreateBox(ctx, &types.Box{Name: "run-r1-2-r1", SandboxID: "sb-left", Status: types.StatusRunning}); err != nil {
		t.Fatal(err)
	}

	f.opts, f.envs = nil, nil
	res, err = Run(ctx, deps, Options{Resume: "r1"})
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if got := strings.Join(f.created(), " "); got != "run-r2-2 run-r2-2-r1" {
		t.Errorf("created %s", got)
	}
	if got := sandboxList(res); got != "0:run-r1-0-r1(r1) 1:run-r1-1(r1) 2:run-r2-2 2:run-r2-2-r1" || res.Count != 1 || res.Skipped != 2 {
		t.Errorf("sandboxes %s, res = %+v", got, res)
	}
	for _, env := range f.envs {
		if env["MODALBOX_RUN_INDEX"] != "2" || env["MODALBOX_RUN_COUNT"] != "3" {
			t.Errorf("env = %v", env)
		}
	}
	if !strings.Contains(log.String(), "run r1 left 1 sandbox: run-r1-2-r1 (running)") {
		t.Errorf("the replacement that was left behind is not reported:\n%s", log)
	}
	if got := names(t, filepath.Join(dir, "r1")); got != "run-r1-0-r1 run-r1-1 run-r1-2 run-r2-2-r1" {
		t.Errorf("outputs: %s", got)
	}

	run, err := st.GetRun(ctx, "r2")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(SandboxNames(run), " "); got != "run-r1-0-r1 run-r1-1 run-r2-2 run-r2-2-r1" {
		t.Errorf("SandboxNames = %s", got)
	}
	if got := mustRead(t, run.LogDir, SandboxLogFile("run-r1-0-r1")); !strings.Contains(got, "output from run-r1-0-r1") {
		t.Errorf("log = %q", got)
	}
	run.ResultJSON = "" // as if it had been killed
	if got := strings.Join(SandboxNames(run), " "); got != "run-r2-2 run-r2-2-r1" {
		t.Errorf("SandboxNames without a result = %s", got)
	}
	if got := strings.Join(PossibleSandboxNames(run), " "); got != "run-r2-2 run-r2-2-r1 run-r2-2-r2" {
		t.Errorf("PossibleSandboxNames = %s", got)
	}

	f.opts = nil
	if res, err = Run(ctx, deps, Options{Resume: "r2"}); err != nil || len(f.opts) != 0 || res.Skipped != 3 || sandboxList(res) != "0:run-r1-0-r1(r1) 1:run-r1-1(r1) 2:run-r2-2-r1(r2)" {
		t.Errorf("%d creates, sandboxes %s, err = %v", len(f.opts), sandboxList(res), err)
	}
}

func TestResumeAfterReplacementsWithItems(t *testing.T) {
	f, dir := newLostFake(), t.TempDir()
	lost := true // every sandbox that takes b
	f.command = func(_ context.Context, box string, env map[string]string) (int, error) {
		if env["MODALBOX_ITEM"] == "b" && (lost || box == "run-r2-0") {
			return f.lose(box, types.TerminationPreempted)
		}
		return 0, nil
	}
	deps, st, log := lostRuns(t, f)
	ctx := context.Background()
	res, err := Run(ctx, deps, Options{Count: 1, Items: []string{"a", "b", "c"}, CollectDir: dir, Command: []string{"work"}})
	if err == nil || res.Items[0].Status != fanout.ItemDone || res.Items[1].Status != fanout.ItemNotRun || len(f.opts) != 1+MaxReplacementsPerSlot {
		t.Fatalf("first run: %d creates, res = %+v, err = %v", len(f.opts), res, err)
	}
	mustWrite(t, "old", dir, "r1", "item-1-b", "stale.txt")

	lost = false
	f.opts, f.envs = nil, nil
	if res, err = Run(ctx, deps, Options{Resume: "r1"}); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if got := strings.Join(f.created(), " "); got != "run-r2-0 run-r2-0-r1" || res.Count != 1 || res.Skipped != 1 {
		t.Errorf("created %s, res = %+v", got, res)
	}
	var ran []string
	for _, env := range f.envs {
		ran = append(ran, env["MODALBOX_ITEM"]+env["MODALBOX_ITEM_INDEX"])
	}
	if strings.Join(ran, " ") != "b1 b1 c2" {
		t.Errorf("ran %v", ran)
	}
	if got := names(t, filepath.Join(dir, "r1", "item-1-b")); got != "from.txt" {
		t.Errorf("output of b: %s", got)
	}
	run, err := st.GetRun(ctx, "r2")
	if err != nil || run.ItemsDone != 3 || run.SandboxesCount != 1 {
		t.Errorf("run = %+v, %v", run, err)
	}
}

func TestReplacementNamesOfAResumedRunMustBeFree(t *testing.T) {
	st := forkStore(t, "run-r1-3-r2", "run-r2-0-r1")
	ids := []string{"r1", "r2"}
	gen := func() (string, error) { id := ids[0]; ids = ids[1:]; return id, nil }
	id, names, err := allocateNames(context.Background(), st, gen, Options{BaseName: "run", Count: 4}, []int{1, 3})
	if err != nil || id != "r2" || strings.Join(names, " ") != "run-r2-1 run-r2-3" {
		t.Errorf("id = %s, names = %v, err = %v", id, names, err)
	}
}
