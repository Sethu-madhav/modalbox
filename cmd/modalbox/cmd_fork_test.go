package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// forkFakeLifecycle is a types.LifecycleClient for fork tests. By default
// ExecStream runs argv on the local machine with "/home/dev/workspace"
// rewritten to a per-box directory, so the real wrapper, prepare, and collect
// scripts are exercised against real local git repositories.
type forkFakeLifecycle struct {
	mu sync.Mutex

	snapshotImage string
	snapshotCalls int

	createDelay time.Duration
	createErr   map[string]error
	createOpts  []types.CreateOpts
	inFlight    int
	maxInFlight int

	pauseErr   map[string]error
	paused     []string
	terminated []string

	// root holds one <root>/<box>/workspace directory per box; template (if
	// set) is copied into each clone's workspace at Create, standing in for
	// the snapshot contents.
	root     string
	template string

	execs  []forkFakeExec
	onExec func(box *types.Box, argv []string)
	// wrapPipes, when set, may replace the streams of an exec.
	wrapPipes func(box *types.Box, argv []string, p *types.ExecPipes)
}

func (f *forkFakeLifecycle) wrapped(box *types.Box, argv []string, p *types.ExecPipes, err error) (*types.ExecPipes, error) {
	f.mu.Lock()
	wrap := f.wrapPipes
	f.mu.Unlock()
	if err == nil && wrap != nil {
		wrap(box, argv, p)
	}
	return p, err
}

type forkFakeExec struct {
	box  string
	argv []string
	env  map[string]string
}

func newForkFakeLifecycle(t *testing.T) *forkFakeLifecycle {
	t.Helper()
	return &forkFakeLifecycle{snapshotImage: "im-fork-snap", root: t.TempDir()}
}

func (f *forkFakeLifecycle) workspace(name string) string {
	return filepath.Join(f.root, name, "workspace")
}

func (f *forkFakeLifecycle) Create(_ context.Context, opts types.CreateOpts) (*types.Box, error) {
	f.mu.Lock()
	f.createOpts = append(f.createOpts, opts)
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	err := f.createErr[opts.Name]
	f.mu.Unlock()

	if f.createDelay > 0 {
		time.Sleep(f.createDelay)
	}

	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}

	ws := f.workspace(opts.Name)
	if f.template != "" {
		if err := os.CopyFS(ws, os.DirFS(f.template)); err != nil {
			return nil, err
		}
	} else if err := os.MkdirAll(ws, 0o755); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	return &types.Box{
		Name:          opts.Name,
		SandboxID:     "sx-" + opts.Name,
		Profile:       opts.Profile,
		Runtime:       opts.Runtime,
		GPU:           opts.GPU,
		IdleSecs:      opts.IdleSecs,
		SessionSecs:   opts.SessionSecs,
		EncryptedPort: opts.EncryptedPort,
		ExtraPorts:    opts.ExtraPorts,
		AuthToken:     opts.AuthToken,
		Services:      opts.Services,
		Secrets:       opts.Secrets,
		Volumes:       opts.Volumes,
		RepoURL:       opts.RepoURL,
		Status:        types.StatusRunning,
		CreatedAt:     now,
		LastActiveAt:  now,
	}, nil
}

func (f *forkFakeLifecycle) EnsureRunning(_ context.Context, box *types.Box) (*types.Box, error) {
	return box, nil
}

func (f *forkFakeLifecycle) Pause(_ context.Context, box *types.Box) (*types.Box, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.pauseErr[box.Name]; err != nil {
		return nil, err
	}
	f.paused = append(f.paused, box.Name)
	cp := *box
	cp.Status = types.StatusPaused
	return &cp, nil
}

func (f *forkFakeLifecycle) Snapshot(_ context.Context, _ *types.Box) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshotCalls++
	return f.snapshotImage, nil
}

func (f *forkFakeLifecycle) Terminate(_ context.Context, box *types.Box) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated = append(f.terminated, box.Name)
	return nil
}

func (f *forkFakeLifecycle) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	return types.StatusRunning, nil
}
func (f *forkFakeLifecycle) TunnelURL(context.Context, *types.Box) (string, error) { return "", nil }
func (f *forkFakeLifecycle) CheckAuth(context.Context) error                       { return nil }

func (f *forkFakeLifecycle) ExecStream(ctx context.Context, box *types.Box, argv []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
	var env map[string]string
	if opts != nil {
		env = opts.Env
	}
	f.mu.Lock()
	f.execs = append(f.execs, forkFakeExec{box: box.Name, argv: append([]string(nil), argv...), env: env})
	hook := f.onExec
	f.mu.Unlock()
	if hook != nil {
		hook(box, argv)
	}

	ws := f.workspace(box.Name)
	local := make([]string, len(argv))
	for i, a := range argv {
		local[i] = strings.ReplaceAll(a, "/home/dev/workspace", ws)
	}
	p, err := localExecPipes(ctx, local, env)
	return f.wrapped(box, argv, p, err)
}

func (f *forkFakeLifecycle) commandExecs(marker string) []forkFakeExec {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []forkFakeExec
	for _, e := range f.execs {
		for _, a := range e.argv {
			if a == marker {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

// localExecPipes starts argv locally and adapts it to types.ExecPipes.
func localExecPipes(ctx context.Context, argv []string, env map[string]string) (*types.ExecPipes, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{outR, outW, errR, errW} {
			_ = f.Close()
		}
		return nil, err
	}
	_ = outW.Close()
	_ = errW.Close()

	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	return &types.ExecPipes{
		Stdout: outR,
		Stderr: errR,
		WaitContextFunc: func(wctx context.Context) (int, error) {
			select {
			case <-done:
			case <-wctx.Done():
				return -1, wctx.Err()
			}
			if ctx.Err() != nil {
				return -1, ctx.Err()
			}
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				return ee.ExitCode(), nil
			}
			if waitErr != nil {
				return -1, waitErr
			}
			return 0, nil
		},
	}, nil
}

// failingCreateStore fails CreateBox for one name.
type failingCreateStore struct {
	types.Store
	failName string
}

func (s *failingCreateStore) CreateBox(ctx context.Context, box *types.Box) error {
	if box.Name == s.failName {
		return errors.New("disk full")
	}
	return s.Store.CreateBox(ctx, box)
}

func newForkTestStore(t *testing.T, boxes ...*types.Box) *store.SQLiteStore {
	t.Helper()
	t.Setenv("MODALBOX_DIR", filepath.Join(t.TempDir(), "state"))
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, b := range boxes {
		if err := st.CreateBox(context.Background(), b); err != nil {
			t.Fatalf("CreateBox %s: %v", b.Name, err)
		}
	}
	return st
}

func forkSourceBox(name string) *types.Box {
	now := time.Now().UTC()
	return &types.Box{
		Name:          name,
		SandboxID:     "sx-" + name,
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		IdleSecs:      1200,
		SessionSecs:   7200,
		EncryptedPort: 3773,
		ExtraPorts:    []int{3000, 8000},
		AuthToken:     "source-token",
		Services:      []string{"t3"},
		Secrets:       []string{"gh-token"},
		Volumes:       []types.VolumeMount{{Name: "cache", MountPath: "/mnt/cache"}},
		Status:        types.StatusRunning,
		CreatedAt:     now,
		LastActiveAt:  now,
	}
}

type forkHarness struct {
	st     types.Store
	lc     *forkFakeLifecycle
	out    *bytes.Buffer
	errOut *bytes.Buffer
}

func (h *forkHarness) deps() forkDeps {
	return forkDeps{
		Store:     h.st,
		Lifecycle: h.lc,
		BaseOpts:  types.CreateOpts{AppName: "modalbox", SSHPubKey: "ssh-ed25519 AAAAtest user@mac"},
		Out:       h.out,
		ErrOut:    h.errOut,

		CollectBackoff: time.Millisecond,
	}
}

func newForkHarness(t *testing.T, src *types.Box) *forkHarness {
	t.Helper()
	return &forkHarness{
		st:     newForkTestStore(t, src),
		lc:     newForkFakeLifecycle(t),
		out:    &bytes.Buffer{},
		errOut: &bytes.Buffer{},
	}
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("/bin/bash not available")
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// Maintenance goes on in the background after a commit, and its lock file can
	// vanish while the repository is being copied.
	full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "maintenance.auto=false"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// makeRepoTemplate returns a workspace template containing webapp/ as a git
// repository with one commit.
func makeRepoTemplate(t *testing.T) string {
	t.Helper()
	tmpl := t.TempDir()
	repo := filepath.Join(tmpl, "webapp")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-q", "-m", "base")
	return tmpl
}

func TestForkCommandRegisteredWithFlags(t *testing.T) {
	sub, _, err := newRootCmd().Find([]string{"fork"})
	if err != nil || sub.Name() != "fork" {
		t.Fatalf("fork command not registered (err=%v)", err)
	}
	for _, flag := range []string{"count", "name", "parallel", "collect", "after", "timeout", "json"} {
		if sub.Flags().Lookup(flag) == nil {
			t.Errorf("fork missing --%s", flag)
		}
	}
	if sub.Flags().ShorthandLookup("n") == nil {
		t.Errorf("fork missing -n shorthand")
	}
}

func TestForkOptionsNormalize(t *testing.T) {
	cmd := []string{"true"}
	cases := []struct {
		name    string
		opts    forkOptions
		wantErr string
		after   string
	}{
		{name: "zero count", opts: forkOptions{Count: 0, Parallel: 1}, wantErr: "at least 1"},
		{name: "too many", opts: forkOptions{Count: forkMaxCount + 1, Parallel: 1}, wantErr: "billed"},
		{name: "max ok", opts: forkOptions{Count: forkMaxCount, Parallel: 1}, after: forkAfterKeep},
		{name: "zero parallel", opts: forkOptions{Count: 2, Parallel: 0}, wantErr: "--parallel"},
		{name: "bad after", opts: forkOptions{Count: 2, Parallel: 1, After: "nuke"}, wantErr: "--after"},
		{name: "collect needs command", opts: forkOptions{Count: 2, Parallel: 1, CollectDir: "out"}, wantErr: "--collect requires a command"},
		{name: "timeout needs command", opts: forkOptions{Count: 2, Parallel: 1, Timeout: time.Second}, wantErr: "--timeout requires a command"},
		{name: "timeout not whole seconds", opts: forkOptions{Count: 2, Parallel: 1, Command: cmd, Timeout: 1500 * time.Millisecond}, wantErr: "whole seconds (got 1.5s)"},
		{name: "default with command", opts: forkOptions{Count: 2, Parallel: 1, Command: cmd}, after: forkAfterPause},
		{name: "default without command", opts: forkOptions{Count: 2, Parallel: 1}, after: forkAfterKeep},
		{name: "explicit rm without command", opts: forkOptions{Count: 2, Parallel: 1, After: "RM"}, after: forkAfterRm},
		{name: "explicit keep with command", opts: forkOptions{Count: 2, Parallel: 1, After: "keep", Command: cmd}, after: forkAfterKeep},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.opts
			err := o.normalize()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("normalize() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalize() error = %v", err)
			}
			if o.After != tc.after {
				t.Errorf("After = %q, want %q", o.After, tc.after)
			}
		})
	}
}

func TestForkCmdArgValidationAndHubRejection(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "state")
	t.Setenv("HOME", tmpDir)
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "")

	run := func(args ...string) error {
		c := newRootCmd()
		var b bytes.Buffer
		c.SetOut(&b)
		c.SetErr(&b)
		c.SetArgs(args)
		return c.Execute()
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"fork"}, want: "exactly one source box"},
		{args: []string{"fork", "dev1", "echo", "hi"}, want: "after `--`"},
		{args: []string{"fork", "dev1", "-n", "17"}, want: "maximum of 16"},
		{args: []string{"fork", "dev1", "--collect", "out"}, want: "--collect requires a command"},
	} {
		if err := run(tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error = %v, want containing %q", tc.args, err, tc.want)
		}
	}

	t.Setenv("MODALBOX_HUB", "https://hub.example.ts.net")
	t.Setenv("MODALBOX_HUB_TOKEN", "tok")
	err := run("fork", "dev1", "-n", "2", "--", "echo", "hi")
	if err == nil || !strings.Contains(err.Error(), "needs local Modal credentials") || !strings.Contains(err.Error(), "hub") {
		t.Fatalf("hub mode error = %v, want local Modal credentials message", err)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "state.db")); !os.IsNotExist(statErr) {
		t.Errorf("fork in hub mode must not create a local state.db (stat err = %v)", statErr)
	}
}

func TestAllocateForkNamesSkipsExistingAndEnforcesLength(t *testing.T) {
	ctx := context.Background()
	existing := []*types.Box{forkSourceBox("dev1"), forkSourceBox("dev1-f1"), forkSourceBox("dev1-f3")}
	st := newForkTestStore(t, existing...)

	slots, err := allocateForkNames(ctx, st, "dev1", 3)
	if err != nil {
		t.Fatalf("allocateForkNames: %v", err)
	}
	got := make([]string, 0, len(slots))
	for _, s := range slots {
		got = append(got, fmt.Sprintf("%d:%s", s.index, s.name))
	}
	want := []string{"2:dev1-f2", "4:dev1-f4", "5:dev1-f5"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("slots = %v, want %v", got, want)
	}

	base60 := strings.Repeat("a", 60) // "-f1" makes 63 characters: allowed.
	if slots, err := allocateForkNames(ctx, st, base60, 1); err != nil || len(slots[0].name) != 63 {
		t.Fatalf("63-char clone name should be allowed: slots=%v err=%v", slots, err)
	}
	if _, err := allocateForkNames(ctx, st, base60, 10); err == nil || !strings.Contains(err.Error(), "63") {
		t.Fatalf("expected 63-char limit error for %s-f10, got %v", base60, err)
	}

	// runFork must fail before snapshotting or creating anything.
	h := newForkHarness(t, forkSourceBox("dev1"))
	err = runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 1, Parallel: 1, BaseName: strings.Repeat("b", 61)})
	if err == nil || !strings.Contains(err.Error(), "63") {
		t.Fatalf("runFork long base error = %v", err)
	}
	if h.lc.snapshotCalls != 0 || len(h.lc.createOpts) != 0 {
		t.Fatalf("nothing may be snapshotted/created on a name error (snapshots=%d creates=%d)", h.lc.snapshotCalls, len(h.lc.createOpts))
	}
}

func TestRunForkPlainInheritsSnapshotsOnceAndKeeps(t *testing.T) {
	ctx := context.Background()
	src := forkSourceBox("dev1")
	src.RepoURL = "https://github.com/acme/webapp.git"
	h := newForkHarness(t, src)

	if err := runFork(ctx, h.deps(), forkOptions{Source: "modalbox-dev1", Count: 3, Parallel: 4}); err != nil {
		t.Fatalf("runFork: %v\nstderr:\n%s", err, h.errOut.String())
	}

	if h.lc.snapshotCalls != 1 {
		t.Fatalf("snapshot calls = %d, want exactly 1 for 3 clones", h.lc.snapshotCalls)
	}
	if len(h.lc.createOpts) != 3 {
		t.Fatalf("create calls = %d, want 3", len(h.lc.createOpts))
	}
	tokens := map[string]bool{}
	for _, o := range h.lc.createOpts {
		if o.Image != "im-fork-snap" {
			t.Errorf("%s Image = %q, want snapshot image", o.Name, o.Image)
		}
		if o.Profile != src.Profile || o.Runtime != src.Runtime || o.GPU != src.GPU ||
			o.IdleSecs != src.IdleSecs || o.SessionSecs != src.SessionSecs {
			t.Errorf("%s machine fields not inherited: %+v", o.Name, o)
		}
		if fmt.Sprint(o.ExtraPorts) != fmt.Sprint(src.ExtraPorts) || fmt.Sprint(o.Services) != fmt.Sprint(src.Services) ||
			fmt.Sprint(o.Secrets) != fmt.Sprint(src.Secrets) || fmt.Sprint(o.Volumes) != fmt.Sprint(src.Volumes) {
			t.Errorf("%s ports/services/secrets/volumes not inherited: %+v", o.Name, o)
		}
		if o.RepoURL != src.RepoURL || !o.SkipRepoClone {
			t.Errorf("%s RepoURL=%q SkipRepoClone=%v, want repo kept as metadata without re-cloning", o.Name, o.RepoURL, o.SkipRepoClone)
		}
		if o.SSHPubKey != "ssh-ed25519 AAAAtest user@mac" {
			t.Errorf("%s SSHPubKey = %q", o.Name, o.SSHPubKey)
		}
		if o.AuthToken == "" || o.AuthToken == src.AuthToken || tokens[o.AuthToken] {
			t.Errorf("%s AuthToken %q must be fresh and distinct", o.Name, o.AuthToken)
		}
		tokens[o.AuthToken] = true
	}

	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("dev1-f%d", i)
		b, err := h.st.GetBox(ctx, name)
		if err != nil {
			t.Fatalf("clone %s not persisted: %v", name, err)
		}
		if b.Status != types.StatusRunning || b.RepoURL != src.RepoURL {
			t.Errorf("%s status=%s repo=%q, want running with repo metadata", name, b.Status, b.RepoURL)
		}
		evs, _ := h.st.ListEvents(ctx, name, 5)
		if len(evs) == 0 || evs[0].Event != types.EventCreated || !strings.Contains(evs[0].Detail, "forked from dev1 (snapshot im-fork-snap)") {
			t.Errorf("%s created event = %+v", name, evs)
		}
	}
	srcEvents, _ := h.st.ListEvents(ctx, "dev1", 5)
	if len(srcEvents) == 0 || srcEvents[0].Event != types.EventSnapshot {
		t.Errorf("expected snapshot event on source box, got %+v", srcEvents)
	}
	if len(h.lc.paused) != 0 || len(h.lc.terminated) != 0 {
		t.Errorf("plain fork defaults to keep: paused=%v terminated=%v", h.lc.paused, h.lc.terminated)
	}
	if len(h.lc.execs) != 0 {
		t.Errorf("plain fork must not exec anything, got %d execs", len(h.lc.execs))
	}
	if !strings.Contains(h.errOut.String(), "Plan: fork \"dev1\" into 3 clone(s)") || !strings.Contains(h.errOut.String(), "$0.25/hr") {
		t.Errorf("plan line missing or wrong rate:\n%s", h.errOut.String())
	}
	for _, want := range []string{"NAME", "SANDBOX", "STATUS", "EXIT", "DURATION", "PATCH", "dev1-f1", "sx-dev1-f3", "running"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, h.out.String())
		}
	}
}

func TestRunForkPausedSourceReusesStoredSnapshot(t *testing.T) {
	src := forkSourceBox("gpu1")
	src.Profile, src.Runtime, src.GPU, src.IdleSecs = types.ProfileGPU, types.RuntimeGVisor, "L4", 600
	src.SandboxID = "sb-gpu1"
	src.Status = types.StatusPaused
	src.SnapshotImageID = "im-stored-123"
	h := newForkHarness(t, src)

	if err := runFork(context.Background(), h.deps(), forkOptions{Source: "gpu1", Count: 2, Parallel: 2}); err != nil {
		t.Fatalf("runFork: %v", err)
	}
	if h.lc.snapshotCalls != 0 {
		t.Fatalf("paused box with stored snapshot must not be live-snapshotted (calls=%d)", h.lc.snapshotCalls)
	}
	for _, o := range h.lc.createOpts {
		if o.Image != "im-stored-123" || o.GPU != "L4" {
			t.Errorf("%s Image=%q GPU=%q", o.Name, o.Image, o.GPU)
		}
	}
	if !strings.Contains(h.errOut.String(), "$1.48/hr") {
		t.Errorf("plan should estimate 2x L4:\n%s", h.errOut.String())
	}
}

func TestRunForkPausedPersistentSourceTakesLiveSnapshot(t *testing.T) {
	// Native pause never refreshes SnapshotImageID on sx-* boxes, so a stored
	// image there may predate later work and must not be reused.
	src := forkSourceBox("dev1")
	src.Status = types.StatusPaused
	src.SnapshotImageID = "im-stale-from-earlier-snapshot"
	if got := storedSnapshotImage(src); got != "" {
		t.Fatalf("storedSnapshotImage(paused sx- box) = %q, want live snapshot", got)
	}
	h := newForkHarness(t, src)
	if err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 1, Parallel: 1}); err != nil {
		t.Fatalf("runFork: %v", err)
	}
	if h.lc.snapshotCalls != 1 || h.lc.createOpts[0].Image != "im-fork-snap" {
		t.Fatalf("snapshotCalls=%d image=%q, want one live snapshot", h.lc.snapshotCalls, h.lc.createOpts[0].Image)
	}
}

func TestRunForkBoundedParallelCreates(t *testing.T) {
	h := newForkHarness(t, forkSourceBox("dev1"))
	h.lc.createDelay = 30 * time.Millisecond
	if err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 8, Parallel: 3}); err != nil {
		t.Fatalf("runFork: %v", err)
	}
	if h.lc.maxInFlight > 3 {
		t.Fatalf("max concurrent creates = %d, exceeds --parallel 3", h.lc.maxInFlight)
	}
	if h.lc.maxInFlight < 2 {
		t.Fatalf("creates did not run concurrently (max in flight %d)", h.lc.maxInFlight)
	}
	if len(h.lc.createOpts) != 8 {
		t.Fatalf("creates = %d, want 8", len(h.lc.createOpts))
	}
}

func TestRunForkPartialCreateFailureKeepsOthers(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	h := newForkHarness(t, forkSourceBox("dev1"))
	h.lc.createErr = map[string]error{"dev1-f2": errors.New("modal quota exceeded")}

	err := runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 3, Parallel: 3, Command: []string{"true", "fork-marker"}})
	if err == nil || !strings.Contains(err.Error(), "dev1-f2: create failed") || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("runFork error = %v, want partial create failure", err)
	}
	for _, name := range []string{"dev1-f1", "dev1-f3"} {
		b, err := h.st.GetBox(ctx, name)
		if err != nil {
			t.Fatalf("%s should be kept: %v", name, err)
		}
		if b.Status != types.StatusPaused {
			t.Errorf("%s status = %s, want paused (default --after with a command)", name, b.Status)
		}
	}
	if _, err := h.st.GetBox(ctx, "dev1-f2"); !errors.Is(err, types.ErrBoxNotFound) {
		t.Errorf("failed clone must not be persisted, GetBox err = %v", err)
	}
	ran := map[string]bool{}
	for _, e := range h.lc.commandExecs("fork-marker") {
		ran[e.box] = true
	}
	if !ran["dev1-f1"] || !ran["dev1-f3"] || ran["dev1-f2"] {
		t.Errorf("command ran in %v, want f1 and f3 only", ran)
	}
	if !strings.Contains(h.out.String(), "create failed") {
		t.Errorf("summary should report the failed create:\n%s", h.out.String())
	}
}

func TestRunForkPersistFailureTerminatesSandbox(t *testing.T) {
	ctx := context.Background()
	h := newForkHarness(t, forkSourceBox("dev1"))
	h.st = &failingCreateStore{Store: h.st, failName: "dev1-f1"}

	err := runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 1})
	if err == nil || !strings.Contains(err.Error(), "dev1-f1: create failed") || !strings.Contains(err.Error(), "save box state") {
		t.Fatalf("runFork error = %v", err)
	}
	if fmt.Sprint(h.lc.terminated) != "[dev1-f1]" {
		t.Fatalf("terminated = %v, want the unpersisted sandbox terminated", h.lc.terminated)
	}
	if _, err := h.st.GetBox(ctx, "dev1-f2"); err != nil {
		t.Fatalf("dev1-f2 should still be created: %v", err)
	}
}

func TestRunForkCommandEnvArgvWorkdirAndPrefixes(t *testing.T) {
	requireGit(t)
	src := forkSourceBox("dev1")
	src.RepoURL = "https://github.com/acme/webapp.git"
	h := newForkHarness(t, src)
	h.lc.template = makeRepoTemplate(t)

	script := `printf '%s|%s|%s|%s|%s\n' "$MODALBOX_FORK_INDEX" "$MODALBOX_FORK_COUNT" "$MODALBOX_FORK_NAME" "$MODALBOX_FORK_SOURCE" "$(pwd)"
for a in "$@"; do printf '<%s>' "$a"; done
echo
echo "to-stderr" >&2
printf 'partial-no-newline'`
	command := []string{"/bin/sh", "-c", script, "sh", "a b", `c"d`, "it's", "$HOME", "--", "-p"}

	err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 2, After: "keep", Command: command})
	if err != nil {
		t.Fatalf("runFork: %v\nstderr:\n%s", err, h.errOut.String())
	}

	stdout, stderr := h.out.String(), h.errOut.String()
	for i := 1; i <= 2; i++ {
		name := fmt.Sprintf("dev1-f%d", i)
		envLine := regexp.MustCompile(regexp.QuoteMeta(fmt.Sprintf("[%s] %d|2|%s|dev1|", name, i, name)) + `.*/` + name + `/workspace/webapp\n`)
		if !envLine.MatchString(stdout) {
			t.Errorf("missing env/workdir line for %s:\n%s", name, stdout)
		}
		if want := fmt.Sprintf("[%s] <a b><c\"d><it's><$HOME><--><-p>\n", name); !strings.Contains(stdout, want) {
			t.Errorf("argv not preserved for %s, want %q in:\n%s", name, want, stdout)
		}
		if want := fmt.Sprintf("[%s] partial-no-newline\n", name); !strings.Contains(stdout, want) {
			t.Errorf("trailing partial line not flushed for %s:\n%s", name, stdout)
		}
		if want := fmt.Sprintf("[%s] to-stderr\n", name); !strings.Contains(stderr, want) || strings.Contains(stdout, want) {
			t.Errorf("stderr line for %s should go to stderr only", name)
		}
	}

	execs := h.lc.commandExecs(script)
	if len(execs) != 2 {
		t.Fatalf("command execs = %d, want 2", len(execs))
	}
	for _, e := range execs {
		tail := e.argv[len(e.argv)-len(command):]
		if fmt.Sprintf("%q", tail) != fmt.Sprintf("%q", command) {
			t.Errorf("remote argv tail = %q, want exact %q", tail, command)
		}
		// The prepare step reported the repo dir (rewritten to the local
		// stand-in for /home/dev/workspace by the fake).
		if wd := e.argv[len(e.argv)-len(command)-1]; !strings.HasSuffix(wd, "/"+e.box+"/workspace/webapp") {
			t.Errorf("workdir arg = %q, want the repo dir under the workspace", wd)
		}
		if !strings.Contains(strings.Join(e.argv[:3], " "), "sudo -E -u dev -H") {
			t.Errorf("command must be wrapped to run as dev: %q", e.argv[:3])
		}
		for _, k := range []string{"MODALBOX_FORK_INDEX", "MODALBOX_FORK_COUNT", "MODALBOX_FORK_NAME", "MODALBOX_FORK_SOURCE"} {
			if e.env[k] == "" {
				t.Errorf("%s missing env %s: %v", e.box, k, e.env)
			}
		}
	}
	for _, want := range []string{"0", "running"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("summary missing %q", want)
		}
	}
}

func TestRunForkWorkdirFallsBackToWorkspace(t *testing.T) {
	requireGit(t)
	for _, repo := range []string{"", "https://github.com/acme/missing.git"} {
		src := forkSourceBox("dev1")
		src.RepoURL = repo
		h := newForkHarness(t, src)
		err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 1, Parallel: 1, After: "keep", Command: []string{"/bin/sh", "-c", "pwd"}})
		if err != nil {
			t.Fatalf("repo=%q runFork: %v", repo, err)
		}
		if !regexp.MustCompile(`\[dev1-f1\] .*/dev1-f1/workspace\n`).MatchString(h.out.String()) {
			t.Errorf("repo=%q: expected workspace fallback workdir:\n%s", repo, h.out.String())
		}
	}
}

func TestRunForkExitCodeAggregation(t *testing.T) {
	requireGit(t)
	h := newForkHarness(t, forkSourceBox("dev1"))
	err := runFork(context.Background(), h.deps(), forkOptions{
		Source: "dev1", Count: 3, Parallel: 3, After: "keep",
		Command: []string{"/bin/sh", "-c", `exit $((MODALBOX_FORK_INDEX - 1))`},
	})
	if err == nil {
		t.Fatalf("expected non-nil error when some commands exit non-zero")
	}
	if !strings.Contains(err.Error(), "dev1-f2: exit 1") || !strings.Contains(err.Error(), "dev1-f3: exit 2") || strings.Contains(err.Error(), "dev1-f1") {
		t.Fatalf("error = %v, want exits for f2 and f3 only", err)
	}
	if !regexp.MustCompile(`dev1-f3\s+sx-dev1-f3\s+running\s+2\s`).MatchString(h.out.String()) {
		t.Errorf("summary should show exit 2 for dev1-f3:\n%s", h.out.String())
	}
}

func TestRunForkTimeout(t *testing.T) {
	requireGit(t)
	h := newForkHarness(t, forkSourceBox("dev1"))
	start := time.Now()
	err := runFork(context.Background(), h.deps(), forkOptions{
		Source: "dev1", Count: 1, Parallel: 1, Timeout: time.Second, Command: []string{"sleep", "20"},
	})
	if err == nil || !strings.Contains(err.Error(), "timed out after 1s") {
		t.Fatalf("error = %v, want timeout", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("timeout not enforced (took %s)", time.Since(start))
	}
	if fmt.Sprint(h.lc.paused) != "[dev1-f1]" {
		t.Errorf("paused = %v, want the timed-out clone paused", h.lc.paused)
	}
	if !regexp.MustCompile(`dev1-f1\s+sx-dev1-f1\s+paused\s+timeout`).MatchString(h.out.String()) {
		t.Errorf("summary should show timeout:\n%s", h.out.String())
	}
}

func TestRunForkCollectWritesPatches(t *testing.T) {
	requireGit(t)
	src := forkSourceBox("dev1")
	src.RepoURL = "git@github.com:acme/webapp.git"
	h := newForkHarness(t, src)
	h.lc.template = makeRepoTemplate(t)
	collectDir := filepath.Join(t.TempDir(), "forks")

	// f1: uncommitted edit + untracked file + ignored file; f2: a commit and
	// a binary file; f3: no changes.
	script := `case "$MODALBOX_FORK_INDEX" in
1) echo two >> a.txt; echo new > new.txt; echo noise > ignored.log ;;
2) echo committed >> a.txt; printf 'bin\000ary' > blob.bin
   git -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false commit -qam work
   git -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false add blob.bin ;;
esac`
	err := runFork(context.Background(), h.deps(), forkOptions{
		Source: "dev1", Count: 3, Parallel: 3, CollectDir: collectDir, Command: []string{"/bin/sh", "-c", script},
	})
	if err != nil {
		t.Fatalf("runFork: %v\nstderr:\n%s", err, h.errOut.String())
	}

	p1 := filepath.Join(collectDir, "dev1-f1.patch")
	p2 := filepath.Join(collectDir, "dev1-f2.patch")
	for _, p := range []string{p1, p2} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("patch %s missing: %v", p, err)
		}
		if fi.Mode().Perm() != 0o644 {
			t.Errorf("%s mode = %v, want 0644", p, fi.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(collectDir, "dev1-f3.patch")); !os.IsNotExist(err) {
		t.Errorf("empty patch must not be written for dev1-f3 (stat err = %v)", err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(collectDir, ".*tmp"))
	if len(leftovers) != 0 {
		t.Errorf("temporary patch files left behind: %v", leftovers)
	}

	patch1, _ := os.ReadFile(p1)
	for _, want := range []string{"a/a.txt", "+two", "b/new.txt", "+new"} {
		if !strings.Contains(string(patch1), want) {
			t.Errorf("patch1 missing %q:\n%s", want, patch1)
		}
	}
	if strings.Contains(string(patch1), "ignored.log") {
		t.Errorf("patch1 must not include ignored files:\n%s", patch1)
	}
	patch2, _ := os.ReadFile(p2)
	if !strings.Contains(string(patch2), "+committed") || !strings.Contains(string(patch2), "GIT binary patch") {
		t.Errorf("patch2 must include the committed change and the binary file:\n%s", patch2)
	}

	// Patches apply cleanly to the original snapshot state.
	for _, p := range []string{p1, p2} {
		fresh := filepath.Join(t.TempDir(), "ws")
		if err := os.CopyFS(fresh, os.DirFS(h.lc.template)); err != nil {
			t.Fatal(err)
		}
		runGit(t, filepath.Join(fresh, "webapp"), "apply", "--check", p)
	}

	// Collection used a throwaway index: new.txt is still untracked in the clone.
	status := runGit(t, filepath.Join(h.lc.workspace("dev1-f1"), "webapp"), "status", "--porcelain")
	if !strings.Contains(status, "?? new.txt") {
		t.Errorf("clone index was modified by --collect; status:\n%s", status)
	}

	stdout := h.out.String()
	for _, want := range []string{"dev1-f1.patch  2 files changed", "dev1-f2.patch  2 files changed", "dev1-f3  no changes", "(no changes)"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("summary missing %q:\n%s", want, stdout)
		}
	}
	if fmt.Sprint(sortedCopy(h.lc.paused)) != "[dev1-f1 dev1-f2 dev1-f3]" {
		t.Errorf("paused = %v, want all clones paused by default", h.lc.paused)
	}
}

// A source box with uncommitted work is the common case for a fork. The patch
// must hold only what the command did, so it applies on top of the source box
// as it was, instead of repeating (and conflicting with) that earlier work.
func TestRunForkCollectExcludesSourceUncommittedChanges(t *testing.T) {
	requireGit(t)
	// The scripts run with this process's environment, so their temporary files
	// go here and not where other test runs have theirs.
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	src := forkSourceBox("dev1")
	src.RepoURL = "git@github.com:acme/webapp.git"
	h := newForkHarness(t, src)
	h.lc.template = makeRepoTemplate(t)
	repo := filepath.Join(h.lc.template, "webapp")
	// Work in progress already in the source box when it is forked.
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\nwip-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "wip.txt"), []byte("wip-untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	collectDir := filepath.Join(t.TempDir(), "forks")

	// f1 edits a tracked file and adds a file; f2 changes nothing.
	script := `case "$MODALBOX_FORK_INDEX" in
1) echo agent-edit >> a.txt; echo agent-new > agent.txt ;;
esac`
	err := runFork(context.Background(), h.deps(), forkOptions{
		Source: "dev1", Count: 2, Parallel: 2, CollectDir: collectDir, Command: []string{"/bin/sh", "-c", script},
	})
	if err != nil {
		t.Fatalf("runFork: %v\nstderr:\n%s", err, h.errOut.String())
	}

	p1 := filepath.Join(collectDir, "dev1-f1.patch")
	patch1, err := os.ReadFile(p1)
	if err != nil {
		t.Fatalf("patch for dev1-f1 missing: %v\nstderr:\n%s", err, h.errOut.String())
	}
	for _, want := range []string{"+agent-edit", "b/agent.txt", "+agent-new"} {
		if !strings.Contains(string(patch1), want) {
			t.Errorf("patch1 missing %q:\n%s", want, patch1)
		}
	}
	for _, unwanted := range []string{"+wip-edit", "wip.txt", "wip-untracked"} {
		if strings.Contains(string(patch1), unwanted) {
			t.Errorf("patch1 must not repeat the source box's own uncommitted change %q:\n%s", unwanted, patch1)
		}
	}

	// A clone whose command changed nothing gets no patch, even though its
	// work tree differs from HEAD.
	if _, err := os.Stat(filepath.Join(collectDir, "dev1-f2.patch")); !os.IsNotExist(err) {
		t.Errorf("dev1-f2 changed nothing and must not get a patch (stat err = %v)", err)
	}

	// The patch applies on top of the source box exactly as it was forked.
	fresh := filepath.Join(t.TempDir(), "ws")
	if err := os.CopyFS(fresh, os.DirFS(h.lc.template)); err != nil {
		t.Fatal(err)
	}
	runGit(t, filepath.Join(fresh, "webapp"), "apply", "--check", p1)

	// Recording the starting tree left the clone's index alone: the source's
	// untracked file is still untracked.
	status := runGit(t, filepath.Join(h.lc.workspace("dev1-f2"), "webapp"), "status", "--porcelain")
	if !strings.Contains(status, "?? wip.txt") || !strings.Contains(status, " M a.txt") {
		t.Errorf("clone index was modified while recording the starting tree; status:\n%s", status)
	}
	leftovers, _ := filepath.Glob(filepath.Join(tmpDir, "modalbox-fork-index.*"))
	if len(leftovers) != 0 {
		t.Errorf("temporary index files left behind: %v", leftovers)
	}
}

func TestRunForkCollectSkipsNonGitWorkdir(t *testing.T) {
	requireGit(t)
	h := newForkHarness(t, forkSourceBox("dev1"))
	collectDir := filepath.Join(t.TempDir(), "forks")
	err := runFork(context.Background(), h.deps(), forkOptions{
		Source: "dev1", Count: 1, Parallel: 1, CollectDir: collectDir, Command: []string{"/bin/sh", "-c", "echo hi > file.txt"},
	})
	if err != nil {
		t.Fatalf("non-git workdir must not fail the fork: %v", err)
	}
	if entries, _ := os.ReadDir(collectDir); len(entries) != 0 {
		t.Errorf("no patch expected for a non-git workdir, got %v", entries)
	}
	if !strings.Contains(h.errOut.String(), "is not a git repository; skipping --collect") || !strings.Contains(h.out.String(), "not a git repository") {
		t.Errorf("expected a clear non-git note:\nstderr:\n%s\nstdout:\n%s", h.errOut.String(), h.out.String())
	}
}

func TestRunForkAfterModes(t *testing.T) {
	ctx := context.Background()

	t.Run("pause", func(t *testing.T) {
		h := newForkHarness(t, forkSourceBox("dev1"))
		if err := runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 2, After: "pause"}); err != nil {
			t.Fatalf("runFork: %v", err)
		}
		for _, name := range []string{"dev1-f1", "dev1-f2"} {
			b, _ := h.st.GetBox(ctx, name)
			if b == nil || b.Status != types.StatusPaused {
				t.Errorf("%s not paused in store: %+v", name, b)
			}
			evs, _ := h.st.ListEvents(ctx, name, 1)
			if len(evs) == 0 || evs[0].Event != types.EventPaused {
				t.Errorf("%s missing paused event: %+v", name, evs)
			}
		}
	})

	t.Run("keep", func(t *testing.T) {
		h := newForkHarness(t, forkSourceBox("dev1"))
		if err := runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 2, After: "keep"}); err != nil {
			t.Fatalf("runFork: %v", err)
		}
		if len(h.lc.paused)+len(h.lc.terminated) != 0 {
			t.Errorf("keep must not pause/terminate: paused=%v terminated=%v", h.lc.paused, h.lc.terminated)
		}
	})

	t.Run("rm", func(t *testing.T) {
		h := newForkHarness(t, forkSourceBox("dev1"))
		if err := runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 2, After: "rm"}); err != nil {
			t.Fatalf("runFork: %v", err)
		}
		if fmt.Sprint(sortedCopy(h.lc.terminated)) != "[dev1-f1 dev1-f2]" {
			t.Errorf("terminated = %v", h.lc.terminated)
		}
		for _, name := range []string{"dev1-f1", "dev1-f2"} {
			if _, err := h.st.GetBox(ctx, name); !errors.Is(err, types.ErrBoxNotFound) {
				t.Errorf("%s should be deleted from the store, err = %v", name, err)
			}
		}
		if !strings.Contains(h.out.String(), "removed") {
			t.Errorf("summary should report removed:\n%s", h.out.String())
		}
	})

	t.Run("pause failure is non-zero and lists leftovers", func(t *testing.T) {
		h := newForkHarness(t, forkSourceBox("dev1"))
		h.lc.pauseErr = map[string]error{"dev1-f2": errors.New("modal 500")}
		err := runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 2, After: "pause"})
		if err == nil || !strings.Contains(err.Error(), "dev1-f2: --after pause failed") {
			t.Fatalf("error = %v", err)
		}
		if !strings.Contains(h.errOut.String(), "modalbox rm dev1-f2") {
			t.Errorf("expected removal hint:\n%s", h.errOut.String())
		}
	})
}

func TestRunForkInterruptStillAppliesAfter(t *testing.T) {
	requireGit(t)
	h := newForkHarness(t, forkSourceBox("dev1"))
	h.lc.pauseErr = map[string]error{"dev1-f2": errors.New("modal 500")}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	started := 0
	h.lc.onExec = func(_ *types.Box, argv []string) {
		if argv[len(argv)-1] != "30" {
			return
		}
		mu.Lock()
		started++
		if started == 2 {
			time.AfterFunc(100*time.Millisecond, cancel)
		}
		mu.Unlock()
	}

	done := make(chan error, 1)
	go func() {
		done <- runFork(ctx, h.deps(), forkOptions{Source: "dev1", Count: 2, Parallel: 2, Command: []string{"sleep", "30"}})
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("runFork did not stop waiting after interrupt")
	}
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("error = %v, want interrupted", err)
	}
	if fmt.Sprint(h.lc.paused) != "[dev1-f1]" {
		t.Errorf("paused = %v, want --after pause applied after the interrupt", h.lc.paused)
	}
	b, _ := h.st.GetBox(context.Background(), "dev1-f1")
	if b == nil || b.Status != types.StatusPaused {
		t.Errorf("dev1-f1 should be paused in the store: %+v", b)
	}
	stderr := h.errOut.String()
	if !strings.Contains(stderr, "Interrupted") || !strings.Contains(stderr, "may still be running") || !strings.Contains(stderr, "modalbox rm dev1-f2") {
		t.Errorf("interrupt report missing:\n%s", stderr)
	}
	if !strings.Contains(h.out.String(), "interrupted") {
		t.Errorf("summary should mark interrupted commands:\n%s", h.out.String())
	}
}

func TestRunForkJSONOutputIsPure(t *testing.T) {
	requireGit(t)
	h := newForkHarness(t, forkSourceBox("dev1"))
	err := runFork(context.Background(), h.deps(), forkOptions{
		Source: "dev1", Count: 2, Parallel: 2, JSON: true, Command: []string{"echo", "hello from fork"},
	})
	if err != nil {
		t.Fatalf("runFork: %v", err)
	}
	if !json.Valid(h.out.Bytes()) {
		t.Fatalf("stdout is not valid JSON:\n%s", h.out.String())
	}
	var res struct {
		Source          string `json:"source"`
		SnapshotImageID string `json:"snapshot_image_id"`
		After           string `json:"after"`
		OK              bool   `json:"ok"`
		Clones          []struct {
			Name      string `json:"name"`
			SandboxID string `json:"sandbox_id"`
			Status    string `json:"status"`
			ExitCode  *int   `json:"exit_code"`
		} `json:"clones"`
	}
	if err := json.Unmarshal(h.out.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.Source != "dev1" || res.SnapshotImageID != "im-fork-snap" || res.After != "pause" || !res.OK || len(res.Clones) != 2 {
		t.Fatalf("unexpected JSON result: %+v", res)
	}
	for _, c := range res.Clones {
		if c.ExitCode == nil || *c.ExitCode != 0 || c.Status != "paused" || c.SandboxID == "" {
			t.Errorf("clone result = %+v", c)
		}
	}
	if !strings.Contains(h.errOut.String(), "[dev1-f1] hello from fork") {
		t.Errorf("live output should go to stderr in --json mode:\n%s", h.errOut.String())
	}
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// The fanout refactor moved clone state into an embedded struct; the JSON a
// script reads must keep the same keys in the same order.
func TestRunForkJSONKeyOrderUnchanged(t *testing.T) {
	requireGit(t)
	h := newForkHarness(t, forkSourceBox("dev1"))
	if err := runFork(context.Background(), h.deps(), forkOptions{
		Source: "dev1", Count: 1, Parallel: 1, JSON: true, After: "keep", Command: []string{"true"},
	}); err != nil {
		t.Fatalf("runFork: %v", err)
	}
	out := h.out.String()
	clones := out[strings.Index(out, `"clones"`):]
	last := -1
	for _, key := range []string{`"index"`, `"name"`, `"sandbox_id"`, `"status"`, `"workdir"`, `"exit_code"`, `"duration_ms"`} {
		i := strings.Index(clones, key)
		if i < 0 || i < last {
			t.Fatalf("key %s missing or out of order in:\n%s", key, clones)
		}
		last = i
	}
	for _, unwanted := range []string{`"Member"`, `"Opts"`, `"Box"`} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("internal field %s leaked into JSON:\n%s", unwanted, out)
		}
	}
}
