package batch

import (
	"bytes"
	"context"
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

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// forkFake answers fork's own scripts with fixed text, so these tests need no
// git. The tests in cmd/modalbox run the scripts on real repositories.
type forkFake struct {
	mu         sync.Mutex
	opts       []types.CreateOpts
	envs       map[string]map[string]string // of the user's command, by clone
	paused     []string
	terminated []string

	noGit     bool // the clones' working directory is not in a git repository
	snapshots int

	onCreate  func(ctx context.Context, name string) error
	command   func(ctx context.Context, name string) *types.ExecPipes
	patch     func(name string) (string, error) // what arrives, and how it ends
	onRemoved func(name string)
}

const wholePatch = "diff --git a/a b/a\n+x\n" + forkPatchEnd

func execResult(stdout io.Reader) *types.ExecPipes {
	return &types.ExecPipes{
		Stdout:          io.NopCloser(stdout),
		Stderr:          io.NopCloser(strings.NewReader("")),
		WaitContextFunc: func(context.Context) (int, error) { return 0, nil },
	}
}

func (f *forkFake) Create(ctx context.Context, o types.CreateOpts) (*types.Box, error) {
	f.mu.Lock()
	f.opts = append(f.opts, o)
	f.mu.Unlock()
	if f.onCreate != nil {
		if err := f.onCreate(ctx, o.Name); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	return &types.Box{Name: o.Name, SandboxID: "sx-" + o.Name, Profile: o.Profile, Runtime: o.Runtime, AuthToken: o.AuthToken, Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now}, nil
}

func (f *forkFake) Pause(_ context.Context, b *types.Box) (*types.Box, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = append(f.paused, b.Name)
	c := *b
	c.Status = types.StatusPaused
	return &c, nil
}

func (f *forkFake) Terminate(_ context.Context, b *types.Box) error {
	f.mu.Lock()
	f.terminated = append(f.terminated, b.Name)
	f.mu.Unlock()
	if f.onRemoved != nil {
		f.onRemoved(b.Name)
	}
	return nil
}

func (f *forkFake) ExecStream(ctx context.Context, b *types.Box, argv []string, o *types.ExecOpts) (*types.ExecPipes, error) {
	switch {
	case slices.Contains(argv, "modalbox-fork-prepare") && f.noGit:
		return execResult(strings.NewReader("workdir=/home/dev/workspace\ndone=1\n")), nil
	case slices.Contains(argv, "modalbox-fork-prepare"):
		return execResult(strings.NewReader("workdir=/home/dev/workspace/app\nbase=abc\ntree=def\ndone=1\n")), nil
	case slices.Contains(argv, "modalbox-fork-collect"):
		if argv[len(argv)-1] == "stat" {
			return execResult(strings.NewReader(" 1 file changed\n")), nil
		}
		text, end := wholePatch, error(nil)
		if f.patch != nil {
			text, end = f.patch(b.Name)
		}
		if end == nil {
			end = io.EOF
		}
		return execResult(io.MultiReader(strings.NewReader(text), errReader{end})), nil
	}
	f.mu.Lock()
	if f.envs == nil {
		f.envs = map[string]map[string]string{}
	}
	f.envs[b.Name] = o.Env
	f.mu.Unlock()
	if f.command != nil {
		return f.command(ctx, b.Name), nil
	}
	return execResult(strings.NewReader("")), nil
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func (f *forkFake) EnsureRunning(_ context.Context, b *types.Box) (*types.Box, error) { return b, nil }
func (f *forkFake) Snapshot(context.Context, *types.Box) (string, error) {
	f.snapshots++
	return "im-src", nil
}
func (f *forkFake) CheckAuth(context.Context) error { return nil }
func (f *forkFake) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	return types.StatusRunning, nil
}

func forkSource(name string) *types.Box {
	now := time.Now().UTC()
	return &types.Box{Name: name, SandboxID: "sx-src-" + name, Profile: types.ProfileDev, Runtime: types.RuntimeVM, AuthToken: "token-" + name, Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now}
}

func forkStore(t *testing.T, names ...string) types.Store {
	t.Helper()
	t.Setenv("MODALBOX_DIR", t.TempDir())
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, n := range names {
		if err := st.CreateBox(context.Background(), forkSource(n)); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func forkDeps(st types.Store, lc *forkFake, runID string) Deps {
	return Deps{
		Store: st, Lifecycle: lc, Live: &fanout.Live{},
		NewRunID:       func() (string, error) { return runID, nil },
		CollectBackoff: time.Millisecond,
	}
}

func forkOpts(count int, dir string) ForkOptions {
	return ForkOptions{Source: "dev1", Count: count, Parallel: count, After: fanout.AfterRm, CollectDir: dir, Command: []string{"work"}}
}

func TestForkNeverReplacesAPatch(t *testing.T) {
	for name, link := range map[string]func(string, string) error{
		"with links":    os.Link,
		"without links": func(string, string) error { return errors.New("not supported") },
	} {
		t.Run(name, func(t *testing.T) {
			orig := linkFile
			linkFile = link
			t.Cleanup(func() { linkFile = orig })
			st, dir := forkStore(t, "dev1"), t.TempDir()
			fork := func(runID, text string) (*forkFake, *ForkResult, error) {
				lc := &forkFake{patch: func(string) (string, error) { return text + forkPatchEnd, nil }}
				res, err := Fork(context.Background(), forkDeps(st, lc, runID), forkOpts(1, dir))
				return lc, res, err
			}
			read := func(runID string) string {
				data, err := os.ReadFile(filepath.Join(dir, runID, "dev1-f1.patch"))
				if err != nil {
					t.Error(err)
				}
				return string(data)
			}

			// --after rm frees the clone's name, so the next fork uses it again.
			for _, id := range []string{"r1", "r2"} {
				_, res, err := fork(id, "patch of "+id)
				if err != nil {
					t.Fatal(err)
				}
				if want := filepath.Join(dir, id); res.CollectDir != want || res.Clones[0].Patch != filepath.Join(want, "dev1-f1.patch") {
					t.Errorf("collected in %q: %q", res.CollectDir, res.Clones[0].Patch)
				}
			}
			if read("r1") != "patch of r1" || read("r2") != "patch of r2" {
				t.Errorf("patches = %q, %q", read("r1"), read("r2"))
			}

			// Even with the same run id the first patch stays, and so does the clone.
			lc, _, err := fork("r1", "another patch")
			if err == nil || !strings.Contains(err.Error(), "already exists") {
				t.Errorf("err = %v", err)
			}
			if read("r1") != "patch of r1" {
				t.Errorf("the earlier patch was replaced: %q", read("r1"))
			}
			if fmt.Sprint(lc.paused, lc.terminated) != "[dev1-f1] []" {
				t.Errorf("paused %v, terminated %v", lc.paused, lc.terminated)
			}
			if entries, _ := os.ReadDir(filepath.Join(dir, "r1")); len(entries) != 1 {
				t.Errorf("left behind: %v", entries)
			}
		})
	}
}

func TestForkIndexIsThePositionInThisFork(t *testing.T) {
	st, lc := forkStore(t, "dev1", "dev1-f1", "dev1-f3"), &forkFake{}
	res, err := Fork(context.Background(), forkDeps(st, lc, "r1"), forkOpts(3, ""))
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"dev1-f2", "dev1-f4", "dev1-f5"} {
		env := lc.envs[name]
		if env["MODALBOX_FORK_INDEX"] != fmt.Sprint(i+1) || env["MODALBOX_FORK_COUNT"] != "3" || env["MODALBOX_FORK_NAME"] != name {
			t.Errorf("%s: env = %v, want index %d of 3", name, env, i+1)
		}
		if c := res.Clones[i]; c.Name != name || c.Index != i+1 {
			t.Errorf("clone %d = %s with index %d", i, c.Name, c.Index)
		}
	}
}

func TestAllocateForkNames(t *testing.T) {
	ctx, st := context.Background(), forkStore(t, "dev1", "dev1-f1", "dev1-f3")
	if names, err := allocateForkNames(ctx, st, "dev1", 3); err != nil || fmt.Sprint(names) != "[dev1-f2 dev1-f4 dev1-f5]" {
		t.Errorf("names = %v, %v", names, err)
	}
	long := strings.Repeat("a", 60) // "-f1" makes 63 characters: allowed
	if names, err := allocateForkNames(ctx, st, long, 1); err != nil || len(names[0]) != 63 {
		t.Errorf("names = %v, %v", names, err)
	}
	if _, err := allocateForkNames(ctx, st, long, 10); err == nil || !strings.Contains(err.Error(), "63") {
		t.Errorf("%s-f10: err = %v", long, err)
	}
}

// Modal bills by the second: a clone must neither wait for the others to be
// created before it starts, nor for them to finish before it is removed.
func TestForkRemovesACloneWhileAnotherIsBeingCreated(t *testing.T) {
	removed := make(chan struct{})
	lc := &forkFake{
		onRemoved: func(name string) {
			if name == "dev1-f1" {
				close(removed)
			}
		},
		onCreate: func(_ context.Context, name string) error {
			if name == "dev1-f1" {
				return nil
			}
			select {
			case <-removed:
				return nil
			case <-time.After(10 * time.Second):
				return errors.New("dev1-f1 was not removed meanwhile")
			}
		},
	}
	res, err := Fork(context.Background(), forkDeps(forkStore(t, "dev1"), lc, "r1"), forkOpts(2, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.Clones {
		if c.Patch == "" || c.Status != fanout.StateRemoved {
			t.Errorf("%s: %s, patch %q", c.Name, c.Status, c.Patch)
		}
	}
}

// Live must know from the exit of the command on that the clone has the only
// copy, also while its output is still being read, until the patch is saved.
func TestForkHoldsAClonesChangesUntilTheyAreCopied(t *testing.T) {
	lc := &forkFake{}
	deps := forkDeps(forkStore(t, "dev1"), lc, "r1")
	held := func() bool { return deps.Live.Unsaved("dev1-f1") != nil }
	var before, afterExit, collecting, removing bool
	lc.command = func(_ context.Context, name string) *types.ExecPipes {
		before = held()
		r, w := io.Pipe()
		go func() {
			for end := time.Now().Add(5 * time.Second); !held() && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
			afterExit = held()
			_ = w.Close()
		}()
		return execResult(r)
	}
	lc.patch = func(string) (string, error) {
		collecting = held()
		return wholePatch, nil
	}
	lc.onRemoved = func(string) { removing = held() }
	if _, err := Fork(context.Background(), deps, forkOpts(1, t.TempDir())); err != nil {
		t.Fatal(err)
	}
	if before || !afterExit || !collecting || removing {
		t.Errorf("held before the exit %v, after it %v, while collecting %v, while removing %v", before, afterExit, collecting, removing)
	}
}

func TestForkKeepsACloneWhoseChangesWereNotCopied(t *testing.T) {
	reset := errors.New("stream reset")
	for name, patch := range map[string]func(cancel func()) (string, error){
		"cut":                    func(func()) (string, error) { return wholePatch[:20], nil },
		"cut before anything":    func(func()) (string, error) { return "", nil },
		"broken":                 func(func()) (string, error) { return wholePatch[:20], reset },
		"interrupted":            func(cancel func()) (string, error) { cancel(); return wholePatch[:20], reset },
		"interrupted at the end": func(cancel func()) (string, error) { cancel(); return wholePatch[:len(wholePatch)-1], nil },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			dir := t.TempDir()
			lc := &forkFake{patch: func(string) (string, error) { return patch(cancel) }}
			res, err := Fork(ctx, forkDeps(forkStore(t, "dev1"), lc, "r1"), forkOpts(1, dir))
			if fmt.Sprint(lc.paused, lc.terminated) != "[dev1-f1] []" {
				t.Errorf("paused %v, terminated %v", lc.paused, lc.terminated)
			}
			if err == nil || !strings.Contains(err.Error(), "dev1-f1: the output was not copied and exists only in this sandbox") {
				t.Errorf("err = %v", err)
			}
			if c := res.Clones[0]; c.Unsaved == nil || c.Patch != "" || res.OK {
				t.Errorf("clone = %+v, ok = %v", c, res.OK)
			}
			if entries, _ := os.ReadDir(filepath.Join(dir, "r1")); len(entries) != 0 {
				t.Errorf("an incomplete patch was saved: %v", entries)
			}
		})
	}
}

// Without a git repository there is no patch, so removing the clone would lose
// everything its command did.
func TestForkKeepsACloneWithoutAGitRepository(t *testing.T) {
	for after, want := range map[string]struct{ ended, status string }{
		fanout.AfterRm:    {"[dev1-f1] []", fanout.StatePaused},
		fanout.AfterPause: {"[dev1-f1] []", fanout.StatePaused},
		fanout.AfterKeep:  {"[] []", fanout.StateRunning},
	} {
		t.Run(after, func(t *testing.T) {
			lc := &forkFake{noGit: true}
			opts := forkOpts(1, t.TempDir())
			opts.After = after
			res, err := Fork(context.Background(), forkDeps(forkStore(t, "dev1"), lc, "r1"), opts)
			if got := fmt.Sprint(lc.paused, lc.terminated); got != want.ended {
				t.Errorf("paused and terminated: %s, want %s", got, want.ended)
			}
			c := res.Clones[0]
			if c.Status != want.status {
				t.Errorf("status = %s", c.Status)
			}
			if after != fanout.AfterRm { // what the user asked for, so no problem
				if err != nil || !strings.Contains(c.CollectNote, "not a git repository") {
					t.Errorf("err = %v, note = %q", err, c.CollectNote)
				}
				return
			}
			for _, part := range []string{"/home/dev/workspace is not a git repository", "the output was not copied and exists only in this sandbox", "paused"} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("error lacks %q: %v", part, err)
				}
			}
			if c.Unsaved == nil || !strings.Contains(c.Unsaved.CopyCommand, "/home/dev/workspace") {
				t.Errorf("unsaved = %+v", c.Unsaved)
			}
		})
	}
}

// An interrupt can come while the output of the finished command is still read.
func TestForkHoldsACloneWithoutGitFromTheExitOn(t *testing.T) {
	lc := &forkFake{noGit: true}
	deps := forkDeps(forkStore(t, "dev1"), lc, "r1")
	held := false
	lc.command = func(_ context.Context, name string) *types.ExecPipes {
		r, w := io.Pipe()
		go func() {
			for end := time.Now().Add(5 * time.Second); !held && time.Now().Before(end); time.Sleep(time.Millisecond) {
				held = deps.Live.Unsaved(name) != nil
			}
			_ = w.Close()
		}()
		return execResult(r)
	}
	_, _ = Fork(context.Background(), deps, forkOpts(1, t.TempDir()))
	if !held {
		t.Error("not held when the command had finished")
	}
}

// Without a command that ran there is nothing to lose.
func TestForkRemovesACloneWithoutGitWhoseCommandDidNotStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	lc := &forkFake{noGit: true, onCreate: func(context.Context, string) error { cancel(); return nil }}
	_, _ = Fork(ctx, forkDeps(forkStore(t, "dev1"), lc, "r1"), forkOpts(1, t.TempDir()))
	if fmt.Sprint(lc.paused, lc.terminated) != "[] [dev1-f1]" {
		t.Errorf("paused %v, terminated %v", lc.paused, lc.terminated)
	}
}

func TestForkChecksCollectDirectoryFirst(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	st, lc := forkStore(t, "dev1"), &forkFake{}
	_, err := Fork(context.Background(), forkDeps(st, lc, "r1"), forkOpts(1, filepath.Join(file, "out")))
	if err == nil || !strings.Contains(err.Error(), "create collect directory") {
		t.Errorf("err = %v", err)
	}
	if lc.snapshots != 0 || len(lc.opts) != 0 {
		t.Errorf("%d snapshots, %d clones", lc.snapshots, len(lc.opts))
	}
}

// failingSnapshot is a client whose snapshot of the source fails.
type failingSnapshot struct{ *forkFake }

func (failingSnapshot) Snapshot(context.Context, *types.Box) (string, error) {
	return "", errors.New("no snapshot")
}

func TestForkThatDoesNotStartLeavesNoCollectDirectory(t *testing.T) {
	deps, dir := forkDeps(forkStore(t, "dev1"), &forkFake{}, "r1"), t.TempDir()
	deps.Lifecycle = failingSnapshot{&forkFake{}}
	if _, err := Fork(context.Background(), deps, forkOpts(1, dir)); err == nil {
		t.Error("no error")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// savingFork saves a pause itself, as core.ModalClient does. By the time Pause
// returns, another process has woken the clone.
type savingFork struct {
	*forkFake
	st types.Store
}

func (l savingFork) PersistsTo(st types.Store) bool { return l.st == st }

func (l savingFork) Pause(ctx context.Context, b *types.Box) (*types.Box, error) {
	paused, err := l.forkFake.Pause(ctx, b)
	if err != nil {
		return nil, err
	}
	if err := l.st.UpdateBox(ctx, paused); err != nil {
		return nil, err
	}
	later, err := l.st.GetBox(ctx, b.Name)
	if err != nil {
		return nil, err
	}
	later.Status, later.SandboxID = types.StatusRunning, "sb-later"
	return paused, l.st.UpdateBox(ctx, later)
}

// The clone's new sandbox is billed, so its record must go on pointing at it.
func TestForkDoesNotWriteACloneAfterItsPause(t *testing.T) {
	st := forkStore(t, "dev1")
	deps := forkDeps(st, nil, "r1")
	deps.Lifecycle = savingFork{&forkFake{}, st}
	var closed []string
	deps.BeforeTeardown = func(_ context.Context, b *types.Box) { closed = append(closed, b.Name) }
	opts := forkOpts(1, t.TempDir())
	opts.After = fanout.AfterPause
	if _, err := Fork(context.Background(), deps, opts); err != nil {
		t.Fatal(err)
	}
	if b, err := st.GetBox(context.Background(), "dev1-f1"); err != nil || b.SandboxID != "sb-later" || b.Status != types.StatusRunning {
		t.Errorf("record = %+v, %v", b, err)
	}
	if fmt.Sprint(closed) != "[dev1-f1]" {
		t.Errorf("SSH connections closed for %v", closed)
	}
}

func TestForkReportsLostChanges(t *testing.T) {
	lc := &forkFake{patch: func(string) (string, error) { return "", nil }}
	deps := forkDeps(forkStore(t, "dev1"), lc, "r1")
	deps.Pause = func(context.Context, *types.Box) (*types.Box, error) { return nil, fanout.ErrAlreadyRemoved }
	res, err := Fork(context.Background(), deps, forkOpts(1, t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), "dev1-f1: the output is lost") {
		t.Errorf("err = %v", err)
	}
	if c := res.Clones[0]; c.LostOutput == nil || c.Status != fanout.StateRemoved {
		t.Errorf("clone = %+v", c)
	}
}

// A create that is cancelled may leave a sandbox that nobody knows about.
func TestForkLetsCreatesFinishAfterAnInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lc := &forkFake{onCreate: func(cctx context.Context, _ string) error {
		cancel()
		select {
		case <-cctx.Done():
			return cctx.Err()
		case <-time.After(100 * time.Millisecond):
			return nil
		}
	}}
	var progress bytes.Buffer
	deps := forkDeps(forkStore(t, "dev1"), lc, "r1")
	deps.ErrOut = &progress
	res, err := Fork(ctx, deps, forkOpts(1, t.TempDir()))
	if err == nil || !res.Interrupted || res.Clones[0].CreateError != "" || res.Clones[0].CommandError != fanout.ErrInterrupted {
		t.Errorf("err = %v, clone = %+v", err, res.Clones[0])
	}
	if fmt.Sprint(lc.terminated) != "[dev1-f1]" || len(lc.envs) != 0 {
		t.Errorf("terminated %v, commands run in %v", lc.terminated, lc.envs)
	}
}

// Older versions of modalbox opened port 3773 on every box.
func TestForkOpensOnlyPortsSomebodyAskedFor(t *testing.T) {
	src := forkSource("dev1")
	src.EncryptedPort, src.ExtraPorts = 3773, []int{3000, 8000}
	o := forkCreateOpts(src, types.CreateOpts{}, "dev1-f1")
	if o.EncryptedPort != 0 || fmt.Sprint(o.ExtraPorts) != "[3000 8000]" {
		t.Errorf("primary port %d, others %v", o.EncryptedPort, o.ExtraPorts)
	}
}

func TestForkOfABoxWithTheMaximumOfTags(t *testing.T) {
	source := map[string]string{}
	for i := range core.MaxUserTags {
		source[fmt.Sprintf("k%d", i)] = "v"
	}
	if _, err := core.NormalizeUserTags(forkTags(source, nil, "r1")); err != nil {
		t.Error(err)
	}
	if _, err := core.NormalizeUserTags(forkTags(source, map[string]string{"extra": "v"}, "r1")); err == nil {
		t.Error("17 caller tags were accepted")
	}
}
