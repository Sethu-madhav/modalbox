package main

import (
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

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// editStdout lets edit change everything an exec writes to stdout. An error
// from edit is what reading it ends with.
func editStdout(p *types.ExecPipes, edit func([]byte) ([]byte, error)) {
	orig := p.Stdout
	r, w := io.Pipe()
	p.Stdout = r
	go func() {
		data, _ := io.ReadAll(orig)
		_ = orig.Close()
		data, err := edit(data)
		_, _ = w.Write(data)
		_ = w.CloseWithError(err)
	}()
}

// tarWithoutEnd cuts a tar stream right before its end marker.
func tarWithoutEnd(data []byte) []byte {
	return data[:(len(bytes.TrimRight(data, "\x00"))+511)/512*512]
}

func TestRunCollectNoticesBrokenStream(t *testing.T) {
	for name, streamErr := range map[string]error{"looks finished": nil, "fails": errors.New("stream reset")} {
		t.Run(name, func(t *testing.T) {
			h := newRunHarness(t)
			h.lc.wrapPipes = func(_ *types.Box, argv []string, p *types.ExecPipes) {
				if slices.Contains(argv, "modalbox-run-collect") {
					editStdout(p, func(data []byte) ([]byte, error) { return tarWithoutEnd(data), streamErr })
				}
			}
			collect := filepath.Join(t.TempDir(), "c")
			err := runRun(context.Background(), h.deps(), runOptions{Count: 1, CollectDir: collect, Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"`}})
			if err == nil || !strings.Contains(err.Error(), "run-abc123-0: collect failed") {
				t.Errorf("err = %v, want a failed collect", err)
			}
			if _, err := os.Stat(filepath.Join(collect, "abc123", "run-abc123-0")); err == nil {
				t.Error("an incomplete copy was saved as if it were complete")
			}
		})
	}
}

func TestForkCollectNoticesBrokenStream(t *testing.T) {
	requireGit(t)
	for name, tc := range map[string]struct {
		keep int // bytes of the patch that arrive
		err  error
	}{
		"cut":                     {60, nil},
		"cut before anything":     {0, nil},
		"fails":                   {60, errors.New("stream reset")},
		"fails before first byte": {0, errors.New("stream reset")},
	} {
		t.Run(name, func(t *testing.T) {
			src := forkSourceBox("dev1")
			src.RepoURL = "git@github.com:acme/webapp.git"
			h := newForkHarness(t, src)
			h.lc.template = makeRepoTemplate(t)
			h.lc.wrapPipes = func(_ *types.Box, argv []string, p *types.ExecPipes) {
				if slices.Contains(argv, "modalbox-fork-collect") && argv[len(argv)-1] == "patch" {
					editStdout(p, func(data []byte) ([]byte, error) { return data[:tc.keep], tc.err })
				}
			}
			dir := filepath.Join(t.TempDir(), "forks")
			err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 1, Parallel: 1, CollectDir: dir, Command: []string{"/bin/sh", "-c", "echo two >> a.txt"}})
			if err == nil || !strings.Contains(err.Error(), "dev1-f1: collect failed") {
				t.Errorf("err = %v, want a failed collect", err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("a patch that did not arrive was saved: %v", entries)
			}
			if strings.Contains(h.out.String()+h.errOut.String(), "changed nothing") {
				t.Errorf("a lost patch was reported as no changes:\n%s", h.errOut.String())
			}
		})
	}
}

func TestForkPrepareNoticesMissingLines(t *testing.T) {
	requireGit(t)
	src := forkSourceBox("dev1")
	src.RepoURL = "git@github.com:acme/webapp.git"
	h := newForkHarness(t, src)
	h.lc.template = makeRepoTemplate(t)
	h.lc.wrapPipes = func(_ *types.Box, argv []string, p *types.ExecPipes) {
		if slices.Contains(argv, "modalbox-fork-prepare") {
			editStdout(p, func(data []byte) ([]byte, error) { return data[:bytes.IndexByte(data, '\n')+1], nil })
		}
	}
	err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 1, Parallel: 1, CollectDir: t.TempDir(), Command: []string{"true"}})
	if err == nil || !strings.Contains(fmt.Sprint(err), "incomplete") {
		t.Errorf("err = %v, want the incomplete answer reported instead of \"not a git repository\"", err)
	}
}

// breakCollect makes the first n collects of a run lose their stream.
func (h *runHarness) breakCollect(n int, sandbox string) (calls func() int) {
	var mu sync.Mutex
	count := 0
	h.lc.wrapPipes = func(box *types.Box, argv []string, p *types.ExecPipes) {
		if !slices.Contains(argv, "modalbox-run-collect") || sandbox != "" && box.Name != sandbox {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if count++; count <= n {
			editStdout(p, func(data []byte) ([]byte, error) { return tarWithoutEnd(data), errors.New("stream reset") })
		}
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

const always = 1 << 30

// requireKept checks that a sandbox is paused with its output still in it.
func (h *runHarness) requireKept(t *testing.T, name, file, want string) {
	t.Helper()
	if slices.Contains(h.lc.terminated, name) || !slices.Contains(h.lc.paused, name) {
		t.Errorf("terminated %v, paused %v; want %s paused only", h.lc.terminated, h.lc.paused, name)
	}
	if b, err := h.st.GetBox(context.Background(), name); err != nil || b.Status != types.StatusPaused {
		t.Errorf("record of %s = %+v, %v", name, b, err)
	}
	if data, err := os.ReadFile(filepath.Join(h.lc.home(name), "outputs", file)); err != nil || strings.TrimSpace(string(data)) != want {
		t.Errorf("output in the sandbox = %q, %v; want %q", data, err, want)
	}
}

func TestRunCollectIsRetried(t *testing.T) {
	h := newRunHarness(t)
	calls := h.breakCollect(2, "")
	collect := t.TempDir()
	if err := runRun(context.Background(), h.deps(), runOptions{Count: 1, CollectDir: collect, Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"`}}); err != nil {
		t.Fatalf("%v\n%s", err, h.errOut.String())
	}
	if calls() != 3 || strings.Count(h.errOut.String(), "trying again") != 2 {
		t.Errorf("collects = %d\n%s", calls(), h.errOut.String())
	}
	if data, _ := os.ReadFile(filepath.Join(collect, "abc123", "run-abc123-0", "f.txt")); string(data) != "hi\n" {
		t.Errorf("collected %q", data)
	}
	if entries, _ := os.ReadDir(filepath.Join(collect, "abc123")); len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
	h.requireNoBoxesLeft(t)
}

func TestRunFailedCollectKeepsTheSandbox(t *testing.T) {
	h := newRunHarness(t)
	h.breakCollect(always, "run-abc123-1")
	collect := t.TempDir()
	err := runRun(context.Background(), h.deps(), runOptions{Count: 2, Parallel: 2, CollectDir: collect, Command: []string{"/bin/sh", "-c", `echo "hi $MODALBOX_RUN_INDEX" > "$MODALBOX_OUTPUT/f.txt"`}})
	if err == nil {
		t.Fatal("results are missing, so the run must fail")
	}
	for _, want := range []string{"run-abc123-1: collect failed", "stream reset", "exists only in this sandbox, in /home/dev/outputs; the sandbox is paused ($0/hr)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	h.requireKept(t, "run-abc123-1", "f.txt", "hi 1")
	if fmt.Sprint(h.lc.terminated) != "[run-abc123-0]" {
		t.Errorf("terminated = %v; the other sandbox is not affected", h.lc.terminated)
	}
	const cmd = "modalbox ssh run-abc123-1 tar -C /home/dev/outputs -cf - . > run-abc123-1.tar"
	for _, want := range []string{"Output NOT copied to this machine:", cmd, "modalbox rm --force run-abc123-1"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, h.out.String())
		}
	}
	if !strings.Contains(h.errOut.String(), "paused ($0/hr), not removed") || !strings.Contains(h.errOut.String(), cmd) {
		t.Errorf("progress:\n%s", h.errOut.String())
	}
	if _, err := os.Stat(filepath.Join(collect, "abc123", "run-abc123-1.partial", "f.txt")); err != nil {
		t.Errorf("what arrived was not kept: %v", err)
	}
	events, _ := h.st.ListEvents(context.Background(), "run-abc123-1", 10)
	if !slices.ContainsFunc(events, func(e *types.Event) bool {
		return e.Event == types.EventError && strings.Contains(e.Detail, "could not be copied")
	}) {
		t.Errorf("events = %+v", events)
	}
	if testing.Verbose() {
		t.Logf("stdout:\n%s\nstderr:\n%s\nerror: %v", h.out.String(), h.errOut.String(), err)
	}
}

func TestRunFailedCollectJSON(t *testing.T) {
	h := newRunHarness(t)
	h.breakCollect(always, "")
	err := runRun(context.Background(), h.deps(), runOptions{Items: []string{"a"}, Count: 1, JSON: true, CollectDir: t.TempDir(), Command: []string{"/bin/sh", "-c", `echo {} > "$MODALBOX_OUTPUT/f.txt"`}})
	if err == nil {
		t.Fatal("want an error")
	}
	var res struct {
		OK        bool
		Problems  []string
		Sandboxes []struct {
			Status  string
			Unsaved struct {
				Path, CopyCommand, RemoveCommand string
				Item                             *int
			} `json:"unsaved_output"`
		}
	}
	if err := json.Unmarshal(bytes.ReplaceAll(bytes.ReplaceAll(h.out.Bytes(), []byte("copy_command"), []byte("copycommand")), []byte("remove_command"), []byte("removecommand")), &res); err != nil {
		t.Fatal(err)
	}
	u := res.Sandboxes[0].Unsaved
	if res.OK || len(res.Problems) != 2 || res.Sandboxes[0].Status != "paused" || u.Path != "/home/dev/outputs" || u.Item == nil || *u.Item != 0 || u.CopyCommand == "" || u.RemoveCommand == "" {
		t.Errorf("result = %+v", res)
	}
}

// The next item would empty the output directory.
func TestRunFailedCollectStopsTheWorker(t *testing.T) {
	h := newRunHarness(t)
	h.breakCollect(always, "run-abc123-0")
	err := runRun(context.Background(), h.deps(), runOptions{Items: []string{"a", "b"}, Count: 1, CollectDir: t.TempDir(), Command: []string{"/bin/sh", "-c", `echo {} > "$MODALBOX_OUTPUT/f.txt"`}})
	if err == nil || !strings.Contains(err.Error(), "item #0: collect failed") || !strings.Contains(err.Error(), `item #1 "b": not run`) || !strings.Contains(err.Error(), "the output of item #0 was not copied") {
		t.Errorf("err = %v", err)
	}
	h.requireKept(t, "run-abc123-0", "f.txt", "a")
	if !strings.Contains(h.out.String(), "holds output that was not copied") || !strings.Contains(h.errOut.String(), "takes no more items") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", h.out.String(), h.errOut.String())
	}
}

func TestRunOtherWorkersGoOnAfterFailedCollect(t *testing.T) {
	h := newRunHarness(t)
	h.breakCollect(always, "run-abc123-0")
	collect := t.TempDir()
	script := `[ "$MODALBOX_RUN_INDEX" = 1 ] && sleep 0.3; echo {} > "$MODALBOX_OUTPUT/f.txt"`
	err := runRun(context.Background(), h.deps(), runOptions{Items: []string{"a", "b", "c", "d"}, Count: 2, Parallel: 2, CollectDir: collect, Command: []string{"/bin/sh", "-c", script}})
	if err == nil || strings.Contains(err.Error(), "not run") {
		t.Errorf("err = %v", err)
	}
	if entries, _ := filepath.Glob(filepath.Join(collect, "abc123", "item-?-?")); len(entries) != 3 {
		t.Errorf("collected %v, want three items", entries)
	}
	if fmt.Sprint(h.lc.paused, h.lc.terminated) != "[run-abc123-0] [run-abc123-1]" {
		t.Errorf("paused %v, terminated %v", h.lc.paused, h.lc.terminated)
	}
}

// Causes on this machine, which another try cannot fix.
func TestRunCollectLocalFailureIsNotRetried(t *testing.T) {
	t.Run("names the disk cannot tell apart", func(t *testing.T) {
		h := newRunHarness(t)
		calls := h.breakCollect(0, "")
		count := h.lc.wrapPipes
		h.lc.wrapPipes = func(box *types.Box, argv []string, p *types.ExecPipes) {
			count(box, argv, p)
			if slices.Contains(argv, "modalbox-run-collect") {
				editStdout(p, func(data []byte) ([]byte, error) {
					entries := tarWithoutEnd(data)
					return append(append([]byte(nil), entries...), data...), nil // every name twice
				})
			}
		}
		err := runRun(context.Background(), h.deps(), runOptions{Count: 1, CollectDir: t.TempDir(), Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"`}})
		if err == nil || !strings.Contains(err.Error(), "upper and lower case") || calls() != 1 {
			t.Errorf("err = %v after %d collects", err, calls())
		}
		h.requireKept(t, "run-abc123-0", "f.txt", "hi")
	})
	t.Run("no place to write", func(t *testing.T) {
		h := newRunHarness(t)
		calls := h.breakCollect(0, "")
		collect := t.TempDir()
		h.lc.onExec = func(_ *types.Box, argv []string) {
			if strings.Contains(strings.Join(argv, " "), "item-marker") {
				_ = os.RemoveAll(filepath.Join(collect, "abc123"))
			}
		}
		err := runRun(context.Background(), h.deps(), runOptions{Count: 1, Items: []string{"a", "b"}, CollectDir: collect, Command: []string{"/bin/sh", "-c", `echo {} > "$MODALBOX_OUTPUT/f.txt" # item-marker`}})
		if err == nil || !strings.Contains(err.Error(), "create directory in") || calls() != 0 {
			t.Errorf("err = %v after %d collects", err, calls())
		}
		h.requireKept(t, "run-abc123-0", "f.txt", "a")
	})
}

// Without an output directory there is nothing to keep a sandbox for.
func TestRunMissingOutputDirectoryKeepsNothing(t *testing.T) {
	h := newRunHarness(t)
	calls := h.breakCollect(0, "")
	err := runRun(context.Background(), h.deps(), runOptions{Items: []string{"a", "b"}, Count: 1, CollectDir: t.TempDir(), Command: []string{"/bin/sh", "-c", `[ {} = b ] || rmdir "$MODALBOX_OUTPUT"`}})
	if err == nil || !strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "not run") || calls() != 2 {
		t.Errorf("err = %v after %d collects", err, calls())
	}
	h.requireNoBoxesLeft(t)
}

func TestRunFailedCollectWhenPauseFailsOrIsNotWanted(t *testing.T) {
	for after, tc := range map[string]struct {
		pauseErr error
		want     []string
	}{
		"rm":    {errors.New("snapshot refused"), []string{"because pausing it failed", "pausing it failed (snapshot refused)"}},
		"keep":  {nil, []string{"the sandbox is still running and billed"}},
		"pause": {nil, []string{"the sandbox is paused ($0/hr)"}},
	} {
		t.Run(after, func(t *testing.T) {
			h := newRunHarness(t)
			h.breakCollect(always, "")
			h.lc.pauseErr = map[string]error{"run-abc123-0": tc.pauseErr}
			err := runRun(context.Background(), h.deps(), runOptions{Count: 1, After: after, CollectDir: t.TempDir(), Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"`}})
			for _, want := range tc.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("error lacks %q: %v", want, err)
				}
			}
			if len(h.lc.terminated) != 0 || strings.Contains(fmt.Sprint(err), "--after rm failed") {
				t.Errorf("terminated %v, err = %v", h.lc.terminated, err)
			}
			if after != "pause" && !strings.Contains(h.errOut.String(), "Before removing it, copy its output: modalbox ssh") {
				t.Errorf("progress:\n%s", h.errOut.String())
			}
		})
	}
}

// Ctrl-C still means --after, but what was not copied is reported.
func TestRunInterruptDuringCollect(t *testing.T) {
	h := newRunHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.lc.onExec = func(_ *types.Box, argv []string) {
		if slices.Contains(argv, "modalbox-run-collect") {
			cancel()
		}
	}
	err := runRun(ctx, h.deps(), runOptions{Count: 1, CollectDir: t.TempDir(), Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"`}})
	if err == nil || !strings.Contains(err.Error(), "run-abc123-0: collect failed (interrupted") {
		t.Errorf("err = %v", err)
	}
	h.requireNoBoxesLeft(t)
}

func TestForkFailedCollectKeepsTheClone(t *testing.T) {
	requireGit(t)
	for _, failures := range []int{2, always} {
		src := forkSourceBox("dev1")
		src.RepoURL = "git@github.com:acme/webapp.git"
		h := newForkHarness(t, src)
		h.lc.template = makeRepoTemplate(t)
		calls := 0
		h.lc.wrapPipes = func(box *types.Box, argv []string, p *types.ExecPipes) {
			if box.Name == "dev1-f1" && slices.Contains(argv, "modalbox-fork-collect") && argv[len(argv)-1] == "patch" {
				if calls++; calls <= failures {
					editStdout(p, func(data []byte) ([]byte, error) { return data[:20], errors.New("stream reset") })
				}
			}
		}
		dir := t.TempDir()
		err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 2, After: "rm", CollectDir: dir, Command: []string{"/bin/sh", "-c", "echo two >> a.txt"}})
		if calls != 3 {
			t.Errorf("collects = %d", calls)
		}
		if failures == 2 {
			if err != nil || len(h.lc.paused) != 0 || len(h.lc.terminated) != 2 {
				t.Errorf("after a retry: err = %v, paused %v, terminated %v", err, h.lc.paused, h.lc.terminated)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "dev1-f1: the output was not copied and exists only in this sandbox") {
			t.Errorf("err = %v", err)
		}
		if fmt.Sprint(h.lc.paused, h.lc.terminated) != "[dev1-f1] [dev1-f2]" {
			t.Errorf("paused %v, terminated %v", h.lc.paused, h.lc.terminated)
		}
		if !strings.Contains(h.out.String(), "Output NOT copied") || !strings.Contains(h.out.String(), "modalbox ssh dev1-f1 tar -C ") {
			t.Errorf("summary:\n%s", h.out.String())
		}
	}
}
