package batch

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// runFake answers run's own scripts without a shell. The tests in cmd/modalbox
// run them for real.
type runFake struct {
	forkFake
	work    func(ctx context.Context, env map[string]string) (stdout, stderr string, code int, err error)
	collect func(box string) error // nil error: one file arrives
}

func (f *runFake) ExecStream(ctx context.Context, b *types.Box, argv []string, o *types.ExecOpts) (*types.ExecPipes, error) {
	switch {
	case slices.Contains(argv, "modalbox-run-prepare"), len(argv) == 1 && argv[0] == "true":
		return execResult(strings.NewReader("")), nil
	case slices.Contains(argv, "modalbox-run-input"):
		p := execResult(strings.NewReader(""))
		p.Stdin = discard{}
		return p, nil
	case slices.Contains(argv, "modalbox-run-collect"):
		if f.collect != nil {
			if err := f.collect(b.Name); err != nil {
				return nil, err
			}
		}
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Name: "out.txt", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("ok"))
		_ = tw.Close()
		return execResult(&buf), nil
	}
	stdout, stderr, code, err := f.work(ctx, o.Env)
	p := execResult(strings.NewReader(stdout))
	p.Stderr = io.NopCloser(strings.NewReader(stderr))
	p.WaitContextFunc = func(context.Context) (int, error) { return code, err }
	return p, nil
}

func historyDeps(t *testing.T, lc *runFake) (Deps, types.RunStore) {
	t.Helper()
	deps := forkDeps(forkStore(t), &lc.forkFake, "r1")
	deps.Lifecycle = lc
	deps.RunsDir = filepath.Join(t.TempDir(), "state", "runs")
	return deps, deps.Store.(types.RunStore)
}

func mustGetRun(t *testing.T, st types.RunStore) (*types.RunRecord, []*types.RunItemRecord) {
	t.Helper()
	run, err := st.GetRun(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	items, err := st.ListRunItems(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	return run, items
}

func mustRead(t *testing.T, elem ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestHistoryOfARunPerSandbox(t *testing.T) {
	lc := &runFake{work: func(_ context.Context, env map[string]string) (string, string, int, error) {
		return "out " + env["MODALBOX_RUN_INDEX"] + "\npartial", "warn\n", 0, nil
	}}
	deps, st := historyDeps(t, lc)
	var out, errOut bytes.Buffer
	deps.Out, deps.ErrOut = &out, &errOut
	envFile := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envFile, []byte("API_TOKEN=hunter2-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	res, err := Run(context.Background(), deps, Options{Count: 2, Command: []string{"work"}, EnvFile: envFile, CollectDir: "got", Secrets: []string{"hf"}, Volumes: []string{"v:/data"}, JSON: true})
	if err != nil {
		t.Fatal(err)
	}
	if lc.opts[0].EnvVars["API_TOKEN"] != "hunter2-secret" {
		t.Error("the sandbox did not get the variable")
	}
	if out.Len() > 0 {
		t.Errorf("stdout must stay free for the JSON document: %q", out.String())
	}

	run, items := mustGetRun(t, st)
	if run.Status != types.RunStatusOK || !run.OK || run.FinishedAt.IsZero() || run.SandboxesCount != 2 || run.EstUSD != res.Estimate.USD || len(items) != 0 {
		t.Errorf("run = %+v, %d items", run, len(items))
	}
	if s := run.Spec; s.EnvFile != envFile || s.CollectBaseDir != "got" || !filepath.IsAbs(s.CollectDir) || s.LocalDir == "" || s.Secrets[0] != "hf" || s.Volumes[0].MountPath != "/data" || s.MaxRuntimeSecs != 3600 {
		t.Errorf("spec = %+v", s)
	}
	record, _ := json.Marshal(run)
	if strings.Contains(string(record)+run.ResultJSON, "hunter2") {
		t.Errorf("the value of a variable was saved: %s %s", record, run.ResultJSON)
	}
	var saved Result
	if err := json.Unmarshal([]byte(run.ResultJSON), &saved); err != nil {
		t.Fatal(err)
	}
	if s := saved.Sandboxes[1]; s.Name != "run-r1-1" || s.Status != fanout.StateRemoved || s.ExitCode == nil || !s.Ran || s.Output != filepath.Join("got", "r1", "run-r1-1") {
		t.Errorf("sandbox from the saved result = %+v", s)
	}

	if res.LogDir != filepath.Join(deps.RunsDir, "r1") || run.LogDir != res.LogDir {
		t.Errorf("log dir %q, on record %q", res.LogDir, run.LogDir)
	}
	for i, name := range SandboxNames(run) {
		log := mustRead(t, run.LogDir, SandboxLogFile(name))
		for _, want := range []string{"out " + string(rune('0'+i)) + "\n", "partial\n", "warn\n"} {
			if !strings.Contains(log, want) {
				t.Errorf("%s: %q is not in %q", name, want, log)
			}
		}
	}
	if log := mustRead(t, run.LogDir, RunLogFile); !strings.Contains(log, "Plan: run r1") || !strings.Contains(log, "[run-r1-0] removed") || !strings.Contains(log, "Run r1 ended (ok)") || strings.Contains(log, "partial") {
		t.Errorf("run.log = %q", log)
	}
	if runtime.GOOS != "windows" {
		_ = filepath.WalkDir(deps.RunsDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				t.Fatal(err)
			}
			info, _ := d.Info()
			want := os.FileMode(0o600)
			if d.IsDir() {
				want = 0o700
			}
			if info.Mode().Perm() != want {
				t.Errorf("%s has mode %v", path, info.Mode())
			}
			return nil
		})
	}
}

func TestHistoryOfItems(t *testing.T) {
	var st types.RunStore
	status := func(index string) string {
		items, _ := st.ListRunItems(context.Background(), "r1")
		for _, it := range items {
			if it.Value == index {
				return it.Status
			}
		}
		return ""
	}
	tries := map[string]int{}
	seen := map[string]string{}
	var last string
	lc := &runFake{}
	lc.work = func(_ context.Context, env map[string]string) (string, string, int, error) {
		item := env["MODALBOX_ITEM"]
		last = item
		tries[item]++
		seen["while "+item+" runs"] = status(item)
		if item == "b" {
			seen["a before b"] = status("a")
			seen["c before its turn"] = status("c")
		}
		if tries[item] == 1 && item != "a" && item != "b" || item == "bad" {
			return item + " fails\n", "", 3, nil
		}
		return item + " works\n", "", 0, nil
	}
	lc.collect = func(string) error {
		seen["while "+last+" is copied"] = status(last)
		if last == "c" {
			return fanout.Permanent(errors.New("disk full"))
		}
		return nil
	}
	deps, rs := historyDeps(t, lc)
	st = rs
	dir := t.TempDir()
	// The only sandbox takes the items in order, and then those that failed, the
	// last one first. It stops at "c", so "never" gets no second try.
	_, err := Run(context.Background(), deps, Options{Count: 1, Items: []string{"never", "c", "a", "b", "flaky", "bad"}, Retries: 1, CollectDir: dir, Command: []string{"work", "{}"}})
	if err == nil {
		t.Fatal("no error")
	}
	for what, want := range map[string]string{
		"while a runs": "running", "while a is copied": types.RunItemCollecting, "a before b": "done", "c before its turn": "pending", "while c is copied": types.RunItemCollecting,
	} {
		if seen[what] != want {
			t.Errorf("%s: status %q, want %q", what, seen[what], want)
		}
	}

	run, items := mustGetRun(t, st)
	// a, b and flaky; bad failed and c was not copied.
	if run.Status != types.RunStatusFailed || run.ItemsTotal != 6 || run.ItemsDone != 3 || run.ItemsFailed != 2 || len(run.Problems) == 0 {
		t.Errorf("run = %+v", run)
	}
	if len(items) != 6 {
		t.Fatalf("%d items", len(items))
	}
	if it := items[1]; it.Status != "done" || !strings.Contains(it.CollectError, "disk full") || it.Output != "" {
		t.Errorf("item whose output was not copied = %+v", it)
	}
	if it := items[0]; it.Status != fanout.ItemNotRun {
		t.Errorf("item that nobody took = %+v", it)
	}
	if it := items[2]; it.Output != filepath.Join(dir, "r1", "item-2-a") || it.LogFile != "items/item-2-a.log" {
		t.Errorf("item = %+v", it)
	}
	var attempts []fanout.Attempt
	if err := json.Unmarshal([]byte(items[4].AttemptsJSON), &attempts); err != nil || len(attempts) != 2 || *attempts[0].ExitCode != 3 || *attempts[1].ExitCode != 0 {
		t.Errorf("attempts = %s, %v", items[4].AttemptsJSON, err)
	}
	if got, want := mustRead(t, run.LogDir, items[4].LogFile), "=== attempt 1 on run-r1-0 ===\nflaky fails\n=== attempt 2 on run-r1-0 ===\nflaky works\n"; got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
}

func TestHistoryOfAnInterruptedRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lc := &runFake{work: func(ctx context.Context, env map[string]string) (string, string, int, error) {
		if env["MODALBOX_ITEM"] == "b" {
			cancel()
			return "half\n", "", -1, context.Canceled
		}
		return "", "", 0, nil
	}}
	deps, st := historyDeps(t, lc)
	var early types.RunStatus
	lc.onRemoved = func(string) { // while the sandbox is torn down
		for end := time.Now().Add(5 * time.Second); early != types.RunStatusInterrupted && time.Now().Before(end); time.Sleep(time.Millisecond) {
			if run, err := st.GetRun(context.Background(), "r1"); err == nil {
				early = run.Status
			}
		}
	}
	if _, err := Run(ctx, deps, Options{Count: 1, Items: []string{"a", "b", "c"}, Command: []string{"work"}}); err == nil {
		t.Fatal("no error")
	}
	if early != types.RunStatusInterrupted {
		t.Errorf("status during teardown = %q", early)
	}
	run, items := mustGetRun(t, st)
	if run.Status != types.RunStatusInterrupted || !run.Interrupted || run.OK || run.ItemsDone != 1 || run.ItemsFailed != 0 || run.FinishedAt.IsZero() || run.ResultJSON == "" {
		t.Errorf("run = %+v", run)
	}
	if got := items[0].Status + "," + items[1].Status + "," + items[2].Status; got != "done,interrupted,interrupted" {
		t.Errorf("items = %s", got)
	}
	if log := mustRead(t, run.LogDir, items[1].LogFile); !strings.Contains(log, "half\n") || !strings.Contains(log, "=== interrupted ===") {
		t.Errorf("log = %q", log)
	}
}

// brokenHistory is a store whose run history cannot be written.
type brokenHistory struct {
	types.Store
	types.RunStore
}

func (brokenHistory) CreateRun(context.Context, *types.RunRecord) error {
	return errors.New("database is locked")
}

func TestARunNeedsNeitherHistoryNorLogs(t *testing.T) {
	work := func(context.Context, map[string]string) (string, string, int, error) { return "hello\n", "", 0, nil }
	opts := Options{Items: []string{"a", "b"}, Command: []string{"work"}}

	deps, st := historyDeps(t, &runFake{work: work})
	var out, errOut bytes.Buffer
	deps.Out, deps.ErrOut = &out, &errOut
	deps.Store = brokenHistory{deps.Store, st}
	if err := os.WriteFile(filepath.Dir(deps.RunsDir), nil, 0o600); err != nil { // not a directory
		t.Fatal(err)
	}
	res, err := Run(context.Background(), deps, opts)
	if err != nil || res.LogDir != "" || strings.Count(out.String(), "hello") != 2 {
		t.Errorf("err = %v, log dir = %q, output %q", err, res.LogDir, out.String())
	}
	for _, want := range []string{"logs of this run are not saved", "database is locked"} {
		if strings.Count(errOut.String(), want) != 1 {
			t.Errorf("%q is not there once in %q", want, errOut.String())
		}
	}

	// A store without a history, and no directory for logs.
	deps, _ = historyDeps(t, &runFake{work: work})
	deps.Store, deps.RunsDir = struct{ types.Store }{deps.Store}, ""
	if res, err := Run(context.Background(), deps, opts); err != nil || res.LogDir != "" {
		t.Errorf("err = %v, log dir = %q", err, res.LogDir)
	}
}

func TestARunThatDoesNotStartLeavesNothing(t *testing.T) {
	deps, st := historyDeps(t, &runFake{})
	if _, err := Run(context.Background(), deps, Options{From: "no-such-box", Command: []string{"work"}}); err == nil {
		t.Fatal("no error")
	}
	if _, err := st.GetRun(context.Background(), "r1"); !errors.Is(err, types.ErrRunNotFound) {
		t.Errorf("it is on record: %v", err)
	}
	if entries, _ := os.ReadDir(deps.RunsDir); len(entries) != 0 {
		t.Errorf("logs left behind: %v", entries)
	}
}

func TestRunIDsInTheHistoryAreNotReused(t *testing.T) {
	deps, st := historyDeps(t, &runFake{work: func(context.Context, map[string]string) (string, string, int, error) { return "", "", 0, nil }})
	if err := st.CreateRun(context.Background(), &types.RunRecord{ID: "r1"}); err != nil {
		t.Fatal(err)
	}
	ids := []string{"r1", "r2"}
	deps.NewRunID = func() (string, error) { id := ids[0]; ids = ids[1:]; return id, nil }
	if res, err := Run(context.Background(), deps, Options{Command: []string{"work"}}); err != nil || res.RunID != "r2" {
		t.Errorf("res = %+v, err = %v", res, err)
	}
	if _, err := Run(context.Background(), deps, Options{RunID: "r1", Command: []string{"work"}}); err == nil || !strings.Contains(err.Error(), "modalbox run show r1") {
		t.Errorf("err = %v", err)
	}
}

// The history has the sandboxes that were lost, why, and what replaced them.
func TestHistoryOfLostSandboxes(t *testing.T) {
	run := func(t *testing.T, f *lostFake, opts Options) (*types.RunRecord, []*types.RunItemRecord) {
		t.Helper()
		st := forkStore(t)
		deps := lostDeps(st, f, io.Discard)
		deps.NewRunID = func() (string, error) { return "r1", nil }
		deps.RunsDir = filepath.Join(t.TempDir(), "runs")
		opts.Command = []string{"work"}
		if _, err := Run(context.Background(), deps, opts); err != nil {
			t.Fatal(err)
		}
		rec, items := mustGetRun(t, st.(types.RunStore))
		var saved Result
		if err := json.Unmarshal([]byte(rec.ResultJSON), &saved); err != nil {
			t.Fatal(err)
		}
		if a, b := saved.Sandboxes[0], saved.Sandboxes[1]; a.TerminationReason != "preempted" || a.ReplacedBy != "run-r1-0-r1" || b.Name != a.ReplacedBy || b.Replaces != "run-r1-0" || b.TerminationReason != "" {
			t.Errorf("saved sandboxes = %+v, %+v", a, b)
		}
		return rec, items
	}

	t.Run("per sandbox", func(t *testing.T) {
		f := newLostFake()
		f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
			if box == "run-r1-0" {
				return f.lose(box, types.TerminationPreempted)
			}
			return 0, nil
		}
		rec, _ := run(t, f, Options{Count: 2})
		names := []string{"run-r1-0", "run-r1-0-r1", "run-r1-1"}
		if got := SandboxNames(rec); rec.SandboxesCount != 2 || !slices.Equal(got, names) {
			t.Errorf("names = %v of %d", got, rec.SandboxesCount)
		}
		for i, name := range names {
			want := "output from " + name + "\n"
			if i == 0 {
				want += "=== the sandbox has ended: preempted ===\n"
			}
			if log := mustRead(t, rec.LogDir, SandboxLogFile(name)); log != want {
				t.Errorf("log of %s = %q, want %q", name, log, want)
			}
		}
		withoutLogs := *rec
		withoutLogs.LogDir = ""
		if got := SandboxNames(&withoutLogs); !slices.Equal(got, names) {
			t.Errorf("names without logs = %v", got)
		}
		// If modalbox had been killed, the logs would tell which replacements ran.
		rec.ResultJSON = ""
		if got := SandboxNames(rec); !slices.Equal(got, names) {
			t.Errorf("names without a result = %v", got)
		}
	})

	t.Run("items", func(t *testing.T) {
		f := newLostFake()
		f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
			if box == "run-r1-0" {
				return f.lose(box, types.TerminationPreempted)
			}
			return 0, nil
		}
		rec, items := run(t, f, Options{Count: 1, Items: []string{"a"}})
		if it := items[0]; it.Status != fanout.ItemDone || !strings.Contains(it.AttemptsJSON, `"termination_reason":"preempted"`) || !strings.Contains(it.AttemptsJSON, `"sandbox":"run-r1-0-r1"`) {
			t.Errorf("item = %+v", it)
		}
		want := "=== attempt 1 on run-r1-0 ===\noutput from run-r1-0\n=== the sandbox has ended: preempted ===\n" +
			"=== attempt 2 on run-r1-0-r1 ===\noutput from run-r1-0-r1\n"
		if log := mustRead(t, rec.LogDir, items[0].LogFile); log != want {
			t.Errorf("log = %q, want %q", log, want)
		}
	})
}

// While a lost sandbox is being replaced, its item is on record as waiting, with
// the reason: modalbox may be killed before the replacement is there.
func TestHistoryOfAReleasedItem(t *testing.T) {
	st := forkStore(t)
	f := newLostFake()
	var seen []types.RunItemRecord
	f.onCreate = func(ctx context.Context, name string) error {
		if name != "run-r1-0-r1" {
			return nil
		}
		items, err := st.(types.RunStore).ListRunItems(ctx, "r1")
		for _, it := range items {
			seen = append(seen, *it)
		}
		return err
	}
	f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
		if box == "run-r1-0" {
			return f.lose(box, types.TerminationPreempted)
		}
		return 0, nil
	}
	deps := lostDeps(st, f, io.Discard)
	deps.NewRunID = func() (string, error) { return "r1", nil }
	if _, err := Run(context.Background(), deps, Options{Count: 1, Items: []string{"a"}, Command: []string{"work"}}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Status != fanout.ItemPending || !strings.Contains(seen[0].AttemptsJSON, `"termination_reason":"preempted"`) {
		t.Errorf("items during the replacement = %+v", seen)
	}
}
