package batch

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// lostFake is a Modal whose sandboxes can end by themselves. Every exec in one that
// has ended fails, and InspectTermination says why it ended.
type lostFake struct {
	mu         sync.Mutex
	opts       []types.CreateOpts
	ended      map[string]*types.TerminationInfo
	uploads    map[string]int
	envs       []map[string]string // of the user's command, in order
	paused     []string
	terminated []string

	// command is the user's command. It returns the exit code or an error.
	command func(ctx context.Context, box string, env map[string]string) (int, error)
	// onExec can end a sandbox before the exec, whose kind is prepare, input,
	// collect, probe or command.
	onExec     func(box, kind string)
	onCreate   func(ctx context.Context, name string) error
	noSnapshot bool // Modal has no disk of a sandbox that has ended
	persistent bool
}

func newLostFake() *lostFake {
	return &lostFake{ended: map[string]*types.TerminationInfo{}, uploads: map[string]int{}}
}

func (f *lostFake) end(box string, reason types.TerminationReason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended[box] = &types.TerminationInfo{Terminated: true, Reason: reason, RawReason: string(reason)}
}

func (f *lostFake) isEnded(box string) *types.TerminationInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ended[box]
}

func (f *lostFake) created() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for _, o := range f.opts {
		names = append(names, o.Name)
	}
	return names
}

func (f *lostFake) Create(ctx context.Context, o types.CreateOpts) (*types.Box, error) {
	f.mu.Lock()
	f.opts = append(f.opts, o)
	f.mu.Unlock()
	if f.onCreate != nil {
		if err := f.onCreate(ctx, o.Name); err != nil {
			return nil, err
		}
	}
	prefix := "sb-"
	if f.persistent {
		prefix = "sx-"
	}
	now := time.Now().UTC()
	return &types.Box{Name: o.Name, SandboxID: prefix + o.Name, Profile: o.Profile, Runtime: o.Runtime, GPU: o.GPU, AuthToken: o.AuthToken, Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now}, nil
}

func (f *lostFake) InspectTermination(_ context.Context, b *types.Box) (*types.TerminationInfo, error) {
	if b.IsPersistent() {
		return nil, nil
	}
	if info := f.isEnded(b.Name); info != nil {
		return info, nil
	}
	return &types.TerminationInfo{}, nil
}

func (f *lostFake) Pause(_ context.Context, b *types.Box) (*types.Box, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended[b.Name] != nil && f.noSnapshot {
		return nil, fmt.Errorf("%w: no snapshot", types.ErrSandboxStopped)
	}
	f.paused = append(f.paused, b.Name)
	c := *b
	c.Status = types.StatusPaused
	return &c, nil
}

func (f *lostFake) Terminate(_ context.Context, b *types.Box) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated = append(f.terminated, b.Name)
	return nil
}

func (f *lostFake) ExecStream(ctx context.Context, b *types.Box, argv []string, o *types.ExecOpts) (*types.ExecPipes, error) {
	kind := "command"
	for marker, k := range map[string]string{"modalbox-run-prepare": "prepare", "modalbox-run-input": "input", "modalbox-run-collect": "collect"} {
		if slices.Contains(argv, marker) {
			kind = k
		}
	}
	if slices.Equal(argv, []string{"true"}) {
		kind = "probe"
	}
	if f.onExec != nil {
		f.onExec(b.Name, kind)
	}
	if f.isEnded(b.Name) != nil {
		return nil, errors.New("exec: the task is not running")
	}
	pipes := &types.ExecPipes{Stdin: discard{}, Stdout: io.NopCloser(strings.NewReader("")), Stderr: io.NopCloser(strings.NewReader("")),
		WaitContextFunc: func(context.Context) (int, error) { return 0, nil }}
	switch kind {
	case "input":
		f.mu.Lock()
		f.uploads[b.Name]++
		f.mu.Unlock()
	case "collect":
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Name: "./from.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(b.Name))})
		_, _ = io.WriteString(tw, b.Name)
		_ = tw.Close()
		pipes.Stdout = io.NopCloser(&buf)
	case "command":
		f.mu.Lock()
		f.envs = append(f.envs, o.Env)
		f.mu.Unlock()
		pipes.Stdout = io.NopCloser(strings.NewReader("output from " + b.Name + "\n"))
		pipes.WaitContextFunc = func(ctx context.Context) (int, error) {
			if f.command == nil {
				return 0, nil
			}
			return f.command(ctx, b.Name, o.Env)
		}
	}
	return pipes, nil
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
func (discard) Close() error                { return nil }

func (f *lostFake) EnsureRunning(_ context.Context, b *types.Box) (*types.Box, error) { return b, nil }
func (f *lostFake) Snapshot(context.Context, *types.Box) (string, error)              { return "im-src", nil }
func (f *lostFake) CheckAuth(context.Context) error                                   { return nil }
func (f *lostFake) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	return types.StatusRunning, nil
}

// lose is a command that ends its sandbox and is killed by that.
func (f *lostFake) lose(box string, reason types.TerminationReason) (int, error) {
	f.end(box, reason)
	return 137, nil
}

func lostDeps(st types.Store, lc types.LifecycleClient, log io.Writer) Deps {
	return Deps{
		Store: st, Lifecycle: lc, Live: &fanout.Live{}, ErrOut: log,
		NewRunID:       func() (string, error) { return "abc123", nil },
		CollectBackoff: time.Millisecond, InterruptGrace: 10 * time.Second,
	}
}

func runLost(t *testing.T, f *lostFake, opts Options) (*Result, error, string) {
	t.Helper()
	st := forkStore(t)
	var log bytes.Buffer
	opts.Command = []string{"work"}
	res, err := Run(context.Background(), lostDeps(st, f, &log), opts)
	if res == nil {
		t.Fatalf("no result: %v", err)
	}
	requireTornDown(t, f, st, res)
	if t.Failed() {
		t.Logf("log:\n%s", &log)
	}
	return res, err, log.String()
}

// requireTornDown checks that every sandbox that was created was paused or
// terminated, is in the result, and has a record only if it was paused.
func requireTornDown(t *testing.T, f *lostFake, st types.Store, res *Result) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	inResult := map[string]*Sandbox{}
	for _, s := range res.Sandboxes {
		inResult[s.Name] = s
	}
	for _, o := range f.opts {
		if err := types.ValidateBoxName(o.Name); err != nil {
			t.Error(err)
		}
		s := inResult[o.Name]
		if s == nil {
			t.Errorf("%s was created but is not in the result", o.Name)
			continue
		}
		if s.Created() && !slices.Contains(f.terminated, o.Name) && !slices.Contains(f.paused, o.Name) {
			t.Errorf("%s was left behind (%s)", o.Name, s.Status)
		}
	}
	boxes, err := st.ListBoxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range boxes {
		if !slices.Contains(f.paused, b.Name) {
			t.Errorf("record of %s left behind", b.Name)
		}
	}
	if res.Estimate.StillRunning != 0 {
		t.Errorf("%d sandboxes count as running", res.Estimate.StillRunning)
	}
}

func TestRunItemSurvivesPreemption(t *testing.T) {
	for name, kill := range map[string]func(f *lostFake, box string) (int, error){
		"killed": func(f *lostFake, box string) (int, error) { return f.lose(box, types.TerminationPreempted) },
		"connection lost": func(f *lostFake, box string) (int, error) {
			f.end(box, types.TerminationPreempted)
			return -1, errors.New("unavailable")
		},
		"platform error":     func(f *lostFake, box string) (int, error) { return f.lose(box, types.TerminationPlatformError) },
		"host out of memory": func(f *lostFake, box string) (int, error) { return f.lose(box, types.TerminationMemoryContention) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newLostFake()
			f.command = func(_ context.Context, box string, env map[string]string) (int, error) {
				time.Sleep(2 * time.Millisecond) // for the estimate
				if box == "run-abc123-0" && env["MODALBOX_ITEM"] == "b" {
					return kill(f, box)
				}
				return 0, nil
			}
			input := filepath.Join(t.TempDir(), "scene")
			if err := os.WriteFile(input, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			res, err, _ := runLost(t, f, Options{Count: 1, GPU: "L4", Items: []string{"a", "b", "c"}, Inputs: []string{input}, CollectDir: dir})
			if err != nil || !res.OK || len(res.Problems) != 0 {
				t.Fatalf("err = %v, problems = %v", err, res.Problems)
			}
			if got := f.created(); !slices.Equal(got, []string{"run-abc123-0", "run-abc123-0-r1"}) {
				t.Fatalf("created %v", got)
			}
			if f.uploads["run-abc123-0"] != 1 || f.uploads["run-abc123-0-r1"] != 1 {
				t.Errorf("uploads = %v, want the input in both", f.uploads)
			}
			if f.opts[0].AuthToken == f.opts[1].AuthToken || f.opts[1].SessionSecs != f.opts[0].SessionSecs || f.opts[1].GPU != "L4" || f.opts[1].Tags["modalbox_run"] != "abc123" {
				t.Errorf("replacement created with %+v", f.opts[1])
			}
			reason := string(f.ended["run-abc123-0"].Reason)
			b := res.Items[1]
			if b.Status != fanout.ItemDone || len(b.Attempts) != 2 || !b.Attempts[0].NotCounted || b.Attempts[0].TerminationReason != reason || b.Attempts[0].Error == "" || b.Attempts[1].Sandbox != "run-abc123-0-r1" {
				t.Errorf("item b = %+v", b)
			}
			lost, next := res.Sandboxes[0], res.Sandboxes[1]
			if lost.TerminationReason != reason || lost.ReplacedBy != next.Name || next.Replaces != lost.Name || lost.Status != fanout.StateRemoved || next.ItemsDone != 2 {
				t.Errorf("sandboxes = %+v, %+v", lost, next)
			}
			if lost.EstimatedUSD(time.Now()) <= 0 || res.Estimate.USD != lost.EstimatedUSD(time.Now())+next.EstimatedUSD(time.Now()) {
				t.Errorf("estimate %v leaves out a sandbox", res.Estimate.USD)
			}
			for i, from := range []string{"run-abc123-0", "run-abc123-0-r1", "run-abc123-0-r1"} {
				if data, err := os.ReadFile(filepath.Join(res.Items[i].Output, "from.txt")); err != nil || string(data) != from {
					t.Errorf("output of item %d is from %q (%v), want %s", i, data, err, from)
				}
			}
			js, err := json.Marshal(res)
			if err != nil || !strings.Contains(string(js), `"termination_reason":"`+reason+`","replaced_by":"run-abc123-0-r1"`) {
				t.Errorf("JSON = %s, %v", js, err)
			}
		})
	}
}

func TestRunCommandSurvivesPreemption(t *testing.T) {
	f := newLostFake()
	f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
		if box == "run-abc123-1" {
			return f.lose(box, types.TerminationPreempted)
		}
		return 0, nil
	}
	dir := t.TempDir()
	res, err, _ := runLost(t, f, Options{Count: 3, CollectDir: dir})
	if err != nil || !res.OK {
		t.Fatalf("err = %v", err)
	}
	var names []string
	for _, s := range res.Sandboxes {
		names = append(names, s.Name)
	}
	if !slices.Equal(names, []string{"run-abc123-0", "run-abc123-1", "run-abc123-1-r1", "run-abc123-2"}) || res.Count != 3 {
		t.Errorf("sandboxes = %v, count = %d", names, res.Count)
	}
	runs := 0
	for _, env := range f.envs {
		if env["MODALBOX_RUN_INDEX"] == "1" {
			runs++
		}
		if env["MODALBOX_RUN_COUNT"] != "3" {
			t.Errorf("count = %s", env["MODALBOX_RUN_COUNT"])
		}
	}
	if runs != 2 {
		t.Errorf("index 1 ran %d times, want again in the replacement", runs)
	}
	lost, next := res.Sandboxes[1], res.Sandboxes[2]
	if lost.CommandError != "preempted" || lost.TerminationReason != "preempted" || lost.Output != "" || lost.Unsaved != nil || next.Output == "" {
		t.Errorf("lost = %+v, replacement = %+v", lost, next)
	}
}

func TestRunPreemptedWhilePreparing(t *testing.T) {
	for _, items := range [][]string{nil, {"a", "b"}} {
		f := newLostFake()
		f.onExec = func(box, kind string) {
			if box == "run-abc123-0" && kind == "prepare" {
				f.end(box, types.TerminationPreempted)
			}
		}
		res, err, _ := runLost(t, f, Options{Count: 1, Items: items})
		if err != nil || res.Sandboxes[0].PrepareError != "preempted" || len(res.Sandboxes) != 2 {
			t.Errorf("items %v: err = %v, sandboxes = %+v", items, err, res.Sandboxes[0])
		}
	}
}

func TestRunStopsReplacingAtTheCap(t *testing.T) {
	for name, tc := range map[string]struct {
		items []string
		want  string
	}{
		"command": {nil, "run-abc123-0-r2: preempted"},
		"items":   {[]string{"a", "b"}, `item #0 "a": not run (no sandbox left to run it; the last one ended: preempted)`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLostFake()
			f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
				return f.lose(box, types.TerminationPreempted)
			}
			res, err, log := runLost(t, f, Options{Count: 1, Items: tc.items})
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "run-abc123-0: ") {
				t.Errorf("err = %v, want %q, and nothing about those that were replaced", err, tc.want)
			}
			if got := f.created(); len(got) != 1+MaxReplacementsPerSlot {
				t.Errorf("created %v", got)
			}
			if res.OK || !strings.Contains(log, "is not replaced again") {
				t.Errorf("OK = %v, log:\n%s", res.OK, log)
			}
		})
	}
}

func TestRunOutOfMemory(t *testing.T) {
	for _, reason := range []types.TerminationReason{types.TerminationMemoryLimit, types.TerminationMemoryThrashing} {
		f := newLostFake()
		f.command = func(_ context.Context, box string, env map[string]string) (int, error) {
			if env["MODALBOX_ITEM"] == "big" {
				return f.lose(box, reason)
			}
			return 0, nil
		}
		res, err, _ := runLost(t, f, Options{Count: 1, Items: []string{"big", "a", "b"}, Retries: 1})
		if err == nil || !strings.Contains(err.Error(), `item #0 "big": out of memory`) || !strings.Contains(err.Error(), "after 2 attempts") || len(res.Problems) != 1 {
			t.Errorf("%s: err = %v, want only the item reported", reason, err)
		}
		big := res.Items[0]
		if big.Status != fanout.ItemFailed || len(big.Attempts) != 2 || big.Attempts[0].NotCounted || big.Attempts[0].TerminationReason != string(reason) {
			t.Errorf("%s: item = %+v; every try must count", reason, big)
		}
		if res.Items[1].Status != fanout.ItemDone || res.Items[2].Status != fanout.ItemDone || len(res.Sandboxes) != 3 {
			t.Errorf("%s: the other items were not done: %+v, %+v", reason, res.Items[1], res.Items[2])
		}
	}

	// Running the same command again would only run out of memory again.
	f := newLostFake()
	f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
		return f.lose(box, types.TerminationMemoryLimit)
	}
	res, err, _ := runLost(t, f, Options{Count: 1})
	if err == nil || !strings.Contains(err.Error(), "run-abc123-0: out of memory") || len(res.Sandboxes) != 1 {
		t.Errorf("per sandbox: err = %v, %d sandboxes", err, len(res.Sandboxes))
	}
}

func TestRunLimitsAreNotBypassed(t *testing.T) {
	for reason, text := range map[types.TerminationReason]string{
		types.TerminationTimeout:        "max runtime exceeded",
		types.TerminationSpendLimit:     "spend limit reached",
		types.TerminationIdleTimeout:    "idle timeout",
		types.TerminationAppStopped:     "app stopped",
		types.TerminationUserTerminated: "terminated by user",
		types.TerminationUnknown:        "sandbox terminated for an unknown reason",
	} {
		for _, items := range [][]string{nil, {"a", "b"}} {
			f := newLostFake()
			f.command = func(_ context.Context, box string, _ map[string]string) (int, error) { return f.lose(box, reason) }
			res, err, _ := runLost(t, f, Options{Count: 1, Items: items})
			if got := f.created(); len(got) != 1 {
				t.Errorf("%s: created %v", reason, got)
			}
			if err == nil || !strings.Contains(err.Error(), "run-abc123-0: ") || !strings.Contains(err.Error(), text) || res.Sandboxes[0].TerminationReason != string(reason) {
				t.Errorf("%s, items %v: err = %v", reason, items, err)
			}
			if items != nil && (res.Items[0].Status != fanout.ItemFailed || res.Items[0].Attempts[0].Error != text || res.Items[1].Status != fanout.ItemNotRun) {
				t.Errorf("%s: items = %+v, %+v", reason, res.Items[0], res.Items[1])
			}
		}
	}
}

// Without a reason, a sandbox that cannot run anything is given up as before, and
// one that can is not.
func TestRunWithoutTerminationReason(t *testing.T) {
	for name, setup := range map[string]func(f *lostFake) types.LifecycleClient{
		"persistent":   func(f *lostFake) types.LifecycleClient { f.persistent = true; return f },
		"no inspector": func(f *lostFake) types.LifecycleClient { return struct{ types.LifecycleClient }{f} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newLostFake()
			var probes int
			f.onExec = func(_, kind string) {
				if kind == "probe" {
					probes++
				}
			}
			f.command = func(_ context.Context, box string, env map[string]string) (int, error) {
				switch env["MODALBOX_ITEM"] {
				case "own-fault":
					return -1, errors.New("stream reset")
				case "lost":
					f.end(box, types.TerminationPreempted)
					return -1, errors.New("stream reset")
				}
				return 0, nil
			}
			st := forkStore(t)
			res, err := Run(context.Background(), lostDeps(st, setup(f), io.Discard), Options{Count: 1, Items: []string{"own-fault", "a", "lost", "b"}, Command: []string{"work"}})
			requireTornDown(t, f, st, res)
			if err == nil || !strings.Contains(err.Error(), "run-abc123-0: stopped taking items") {
				t.Errorf("err = %v", err)
			}
			var got []string
			for _, it := range res.Items {
				got = append(got, it.Status)
			}
			if !slices.Equal(got, []string{"failed", "done", "failed", "not run"}) || len(res.Sandboxes) != 1 || probes != 2 {
				t.Errorf("items = %v, %d sandboxes, %d probes", got, len(res.Sandboxes), probes)
			}
			if r := res.Sandboxes[0].TerminationReason; r != "" {
				t.Errorf("reason = %q", r)
			}
		})
	}
}

func TestRunInterruptedWhileReplacing(t *testing.T) {
	for _, items := range [][]string{nil, {"a", "b"}} {
		f := newLostFake()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
			return f.lose(box, types.TerminationPreempted)
		}
		f.onCreate = func(createCtx context.Context, name string) error {
			if strings.HasSuffix(name, "-r1") {
				cancel() // Modal goes on creating the sandbox
				time.Sleep(20 * time.Millisecond)
				return createCtx.Err()
			}
			return nil
		}
		st := forkStore(t)
		res, err := Run(ctx, lostDeps(st, f, io.Discard), Options{Count: 1, Items: items, Command: []string{"work"}})
		requireTornDown(t, f, st, res)
		if err == nil || !res.Interrupted || !slices.Equal(f.terminated, []string{"run-abc123-0", "run-abc123-0-r1"}) || len(f.envs) != 1 {
			t.Errorf("err = %v, terminated = %v, %d commands", err, f.terminated, len(f.envs))
		}
	}
}

func TestRunReplacementCannotBeCreated(t *testing.T) {
	f := newLostFake()
	f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
		return f.lose(box, types.TerminationPreempted)
	}
	f.onCreate = func(_ context.Context, name string) error {
		if strings.HasSuffix(name, "-r1") {
			return types.LeftRunningError("sb-x", errors.New("modal is down"))
		}
		return nil
	}
	res, err, log := runLost(t, f, Options{Count: 1})
	if err == nil || !strings.Contains(err.Error(), "run-abc123-0-r1: create failed") || len(res.Sandboxes) != 2 || !res.Sandboxes[1].LeftRunning {
		t.Errorf("err = %v, sandboxes = %d", err, len(res.Sandboxes))
	}
	if strings.Count(log, "sandbox sb-x has no local record") < 2 { // as it happens and at the end
		t.Errorf("the sandbox that may be left is not reported:\n%s", log)
	}
}

// The SDK can wait for ever for a command whose host is gone.
func TestRunNoticesLostSandboxWhoseCommandNeverReturns(t *testing.T) {
	for _, items := range [][]string{nil, {"a", "b"}} {
		f := newLostFake()
		f.command = func(ctx context.Context, box string, _ map[string]string) (int, error) {
			if box != "run-abc123-0" {
				return 0, nil
			}
			f.end(box, types.TerminationPreempted)
			<-ctx.Done()
			return -1, ctx.Err()
		}
		st := forkStore(t)
		deps := lostDeps(st, f, io.Discard)
		deps.WatchInterval = 5 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, err := Run(ctx, deps, Options{Count: 1, Items: items, Command: []string{"work"}})
		requireTornDown(t, f, st, res)
		if err != nil || len(res.Sandboxes) != 2 || res.Sandboxes[0].TerminationReason != "preempted" {
			t.Errorf("items %v: err = %v", items, err)
		}
	}
}

// A command that has finished is not run again. Its output may be on the disk
// that Modal saves when the sandbox ends.
func TestRunPreemptedBeforeOutputIsCopied(t *testing.T) {
	for name, tc := range map[string]struct {
		items      []string
		noSnapshot bool
		want       string
	}{
		"command":              {nil, false, "exists only in this sandbox"},
		"command, no snapshot": {nil, true, "is lost, because the sandbox ended before it was copied"},
		"items":                {[]string{"a", "b"}, false, "the output of item #0 was not copied"},
		"items, no snapshot":   {[]string{"a", "b"}, true, "the output of item #0 is lost"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLostFake()
			f.noSnapshot = tc.noSnapshot
			f.onExec = func(box, kind string) {
				if box == "run-abc123-0" && kind == "collect" {
					f.end(box, types.TerminationPreempted)
				}
			}
			res, err, _ := runLost(t, f, Options{Count: 1, Items: tc.items, CollectDir: t.TempDir()})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			s := res.Sandboxes[0]
			if s.TerminationReason != "preempted" || (s.Status == fanout.StatePaused) == tc.noSnapshot {
				t.Errorf("sandbox: %s, %q", s.Status, s.TerminationReason)
			}
			if tc.items == nil {
				if len(res.Sandboxes) != 1 || *s.ExitCode != 0 {
					t.Errorf("%d sandboxes; a finished command must not run again", len(res.Sandboxes))
				}
			} else if res.Items[1].Status != fanout.ItemDone || res.Items[1].LastAttempt().Sandbox != "run-abc123-0-r1" || len(res.Items[0].Attempts) != 1 {
				t.Errorf("items = %+v, %+v", res.Items[0], res.Items[1])
			}
		})
	}
}

// What a command had written when it hit a limit may be on the saved disk too.
func TestRunKeepsPartialOutputAtMaxRuntime(t *testing.T) {
	f := newLostFake()
	f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
		return f.lose(box, types.TerminationTimeout)
	}
	res, err, _ := runLost(t, f, Options{Count: 1, CollectDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "run-abc123-0: max runtime exceeded") || res.Sandboxes[0].Status != fanout.StatePaused || res.Sandboxes[0].Unsaved == nil {
		t.Errorf("err = %v, status = %s", err, res.Sandboxes[0].Status)
	}
}

// A sandbox that has ended cannot be kept running.
func TestRunAfterKeepOfLostSandbox(t *testing.T) {
	for _, noSnapshot := range []bool{false, true} {
		f := newLostFake()
		f.noSnapshot = noSnapshot
		f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
			return f.lose(box, types.TerminationTimeout)
		}
		res, _, log := runLost(t, f, Options{Count: 1, After: fanout.AfterKeep})
		want := fanout.StatePaused
		if noSnapshot {
			want = fanout.StateRemoved
		}
		if s := res.Sandboxes[0]; s.Status != want || s.AfterError != "" || strings.Contains(log, "may still be running") {
			t.Errorf("status = %s (%s), want %s; log:\n%s", s.Status, s.AfterError, want, log)
		}
	}
}

func TestReplacementNames(t *testing.T) {
	f := newLostFake()
	f.command = func(_ context.Context, box string, _ map[string]string) (int, error) {
		if !strings.HasSuffix(box, "-r2") {
			return f.lose(box, types.TerminationPreempted)
		}
		return 0, nil
	}
	base := strings.Repeat("a", 47) + "-" + strings.Repeat("b", 6) // the longest that fits
	res, err, _ := runLost(t, f, Options{Count: 1, BaseName: base})
	if err != nil || len(res.Sandboxes[0].Name) != 63 || res.Sandboxes[2].Name != base[:51]+"-abc123-0-r2" {
		t.Errorf("err = %v, names = %v", err, f.created())
	}
	if got := replacementName(strings.Repeat("a", 50)+"-bcd", "abc123", 0, 1); got != strings.Repeat("a", 50)+"-abc123-0-r1" {
		t.Errorf("name = %q", got)
	}
}
