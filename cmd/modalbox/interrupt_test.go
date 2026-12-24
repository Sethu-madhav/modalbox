package main

import (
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

// afterExit calls f when the remote command has exited, before the exit code is
// reported.
func afterExit(p *types.ExecPipes, f func()) {
	wait := p.WaitContextFunc
	p.WaitContextFunc = func(ctx context.Context) (int, error) {
		code, err := wait(ctx)
		if err == nil {
			f()
		}
		return code, err
	}
}

func isCollect(argv []string) bool {
	return slices.Contains(argv, "modalbox-run-collect") || slices.Contains(argv, "modalbox-fork-collect")
}

func isUserCommand(argv []string) bool {
	return strings.Contains(strings.Join(argv, " "), "user-command")
}

// The command is done, but the interrupt comes before its output is here.
func TestRunInterruptKeepsFinishedOutput(t *testing.T) {
	for name, interrupt := range map[string]func(h *runHarness, cancel func()){
		"while copying": func(h *runHarness, cancel func()) {
			h.lc.onExec = func(_ *types.Box, argv []string) {
				if isCollect(argv) {
					cancel()
				}
			}
		},
		"before copying": func(h *runHarness, cancel func()) {
			h.lc.wrapPipes = func(_ *types.Box, argv []string, p *types.ExecPipes) {
				if isUserCommand(argv) {
					afterExit(p, cancel)
				}
			}
		},
		"while waiting to try again": func(h *runHarness, cancel func()) {
			h.breakCollect(always, "")
			h.lc.onExec = func(_ *types.Box, argv []string) {
				if isCollect(argv) {
					time.AfterFunc(300*time.Millisecond, cancel)
				}
			}
		},
	} {
		for _, items := range [][]string{nil, {"a", "b"}} {
			for _, exit := range []int{0, 7} {
				t.Run(fmt.Sprintf("%s, %d items, exit %d", name, len(items), exit), func(t *testing.T) {
					h := newRunHarness(t)
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					interrupt(h, cancel)
					deps := h.deps()
					deps.CollectBackoff = time.Minute
					start := time.Now()
					err := runRun(ctx, deps, runOptions{Count: 1, Items: items, JSON: true, CollectDir: t.TempDir(),
						Command: []string{"/bin/sh", "-c", fmt.Sprintf(`echo hi > "$MODALBOX_OUTPUT/f.txt"; exit %d # user-command`, exit)}})
					if time.Since(start) > 20*time.Second {
						t.Error("the interrupt did not end the wait")
					}
					for _, want := range []string{"interrupted", "collect failed (interrupted", "exists only in this sandbox", "the sandbox is paused ($0/hr)"} {
						if err == nil || !strings.Contains(err.Error(), want) {
							t.Errorf("error lacks %q: %v", want, err)
						}
					}
					h.requireKept(t, "run-abc123-0", "f.txt", "hi")
					var res struct {
						Sandboxes []struct {
							Unsaved *fanout.Unsaved `json:"unsaved_output"`
						}
						Items []struct{ Status string }
					}
					if err := json.Unmarshal(h.out.Bytes(), &res); err != nil {
						t.Fatal(err)
					}
					if u := res.Sandboxes[0].Unsaved; u == nil || u.CopyCommand == "" || u.RemoveCommand == "" || (u.Item != nil) != (items != nil) {
						t.Errorf("unsaved_output = %+v", u)
					}
					if want := map[int]string{0: "done", 7: "failed"}[exit]; items != nil && (res.Items[0].Status != want || res.Items[1].Status != "interrupted") {
						t.Errorf("items = %+v", res.Items)
					}
				})
			}
		}
	}
}

// A failed item that would have been tried again is not going to be.
func TestRunInterruptKeepsOutputOfFailedItemWithRetriesLeft(t *testing.T) {
	h := newRunHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.lc.wrapPipes = func(_ *types.Box, argv []string, p *types.ExecPipes) {
		if isUserCommand(argv) {
			afterExit(p, cancel)
		}
	}
	err := runRun(ctx, h.deps(), runOptions{Count: 1, Items: []string{"a"}, Retries: 2, CollectDir: t.TempDir(),
		Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"; exit 3 # user-command`}})
	if err == nil || !strings.Contains(err.Error(), "exit 3 after 1 attempt") {
		t.Errorf("err = %v", err)
	}
	h.requireKept(t, "run-abc123-0", "f.txt", "hi")
}

func TestRunInterruptRemovesSandboxesWithoutUnsavedOutput(t *testing.T) {
	h := newRunHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	started := 0
	h.lc.onExec = func(_ *types.Box, argv []string) {
		if isUserCommand(argv) {
			mu.Lock()
			defer mu.Unlock()
			// Both sandboxes have an output that was copied, and run the next item.
			if started++; started == 4 {
				time.AfterFunc(200*time.Millisecond, cancel)
			}
		}
	}
	collect := t.TempDir()
	err := runRun(ctx, h.deps(), runOptions{Count: 2, Parallel: 2, Items: []string{"0.3", "0.3", "30", "30"}, CollectDir: collect,
		Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"; exec sleep {} # user-command`}})
	if err == nil || strings.Contains(err.Error(), "exists only") {
		t.Errorf("err = %v", err)
	}
	if got, _ := filepath.Glob(filepath.Join(collect, "abc123", "*", "f.txt")); len(got) != 2 {
		t.Errorf("collected %v", got)
	}
	if len(h.lc.paused) != 0 || len(h.lc.terminated) != 2 {
		t.Errorf("paused %v, terminated %v", h.lc.paused, h.lc.terminated)
	}
	h.requireNoBoxesLeft(t)
}

func TestForkInterruptKeepsFinishedChanges(t *testing.T) {
	requireGit(t)
	src := forkSourceBox("dev1")
	src.RepoURL = "git@github.com:acme/webapp.git"
	h := newForkHarness(t, src)
	h.lc.template = makeRepoTemplate(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.lc.onExec = func(_ *types.Box, argv []string) {
		if isCollect(argv) {
			cancel()
		}
	}
	script := `echo two >> a.txt; [ "$MODALBOX_FORK_INDEX" = 1 ] || exec sleep 30`
	err := runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 2, After: "rm", CollectDir: t.TempDir(), Command: []string{"/bin/sh", "-c", script}})
	if err == nil || !strings.Contains(err.Error(), "dev1-f1: collect failed (interrupted)") || !strings.Contains(err.Error(), "dev1-f1: the output was not copied") {
		t.Errorf("err = %v", err)
	}
	if fmt.Sprint(h.lc.paused, h.lc.terminated) != "[dev1-f1] [dev1-f2]" {
		t.Errorf("paused %v, terminated %v", h.lc.paused, h.lc.terminated)
	}
	if !strings.Contains(h.out.String(), "modalbox ssh dev1-f1 tar -C ") {
		t.Errorf("summary:\n%s", h.out.String())
	}
}

// syncBuffer can be read while others write to it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestRepeatedCtrlC(t *testing.T) {
	h := newRunHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.lc.onExec = func(b *types.Box, argv []string) {
		if isCollect(argv) {
			cancel()
		}
	}
	deps := h.deps()
	progress := &syncBuffer{}
	deps.ErrOut, deps.Out = progress, io.Discard
	deps.Live = &fanout.Live{}
	pausing, removing, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	deps.Pause = func(_ context.Context, b *types.Box) (*types.Box, error) {
		close(pausing)
		<-release
		return b, nil
	}
	deps.Remove = func(context.Context, *types.Box, io.Writer) error {
		close(removing)
		<-release
		return nil
	}
	signals := make(chan os.Signal)
	result := make(chan error, 1)
	go func() {
		result <- finishOrQuit(ctx, progress, deps.Live, func() (<-chan os.Signal, func()) { return signals, func() {} }, func() error {
			defer close(finished)
			return runRun(ctx, deps, runOptions{Count: 2, Parallel: 2, CollectDir: t.TempDir(),
				Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"; [ "$MODALBOX_RUN_INDEX" = 0 ] || exec sleep 30`}})
		})
	}()
	<-pausing
	<-removing
	signals <- os.Interrupt
	signals <- os.Interrupt // too quick: the list has only just appeared
	select {
	case err := <-result:
		t.Fatalf("gave up at once: %v", err)
	case <-time.After(quitDelay + 100*time.Millisecond):
	}
	for _, want := range []string{"run-abc123-0: being paused; it has the only copy of the output", "run-abc123-1: being removed", "Press Ctrl-C again to exit now"} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, progress.String())
		}
	}
	signals <- os.Interrupt
	err := <-result
	var exit *types.ExitError
	if !errors.As(err, &exit) || exit.Code != 130 {
		t.Errorf("err = %v", err)
	}
	for _, want := range []string{"modalbox pause run-abc123-0", "modalbox ssh run-abc123-0 tar", "modalbox rm run-abc123-1"} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("leftovers lack %q:\n%s", want, progress.String())
		}
	}
	close(release)
	<-finished
	if deps.Live.Abandoned() != "" {
		t.Errorf("still listed: %s", deps.Live.Abandoned())
	}
}

// Work that ends by itself is not affected, with or without an interrupt.
func TestFinishOrQuitReturnsTheResult(t *testing.T) {
	want := errors.New("result")
	for _, interrupted := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		if interrupted {
			cancel()
		}
		if err := finishOrQuit(ctx, io.Discard, nil, repeatedSignals, func() error { return want }); err != want {
			t.Errorf("err = %v", err)
		}
		cancel()
	}
}

// quitWhile runs start, waits until the sandbox is being ended after an
// interrupt, and presses Ctrl-C twice more. It returns what was printed.
func quitWhile(t *testing.T, ending <-chan struct{}, progress *syncBuffer, status string,
	start func(repeated func() (<-chan os.Signal, func()), closeAll func()) error, release chan struct{}) {
	t.Helper()
	signals := make(chan os.Signal)
	closed := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- start(func() (<-chan os.Signal, func()) { return signals, func() {} }, func() { close(closed) })
	}()
	wait := func(what string, c <-chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case err := <-result:
			t.Fatalf("ended before %s: %v\n%s", what, err, progress)
		case <-time.After(20 * time.Second):
			t.Fatalf("no %s\n%s", what, progress)
		}
	}
	wait("the end of the sandbox", ending)
	press := func() {
		t.Helper()
		select {
		case signals <- os.Interrupt:
		case <-time.After(20 * time.Second):
			t.Fatal("nobody listens for another Ctrl-C")
		}
	}
	press()
	time.Sleep(quitDelay + 100*time.Millisecond)
	select {
	case <-closed:
		t.Error("the store and client were closed while still in use")
	default:
	}
	if !strings.Contains(progress.String(), status) {
		t.Errorf("status lacks %q:\n%s", status, progress)
	}
	press()
	var exit *types.ExitError
	if err := <-result; !errors.As(err, &exit) || exit.Code != 130 {
		t.Errorf("err = %v", err)
	}
	close(release)
	<-closed
}

func TestRepeatedCtrlCDuringRecipePrepare(t *testing.T) {
	h := newRecipeRunHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.rl.onSetup = cancel
	deps, progress := h.deps(), &syncBuffer{}
	deps.ErrOut = progress
	removing, release := make(chan struct{}), make(chan struct{})
	deps.Remove = func(context.Context, *types.Box, io.Writer) error {
		close(removing)
		<-release
		return nil
	}
	quitWhile(t, removing, progress, ": being removed", func(repeated func() (<-chan os.Signal, func()), closeAll func()) error {
		return recipePrepareOrQuit(ctx, deps, runOptions{Recipe: h.path}, closeAll, repeated)
	}, release)
	if !strings.Contains(progress.String(), "modalbox rm prep-demo-") {
		t.Errorf("no way to remove it:\n%s", progress)
	}
}

// A clone without a git repository has the only copy of what its command did.
func TestRepeatedCtrlCDuringFork(t *testing.T) {
	requireGit(t)
	h := newForkHarness(t, forkSourceBox("dev1"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps, progress := h.deps(), &syncBuffer{}
	deps.ErrOut, deps.Live = progress, &fanout.Live{}
	pausing, release := make(chan struct{}), make(chan struct{})
	deps.Pause = func(_ context.Context, b *types.Box) (*types.Box, error) {
		cancel()
		close(pausing)
		<-release
		return b, nil
	}
	quitWhile(t, pausing, progress, "dev1-f1: being paused; it has the only copy of the output", func(repeated func() (<-chan os.Signal, func()), closeAll func()) error {
		return finishOrQuit(ctx, progress, deps.Live, repeated, func() error {
			defer closeAll()
			return runFork(ctx, deps, forkOptions{Source: "dev1", Count: 1, Parallel: 1, After: "rm", CollectDir: t.TempDir(), Command: []string{"/bin/sh", "-c", "echo hi > file.txt"}})
		})
	}, release)
	for _, want := range []string{"modalbox pause dev1-f1", "modalbox ssh dev1-f1 tar"} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("leftovers lack %q:\n%s", want, progress)
		}
	}
}

// slowPause is a recipeFakeLifecycle whose Pause takes until release is closed.
type slowPause struct {
	*recipeFakeLifecycle
	pausing, release chan struct{}
}

func (s slowPause) Pause(ctx context.Context, b *types.Box) (*types.Box, error) {
	close(s.pausing)
	<-s.release
	return s.recipeFakeLifecycle.Pause(ctx, b)
}

func TestRepeatedCtrlCDuringUpRecipe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &recipeFakeLifecycle{execResult: func(argv []string) (int, string, error) {
		if execKind(argv) == "setup" {
			cancel()
			return 0, "", context.Canceled
		}
		return 0, "", nil
	}}
	lc := slowPause{f, make(chan struct{}), make(chan struct{})}
	st := newForkTestStore(t)
	progress := &syncBuffer{}
	quitWhile(t, lc.pausing, progress, "b: being paused", func(repeated func() (<-chan os.Signal, func()), closeAll func()) error {
		return upOrQuit(ctx, upDeps{lc: lc, st: st, cfg: &types.Config{}, out: io.Discard, errOut: progress},
			upRequest{opts: types.CreateOpts{Name: "b", Profile: types.ProfileGPU, GPU: "L4"}, recipe: mustRecipe(t, testRecipe)}, closeAll, repeated)
	}, lc.release)
	for _, want := range []string{"modalbox pause b", "modalbox rm b"} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("leftovers lack %q:\n%s", want, progress)
		}
	}
	// Whoever waits gets the pause to its end.
	if got, err := st.GetBox(context.Background(), "b"); err != nil || got.Status != types.StatusPaused {
		t.Errorf("box = %+v, %v", got, err)
	}
}
