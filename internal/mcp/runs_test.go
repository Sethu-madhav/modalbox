package mcp

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const testWait = 10 * time.Second

// runHarness is a server whose runs use fakes. The user's command prints
// "hello" and then blocks until release is closed or its context ends.
type runHarness struct {
	st      *memStore
	lc      *mockLifecycle
	srv     *Server
	dir     string // the allowed directory
	started chan string
	release chan struct{}
	// ignoreCancel makes commands go on after their context is cancelled.
	ignoreCancel bool
}

func exitPipes(stdout string, wait func(context.Context) (int, error)) *types.ExecPipes {
	return &types.ExecPipes{Stdin: nopWriteCloser{}, Stdout: io.NopCloser(strings.NewReader(stdout)), Stderr: io.NopCloser(strings.NewReader("")), WaitContextFunc: wait}
}

func newRunHarness(t *testing.T) *runHarness {
	t.Helper()
	t.Setenv("MODALBOX_DIR", t.TempDir())
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &runHarness{st: newMemStore(), lc: &mockLifecycle{}, dir: dir, started: make(chan string, 64), release: make(chan struct{})}
	ok := func(context.Context) (int, error) { return 0, nil }
	h.lc.execStreamF = func(_ context.Context, box *types.Box, cmd []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
		joined := strings.Join(cmd, " ")
		switch {
		case strings.Contains(joined, "modalbox-run-collect"):
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			_ = tw.WriteHeader(&tar.Header{Name: "./out.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
			_, _ = tw.Write([]byte("ok"))
			_ = tw.Close()
			return exitPipes(buf.String(), ok), nil
		case !strings.Contains(joined, "user-command"):
			return exitPipes("", ok), nil
		}
		h.started <- box.Name
		return exitPipes("hello from "+box.Name+"\n", func(ctx context.Context) (int, error) {
			done := ctx.Done()
			if h.ignoreCancel {
				done = nil
			}
			select {
			case <-h.release:
				return 0, nil
			case <-done:
				return -1, ctx.Err()
			}
		}), nil
	}
	h.srv = NewServerWithOptions(h.st, h.lc, nil,
		WithPublicKeyProvider(func(*types.Config) (string, error) { return "ssh-ed25519 AAAA test", nil }),
		WithRuns(RunsConfig{
			Deps:        batch.Deps{Store: h.st, Lifecycle: h.lc, BaseOpts: types.CreateOpts{AppName: "modalbox"}, Workspace: "ak-test/main", InterruptGrace: 2 * time.Second, CollectBackoff: time.Millisecond},
			AllowedDirs: []string{dir},
		}))
	t.Cleanup(h.srv.StopRuns)
	return h
}

// call runs a tool and decodes its JSON answer.
func (h *runHarness) call(t *testing.T, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res := h.srv.callTool(context.Background(), name, raw)
	text := res.Content[0].Text
	if res.IsError {
		return nil, text
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s returned %q: %v", name, text, err)
	}
	return out, ""
}

func (h *runHarness) mustCall(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	out, errText := h.call(t, name, args)
	if errText != "" {
		t.Fatalf("%s(%v): %s", name, args, errText)
	}
	return out
}

func (h *runHarness) start(t *testing.T, args map[string]any) string {
	t.Helper()
	if args["command"] == nil {
		args["command"] = []string{"user-command"}
	}
	id, _ := h.mustCall(t, toolNameRun, args)["run_id"].(string)
	if id == "" {
		t.Fatal("no run_id")
	}
	return id
}

func (h *runHarness) waitStarted(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-h.started:
		case <-time.After(testWait):
			t.Fatal("command did not start")
		}
	}
}

func (h *runHarness) waitDone(t *testing.T, id string) map[string]any {
	t.Helper()
	r, err := h.srv.runs.get(id)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.done:
	case <-time.After(testWait):
		t.Fatalf("run %s did not finish", id)
	}
	return h.mustCall(t, toolNameRunStatus, map[string]any{"run_id": id})
}

func (h *runHarness) created() int {
	h.lc.mu.Lock()
	defer h.lc.mu.Unlock()
	return len(h.lc.createdOpts)
}

// requireNoneLeft checks that every created sandbox was terminated and
// nothing is left in local state.
func (h *runHarness) requireNoneLeft(t *testing.T) {
	t.Helper()
	h.lc.mu.Lock()
	gone := map[string]bool{}
	for _, b := range h.lc.terminated {
		gone[b.Name] = true
	}
	created := append([]types.CreateOpts(nil), h.lc.createdOpts...)
	h.lc.mu.Unlock()
	if len(created) == 0 {
		t.Fatal("no sandbox was created; the test proves nothing")
	}
	for _, o := range created {
		if !gone[o.Name] {
			t.Errorf("sandbox %s was not terminated", o.Name)
		}
	}
	if boxes, _ := h.st.ListBoxes(context.Background()); len(boxes) != 0 {
		t.Errorf("%d boxes left in local state", len(boxes))
	}
}

func TestRunStartFollowFinish(t *testing.T) {
	h := newRunHarness(t)
	collect := filepath.Join(h.dir, "out")
	id := h.start(t, map[string]any{"items": []string{"a.png", "b.png", "c.png"}, "count": 2, "gpu": "L4,A100", "collect_dir": collect, "tags": map[string]string{"job": "x"}, "max_runtime_secs": 600})
	h.waitStarted(t, 2)

	st := h.mustCall(t, toolNameRunStatus, map[string]any{"run_id": id})
	if st["state"] != runRunning || len(st["sandboxes"].([]any)) != 2 {
		t.Fatalf("status while running = %v", st)
	}
	if up := st["cost_estimate"].(map[string]any)["upper_bound"]; up != true {
		t.Errorf("cost of a GPU list not marked as an upper bound: %v", st["cost_estimate"])
	}
	list := h.mustCall(t, toolNameRunStatus, nil)
	if runs := list["runs"].([]any); len(runs) != 1 || runs[0].(map[string]any)["run_id"] != id {
		t.Errorf("list = %v", list)
	}

	close(h.release)
	st = h.waitDone(t, id)
	if st["state"] != runSucceeded {
		t.Fatalf("final status = %v", st)
	}
	items := st["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("items = %v", items)
	}
	for _, it := range items {
		m := it.(map[string]any)
		out, _ := m["output"].(string)
		if m["status"] != "done" || m["exit_code"] != 0.0 || filepath.Dir(out) != filepath.Join(collect, id) {
			t.Errorf("item = %v", m)
		}
		if data, err := os.ReadFile(filepath.Join(out, "out.txt")); err != nil || string(data) != "ok" {
			t.Errorf("collected file: %q, %v", data, err)
		}
	}
	if st["billed_cost_command"] != "modalbox cost --filter modalbox_run="+id || st["collect_dir"] != filepath.Join(collect, id) {
		t.Errorf("billed = %v, collect_dir = %v", st["billed_cost_command"], st["collect_dir"])
	}
	if !strings.Contains(st["output"].(string), "hello from run-"+id) {
		t.Errorf("output = %v", st["output"])
	}
	h.requireNoneLeft(t)
	h.lc.mu.Lock()
	defer h.lc.mu.Unlock()
	o := h.lc.createdOpts[0]
	if o.Tags["job"] != "x" || o.Tags["modalbox_run"] != id || o.GPU != "L4,A100" || o.SessionSecs != 600 || o.SSHPubKey == "" {
		t.Errorf("create options = %+v", o)
	}
}

func TestRunCancel(t *testing.T) {
	h := newRunHarness(t)
	id := h.start(t, map[string]any{"count": 2})
	h.waitStarted(t, 2)
	if got := h.mustCall(t, toolNameRunCancel, map[string]any{"run_id": id}); got["state"] != runStopping {
		t.Errorf("cancel = %v", got)
	}
	if st := h.waitDone(t, id); st["state"] != runCancelled {
		t.Errorf("state = %v", st["state"])
	}
	h.requireNoneLeft(t)
	if _, errText := h.call(t, toolNameRunCancel, map[string]any{"run_id": "nope"}); !strings.Contains(errText, "no run") {
		t.Errorf("cancel of an unknown run: %q", errText)
	}
}

// An unremovable sandbox must be named in the result.
func TestRunReportsSandboxThatCouldNotBeRemoved(t *testing.T) {
	h := newRunHarness(t)
	h.lc.terminateF = func(context.Context, *types.Box) error { return fmt.Errorf("modal is down") }
	close(h.release)
	id := h.start(t, map[string]any{})
	st := h.waitDone(t, id)
	left, _ := st["may_still_be_billed"].([]any)
	if st["state"] != runFailed || len(left) != 1 || left[0] != "run-"+id+"-0" {
		t.Errorf("status = %v", st)
	}
}

// Runs have no --after option: sandboxes are always removed, except one that has
// the only copy of its output.
func TestRunPausesSandboxWhoseOutputCouldNotBeCopied(t *testing.T) {
	h := newRunHarness(t)
	inner := h.lc.execStreamF
	h.lc.execStreamF = func(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
		if strings.Contains(strings.Join(cmd, " "), "modalbox-run-collect") {
			return exitPipes("", func(context.Context) (int, error) { return 0, nil }), nil // cut off
		}
		return inner(ctx, box, cmd, opts)
	}
	close(h.release)
	id := h.start(t, map[string]any{"collect_dir": filepath.Join(h.dir, "out")})
	st := h.waitDone(t, id)
	name := "run-" + id + "-0"
	if st["state"] != runFailed || st["may_still_be_billed"] != nil {
		t.Errorf("status = %v", st)
	}
	sb := st["sandboxes"].([]any)[0].(map[string]any)
	unsaved, _ := sb["unsaved_output"].(map[string]any)
	if sb["status"] != fanout.StatePaused || unsaved["path"] != "/home/dev/outputs" || !strings.Contains(fmt.Sprint(unsaved["copy_command"]), "modalbox ssh "+name) {
		t.Errorf("sandbox = %v", sb)
	}
	if !strings.Contains(fmt.Sprint(st["problems"]), "exists only in this sandbox") {
		t.Errorf("problems = %v", st["problems"])
	}
	h.srv.StopRuns()
	if box, err := h.st.GetBox(context.Background(), name); err != nil || box.Status != types.StatusPaused {
		t.Errorf("box = %+v, %v; a stopping server must leave it alone", box, err)
	}
	h.lc.mu.Lock()
	defer h.lc.mu.Unlock()
	if len(h.lc.terminated) != 0 {
		t.Errorf("terminated = %v", h.lc.terminated)
	}
}

// hangingCollect makes copying the output of the first sandbox hang until its
// context ends, and other commands wait for release.
func (h *runHarness) hangingCollect() (collecting chan struct{}) {
	collecting = make(chan struct{})
	inner := h.lc.execStreamF
	h.lc.execStreamF = func(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
		joined := strings.Join(cmd, " ")
		if strings.HasSuffix(box.Name, "-0") {
			switch {
			case strings.Contains(joined, "modalbox-run-collect"):
				return exitPipes("", func(ctx context.Context) (int, error) {
					close(collecting)
					<-ctx.Done()
					return -1, ctx.Err()
				}), nil
			case strings.Contains(joined, "user-command"):
				h.started <- box.Name
				return exitPipes("", func(context.Context) (int, error) { return 0, nil }), nil
			}
		}
		return inner(ctx, box, cmd, opts)
	}
	return collecting
}

// Cancelling, a client that disconnects and a stopping server all keep finished
// output that is not copied, and remove everything else.
func TestStoppedRunKeepsFinishedOutput(t *testing.T) {
	for name, stop := range map[string]func(t *testing.T, h *runHarness, id string){
		"cancel": func(t *testing.T, h *runHarness, id string) {
			h.mustCall(t, toolNameRunCancel, map[string]any{"run_id": id})
		},
		"server stop": func(_ *testing.T, h *runHarness, _ string) { h.srv.StopRuns() },
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunHarness(t)
			collecting := h.hangingCollect()
			var log bytes.Buffer
			h.srv.runs.cfg.Log = &log
			id := h.start(t, map[string]any{"count": 2, "collect_dir": filepath.Join(h.dir, "out")})
			h.waitStarted(t, 2)
			<-collecting
			stop(t, h, id)
			st := h.waitDone(t, id)
			if st["state"] != runCancelled || st["may_still_be_billed"] != nil || !strings.Contains(fmt.Sprint(st["problems"]), "exists only in this sandbox") {
				t.Errorf("status = %v", st)
			}
			kept, gone := st["sandboxes"].([]any)[0].(map[string]any), st["sandboxes"].([]any)[1].(map[string]any)
			if kept["status"] != fanout.StatePaused || kept["unsaved_output"] == nil || gone["status"] != fanout.StateRemoved || gone["unsaved_output"] != nil {
				t.Errorf("sandboxes = %v, %v", kept, gone)
			}
			if name == "server stop" {
				for _, want := range []string{"is being paused. If this server is killed first", "is paused ($0/hr) and has the only copy", "modalbox ssh run-" + id + "-0 tar"} {
					if !strings.Contains(log.String(), want) {
						t.Errorf("log lacks %q:\n%s", want, log.String())
					}
				}
			}
			h.lc.mu.Lock()
			defer h.lc.mu.Unlock()
			if len(h.lc.terminated) != 1 || h.lc.terminated[0].Name != "run-"+id+"-1" {
				t.Errorf("terminated = %v", h.lc.terminated)
			}
		})
	}
}

// The pause and the whole run can be done before the stopping server gets to
// write its log.
func TestStoppingServerLogsAPauseThatIsAlreadyDone(t *testing.T) {
	h := newRunHarness(t)
	collecting := h.hangingCollect()
	var log bytes.Buffer
	h.srv.runs.cfg.Log = &log
	id := h.start(t, map[string]any{"count": 2, "collect_dir": filepath.Join(h.dir, "out")})
	h.waitStarted(t, 2)
	<-collecting
	r, err := h.srv.runs.get(id)
	if err != nil {
		t.Fatal(err)
	}
	cancel := r.cancel
	r.cancel = func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(testWait):
			t.Error("the run did not finish")
		}
	}
	h.srv.StopRuns()
	name := "run-" + id + "-0"
	pausing := strings.Index(log.String(), name+" has the only copy of finished output and is being paused. If this server is killed first")
	paused := strings.Index(log.String(), name+" is paused ($0/hr) and has the only copy")
	if pausing < 0 || paused < pausing || strings.Count(log.String(), "is being paused") != 1 {
		t.Errorf("log:\n%s", log.String())
	}
}

// Only what a stop has to do with is logged as being paused.
func TestKeptSinceLeavesOutEarlierPauses(t *testing.T) {
	deps := batch.Deps{
		Lifecycle: &mockLifecycle{},
		Pause:     func(_ context.Context, b *types.Box) (*types.Box, error) { return b, nil },
	}
	boxes := trackBoxes(&deps)
	pause := func(name string) {
		t.Helper()
		box := &types.Box{Name: name}
		boxes.add(box)
		boxes.live.Creating(name)
		boxes.live.Hold(name, fanout.NewUnsaved(name, "/out"))
		if _, err := deps.Pause(context.Background(), box); err != nil {
			t.Fatal(err)
		}
		boxes.live.Ended(name)
	}
	pause("before")
	time.Sleep(20 * time.Millisecond) // the clock of Windows is coarse
	start := time.Now()
	pause("after")
	if kept := boxes.keptSince(start); len(kept) != 1 || kept[0].box.Name != "after" || kept[0].unsaved == nil {
		t.Errorf("kept = %+v", kept)
	}
}

// The usual time limit for stopping is not enough for saving a disk.
func TestStoppingServerWaitsLongerForAPause(t *testing.T) {
	for _, tc := range []struct {
		keepWait time.Duration
		want     string
	}{
		{testWait, "is paused ($0/hr)"},
		{50 * time.Millisecond, "-0 is still running and billed, and has the only copy"},
	} {
		h := newRunHarness(t)
		collecting := h.hangingCollect()
		var log bytes.Buffer
		h.srv.runs.cfg.Log, h.srv.runs.stopWait, h.srv.runs.keepWait = &log, 50*time.Millisecond, tc.keepWait
		proceed := make(chan struct{})
		h.srv.runs.cfg.Deps.Pause = func(_ context.Context, b *types.Box) (*types.Box, error) {
			<-proceed
			return b, nil
		}
		h.start(t, map[string]any{"collect_dir": filepath.Join(h.dir, "out")})
		<-collecting
		if tc.keepWait == testWait {
			time.AfterFunc(300*time.Millisecond, func() { close(proceed) })
		}
		h.srv.StopRuns()
		if !strings.Contains(log.String(), tc.want) || strings.Contains(log.String(), "gave up") != (tc.keepWait != testWait) || strings.Contains(log.String(), "remove each with") {
			t.Errorf("log:\n%s", log.String())
		}
		if tc.keepWait != testWait {
			close(proceed)
			h.srv.runs.wg.Wait()
		}
	}
}

// A stopping server removes sandboxes at once, but not one with the only copy.
func TestBoxTrackerLeavesPausedSandboxAlone(t *testing.T) {
	removed := 0
	deps := batch.Deps{
		Lifecycle: &mockLifecycle{},
		Remove:    func(context.Context, *types.Box, io.Writer) error { removed++; return nil },
		Pause:     func(_ context.Context, b *types.Box) (*types.Box, error) { return b, nil },
	}
	boxes := trackBoxes(&deps)
	kept, gone := &types.Box{Name: "kept"}, &types.Box{Name: "gone"}
	boxes.add(kept)
	boxes.add(gone)
	ctx := context.Background()
	if _, err := deps.Pause(ctx, kept); err != nil {
		t.Fatal(err)
	}
	if left := boxes.running(); len(left) != 1 || left[0] != "gone" {
		t.Errorf("running = %v", left)
	}
	if err := deps.Remove(ctx, kept, io.Discard); err == nil || removed != 0 {
		t.Errorf("removed %d, %v; the paused sandbox must stay, and must not be reported as removed", removed, err)
	}
	if err := deps.Remove(ctx, gone, io.Discard); err != nil || removed != 1 {
		t.Errorf("removed %d, %v", removed, err)
	}
	if _, err := deps.Pause(ctx, gone); err == nil {
		t.Error("pausing a removed sandbox must fail, or its output would be reported as kept")
	}
}

type stdioClient struct {
	in    *io.PipeWriter
	out   *bufio.Reader
	raw   io.ReadCloser
	ended chan error
	stop  context.CancelFunc
}

// A sandbox that is to be paused because it has the only copy of an output is
// never removed, also if the pause fails while a removal waits for it.
func TestBoxTrackerNeverRemovesTheOnlyCopy(t *testing.T) {
	var removed atomic.Int32
	pausing, fail := make(chan struct{}), make(chan struct{})
	deps := batch.Deps{
		Lifecycle: &mockLifecycle{},
		Remove:    func(context.Context, *types.Box, io.Writer) error { removed.Add(1); return nil },
		Pause: func(context.Context, *types.Box) (*types.Box, error) {
			close(pausing)
			<-fail
			return nil, errors.New("snapshot failed")
		},
	}
	boxes := trackBoxes(&deps)
	box := &types.Box{Name: "kept"}
	boxes.add(box)
	ctx := context.Background()
	paused, done := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := deps.Pause(ctx, box)
		paused <- err
	}()
	<-pausing
	go func() { done <- deps.Remove(ctx, box, io.Discard) }()
	time.Sleep(50 * time.Millisecond) // the removal waits for the pause
	close(fail)
	if err := <-paused; err == nil {
		t.Error("the failed pause was reported as done")
	}
	if err := <-done; err == nil || removed.Load() != 0 {
		t.Errorf("removed %d, %v; want an error and no removal", removed.Load(), err)
	}
	var wg sync.WaitGroup
	boxes.removeAll(&wg)
	wg.Wait()
	if removed.Load() != 0 || strings.Join(boxes.running(), ",") != "kept" {
		t.Errorf("removed %d, running = %v", removed.Load(), boxes.running())
	}
}

// A removal can end the sandbox and still fail, for example at the local
// record. Its output must then not be reported as being in the sandbox.
func TestBoxTrackerKnowsTerminatedSandbox(t *testing.T) {
	for name, terminate := range map[string]error{"terminated": nil, "was gone": types.ErrSandboxStopped} {
		t.Run(name, func(t *testing.T) {
			deps := batch.Deps{
				Lifecycle: &mockLifecycle{terminateF: func(context.Context, *types.Box) error { return terminate }},
				Pause: func(context.Context, *types.Box) (*types.Box, error) {
					return nil, errors.New("no such sandbox")
				},
			}
			deps.Remove = func(ctx context.Context, b *types.Box, _ io.Writer) error {
				_ = deps.Lifecycle.Terminate(ctx, b)
				return errors.New("local record is locked")
			}
			boxes := trackBoxes(&deps)
			box := &types.Box{Name: "gone"}
			boxes.add(box)
			if err := deps.Remove(context.Background(), box, io.Discard); err == nil {
				t.Fatal("the failed removal was reported as done")
			}
			if _, err := deps.Pause(context.Background(), box); !errors.Is(err, fanout.ErrAlreadyRemoved) {
				t.Errorf("pause = %v, want ErrAlreadyRemoved", err)
			}
		})
	}
}

// The pause of one sandbox fails while another still works; then the server stops.
func TestStoppingServerKeepsSandboxWhosePauseFailed(t *testing.T) {
	h := newRunHarness(t)
	inner := h.lc.execStreamF
	h.lc.execStreamF = func(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
		joined := strings.Join(cmd, " ")
		if strings.HasSuffix(box.Name, "-0") && (strings.Contains(joined, "modalbox-run-collect") || strings.Contains(joined, "user-command")) {
			return exitPipes("", func(context.Context) (int, error) { return 0, nil }), nil // the copy is cut off
		}
		return inner(ctx, box, cmd, opts)
	}
	h.srv.runs.cfg.Deps.Pause = func(context.Context, *types.Box) (*types.Box, error) {
		return nil, errors.New("snapshot failed")
	}
	var log bytes.Buffer
	h.srv.runs.cfg.Log = &log
	id := h.start(t, map[string]any{"count": 2, "collect_dir": filepath.Join(h.dir, "out")})
	h.waitStarted(t, 1)
	name := "run-" + id + "-0"
	deadline := time.Now().Add(testWait)
	for out := ""; !strings.Contains(out, "pause failed"); time.Sleep(5 * time.Millisecond) {
		out, _ = h.mustCall(t, toolNameRunStatus, map[string]any{"run_id": id})["output"].(string)
		if time.Now().After(deadline) {
			t.Fatalf("the pause did not fail:\n%s", out)
		}
	}
	h.srv.StopRuns()

	h.lc.mu.Lock()
	for _, b := range h.lc.terminated {
		if b.Name == name {
			t.Error("the sandbox with the only copy was removed")
		}
	}
	h.lc.mu.Unlock()
	st := h.waitDone(t, id)
	kept := st["sandboxes"].([]any)[0].(map[string]any)
	if kept["status"] != fanout.StatePauseFailed || kept["unsaved_output"] == nil || fmt.Sprint(st["may_still_be_billed"]) != "["+name+"]" {
		t.Errorf("status = %v", st)
	}
	for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
		if !strings.Contains(line, name+" is still running and billed") || !strings.Contains(line, "modalbox ssh "+name+" tar") || !strings.Contains(line, "modalbox pause "+name) {
			t.Errorf("log line = %s", line)
		}
	}
	if n := strings.Count(log.String(), "\n"); n != 2 {
		t.Errorf("want one line when stopping and one at the end:\n%s", log.String())
	}
}

func (h *runHarness) serve(t *testing.T) *stdioClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	c := &stdioClient{in: inW, out: bufio.NewReader(outR), raw: outR, ended: make(chan error, 1), stop: cancel}
	go func() {
		err := h.srv.ServeStdio(ctx, inR, outW)
		_ = outW.Close() // a test that expects another answer fails at once
		c.ended <- err
	}()
	t.Cleanup(func() { cancel(); _ = inW.Close(); _ = outR.Close() })
	return c
}

func (c *stdioClient) send(t *testing.T, id int, tool string, args map[string]any) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
}

// receive reads one response, which must be one whole JSON-RPC line.
func (c *stdioClient) receive(t *testing.T) (id int, text string) {
	t.Helper()
	line, err := c.out.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var resp struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      int            `json:"id"`
		Result  toolCallResult `json:"result"`
	}
	if err := json.Unmarshal(line, &resp); err != nil || resp.JSONRPC != "2.0" || len(resp.Result.Content) != 1 {
		t.Fatalf("not a tool response: %q (%v)", line, err)
	}
	return resp.ID, resp.Result.Content[0].Text
}

func (c *stdioClient) requireEnd(t *testing.T) error {
	t.Helper()
	select {
	case err := <-c.ended:
		return err
	case <-time.After(testWait):
		t.Fatal("ServeStdio did not return")
		return nil
	}
}

func TestServeStdioStopsRuns(t *testing.T) {
	for name, end := range map[string]func(*stdioClient){
		"client disconnects": func(c *stdioClient) { _ = c.in.Close() },
		// As after SIGTERM: stdin stays open and blocked.
		"server is told to stop": func(c *stdioClient) { c.stop() },
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunHarness(t)
			c := h.serve(t)
			c.send(t, 1, toolNameRun, map[string]any{"command": []string{"user-command"}, "count": 3})
			c.receive(t)
			h.waitStarted(t, 3)
			end(c)
			_ = c.requireEnd(t)
			h.requireNoneLeft(t)
			if _, errText := h.call(t, toolNameRun, map[string]any{"command": []string{"user-command"}}); !strings.Contains(errText, "stopping") {
				t.Errorf("a stopped server accepted a run: %q", errText)
			}
		})
	}
}

// A write error, as when the client has crashed, ends the server and its runs.
func TestServeStdioStopsRunsWhenResponsesCannotBeWritten(t *testing.T) {
	h := newRunHarness(t)
	c := h.serve(t)
	c.send(t, 1, toolNameRun, map[string]any{"command": []string{"user-command"}})
	c.receive(t)
	h.waitStarted(t, 1)
	_ = c.raw.Close()
	c.send(t, 2, toolNameRunStatus, nil)
	if err := c.requireEnd(t); err == nil {
		t.Error("no error for a failed write")
	}
	h.requireNoneLeft(t)
}

// The sandboxes must go at once, not after the commands have reacted to being
// interrupted: a client may kill the server seconds after disconnecting.
func TestStopRemovesSandboxesBeforeCommandsReact(t *testing.T) {
	h := newRunHarness(t)
	h.ignoreCancel = true
	h.start(t, map[string]any{"count": 2})
	h.waitStarted(t, 2)
	h.srv.runs.beginStop()
	deadline := time.Now().Add(testWait)
	for {
		h.lc.mu.Lock()
		n := h.lc.terminateCalls
		h.lc.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of 2 sandboxes terminated while the commands hang", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(h.release)
	h.srv.StopRuns()
	h.requireNoneLeft(t)
	h.lc.mu.Lock()
	defer h.lc.mu.Unlock()
	if h.lc.terminateCalls != 2 {
		t.Errorf("terminate called %d times for 2 sandboxes", h.lc.terminateCalls)
	}
}

// slowCreate delays creates until told, ignoring the state of the run.
type slowCreate struct {
	*mockLifecycle
	entered, proceed chan struct{}
}

func (s *slowCreate) Create(ctx context.Context, opts types.CreateOpts) (*types.Box, error) {
	s.entered <- struct{}{}
	<-s.proceed
	return s.mockLifecycle.Create(ctx, opts)
}

func TestStopWaitsForCreateInFlight(t *testing.T) {
	h := newRunHarness(t)
	slow := &slowCreate{mockLifecycle: h.lc, entered: make(chan struct{}, 1), proceed: make(chan struct{})}
	h.srv.runs.cfg.Deps.Lifecycle = slow
	h.start(t, map[string]any{})
	<-slow.entered
	h.srv.runs.beginStop()
	close(slow.proceed)
	h.srv.StopRuns()
	h.requireNoneLeft(t)
}

func TestStopRunsIsBounded(t *testing.T) {
	h := newRunHarness(t)
	h.ignoreCancel = true
	h.lc.terminateF = func(context.Context, *types.Box) error { return fmt.Errorf("modal is down") }
	var log bytes.Buffer
	h.srv.runs.cfg.Log = &log
	h.srv.runs.stopWait = 50 * time.Millisecond
	id := h.start(t, map[string]any{})
	h.waitStarted(t, 1)
	start := time.Now()
	h.srv.StopRuns()
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("StopRuns took %s", d)
	}
	if !strings.Contains(log.String(), "gave up") || !strings.Contains(log.String(), "run-"+id+"-0") {
		t.Errorf("log = %q", log.String())
	}
	// rm --force would drop the record of a sandbox that keeps running.
	if !strings.Contains(log.String(), "`modalbox rm NAME`") || strings.Contains(log.String(), "--force") {
		t.Errorf("advice in the log = %q", log.String())
	}
	close(h.release)
	h.waitDone(t, id)
}

// The request that started a run ends, and its context is cancelled, long
// before the run does.
func TestRunOutlivesItsRequest(t *testing.T) {
	h := newRunHarness(t)
	request, end := context.WithCancel(context.Background())
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"modalbox_run","arguments":{"command":["user-command"]}}}`
	if resp, ok := h.srv.HandleRequest(request, []byte(body)); !ok || !strings.Contains(string(resp), "run_id") {
		t.Fatalf("response = %s", resp)
	}
	end()
	h.waitStarted(t, 1)
	id := h.srv.runs.list()[0].id
	time.Sleep(50 * time.Millisecond)
	if st := h.mustCall(t, toolNameRunStatus, map[string]any{"run_id": id}); st["state"] != runRunning {
		t.Fatalf("state = %v", st["state"])
	}
	close(h.release)
	if st := h.waitDone(t, id); st["state"] != runSucceeded {
		t.Errorf("state = %v", st["state"])
	}

	// A request cancelled before the start does not start anything.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := h.created()
	if res := h.srv.callTool(ctx, toolNameRun, json.RawMessage(`{"command":["user-command"]}`)); !res.IsError {
		t.Error("a cancelled request started a run")
	}
	if h.created() != before {
		t.Error("a cancelled request created a sandbox")
	}
}

// Following and cancelling a run must work while a long modalbox_exec holds
// the request queue, and many answers at once must stay separate lines.
func TestRunToolsAnswerDuringAnotherRequest(t *testing.T) {
	h := newRunHarness(t)
	now := time.Now()
	if err := h.st.CreateBox(context.Background(), &types.Box{Name: "api", SandboxID: "sb-api", Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now}); err != nil {
		t.Fatal(err)
	}
	c := h.serve(t)
	c.send(t, 1, toolNameRun, map[string]any{"command": []string{"user-command"}})
	_, text := c.receive(t)
	var reply struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(text), &reply); err != nil {
		t.Fatal(err)
	}
	h.waitStarted(t, 1)

	c.send(t, 2, "modalbox_exec", map[string]any{"name": "api", "command": []string{"user-command"}})
	h.waitStarted(t, 1)

	const n = 40
	go func() {
		for i := range n {
			c.send(t, 100+i, toolNameRunStatus, map[string]any{"run_id": reply.RunID})
		}
	}()
	// Requests beyond maxConcurrentRequests at one moment queue behind the
	// exec, so read only as many as are certain to be answered.
	seen := map[int]bool{}
	for range maxConcurrentRequests {
		id, _ := c.receive(t)
		if id < 100 || seen[id] {
			t.Fatalf("unexpected response id %d", id)
		}
		seen[id] = true
	}
	close(h.release)
	for len(seen) < n+1 {
		id, _ := c.receive(t)
		if seen[id] {
			t.Fatalf("response %d sent twice", id)
		}
		seen[id] = true
	}
	if !seen[2] {
		t.Error("exec was not answered")
	}
}

func TestRunStatusWait(t *testing.T) {
	h := newRunHarness(t)
	id := h.start(t, map[string]any{})
	h.waitStarted(t, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		time.Sleep(50 * time.Millisecond)
		close(h.release)
	})
	st := h.mustCall(t, toolNameRunStatus, map[string]any{"run_id": id, "wait_secs": 50, "output_lines": 0})
	wg.Wait()
	if st["state"] != runSucceeded || st["output"] != "" || st["output_truncated"] != true {
		t.Errorf("status = %v", st)
	}
}

func TestRunLimits(t *testing.T) {
	h := newRunHarness(t)
	h.start(t, map[string]any{"count": 10})
	if _, errText := h.call(t, toolNameRun, map[string]any{"command": "user-command", "count": 7}); !strings.Contains(errText, "sandboxes") {
		t.Errorf("17 sandboxes accepted: %q", errText)
	}
	h.start(t, map[string]any{})
	h.start(t, map[string]any{})
	if _, errText := h.call(t, toolNameRun, map[string]any{"command": "user-command"}); !strings.Contains(errText, "already active") {
		t.Errorf("a fourth run was accepted: %q", errText)
	}
	close(h.release)
	for _, r := range h.srv.runs.list() {
		h.waitDone(t, r.id)
	}
	for range maxFinishedRuns + 3 {
		h.waitDone(t, h.start(t, map[string]any{}))
	}
	h.srv.runs.wg.Wait()
	if n := len(h.srv.runs.list()); n != maxFinishedRuns {
		t.Errorf("%d finished runs kept, want %d", n, maxFinishedRuns)
	}
}

func TestOutputLog(t *testing.T) {
	l := &outputLog{limit: 1000}
	for i := range 1000 {
		fmt.Fprintf(l, "line %d\n", i)
	}
	if len(l.buf) > 2*l.limit {
		t.Errorf("kept %d bytes", len(l.buf))
	}
	if got, more := l.tail(2, 1<<20); got != "line 998\nline 999" || !more {
		t.Errorf("tail = %q, %v", got, more)
	}
	if got, _ := l.tail(1000, 20); got != "line 998\nline 999" {
		t.Errorf("tail limited to 20 bytes = %q", got)
	}

	l = &outputLog{limit: 10000}
	fmt.Fprintf(l, "10%%\r50%%\r100%%\r\n%s\n", strings.Repeat("é", 2000))
	got, more := l.tail(10, 1<<20)
	first, second, _ := strings.Cut(got, "\n")
	if first != "100%" || len(second) > 1003 || !strings.HasSuffix(second, "é...") || more {
		t.Errorf("tail = %q, %v", got, more)
	}
	if got, more := (&outputLog{limit: 10}).tail(5, 100); got != "" || more {
		t.Errorf("empty tail = %q, %v", got, more)
	}
}

// The warning is also printed, but output is cut to the last lines.
func TestRunStatusWarnsAboutOutdatedSource(t *testing.T) {
	h := newRunHarness(t)
	close(h.release)
	if err := h.st.CreateBox(context.Background(), &types.Box{
		Name: "src", SandboxID: "sb-second", Profile: types.ProfileGPU, GPU: "T4", Status: types.StatusPaused,
		SnapshotImageID: "im-first", SnapshotInfo: &types.ImageInfo{ImageID: "im-first", SandboxID: "sb-first"},
	}); err != nil {
		t.Fatal(err)
	}
	h.lc.snapshotF = func(context.Context, *types.Box) (string, error) { return "im-first", nil }
	st := h.waitDone(t, h.start(t, map[string]any{"from": "src"}))
	if w, _ := st["warnings"].([]any); len(w) != 1 || !strings.Contains(w[0].(string), "im-first was taken before that") {
		t.Errorf("warnings = %v", st["warnings"])
	}
}
