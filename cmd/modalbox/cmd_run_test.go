package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// runFakeLifecycle reuses the fork fake for Create/Pause/Terminate/Snapshot
// and runs every exec on this machine with "/home/dev" rewritten to a
// per-sandbox directory, stdin included, so the real wrapper, prepare,
// upload, and collect scripts (and tar) run for real.
type runFakeLifecycle struct {
	*forkFakeLifecycle

	// execErr, when it returns non-nil, makes ExecStream fail to start.
	execErr func(box *types.Box, argv []string) error
}

func newRunFakeLifecycle(t *testing.T) *runFakeLifecycle {
	t.Helper()
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("/bin/bash not available")
	}
	for _, tool := range []string{"tar", "find"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	return &runFakeLifecycle{forkFakeLifecycle: newForkFakeLifecycle(t)}
}

func (f *runFakeLifecycle) home(name string) string { return filepath.Join(f.root, name, "home") }

func (f *runFakeLifecycle) ExecStream(ctx context.Context, box *types.Box, argv []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
	env := map[string]string{"COPYFILE_DISABLE": "1"} // no AppleDouble files from macOS tar
	if opts != nil {
		for k, v := range opts.Env {
			env[k] = v
		}
	}
	f.mu.Lock()
	f.execs = append(f.execs, forkFakeExec{box: box.Name, argv: append([]string(nil), argv...), env: env})
	hook, failHook := f.onExec, f.execErr
	f.mu.Unlock()
	if hook != nil {
		hook(box, argv)
	}
	if failHook != nil {
		if err := failHook(box, argv); err != nil {
			return nil, err
		}
	}

	home := f.home(box.Name)
	if err := os.MkdirAll(filepath.Join(home, "workspace"), 0o755); err != nil {
		return nil, err
	}
	local := make([]string, len(argv))
	for i, a := range argv {
		local[i] = strings.ReplaceAll(a, "/home/dev", home)
	}
	for k, v := range env {
		env[k] = strings.ReplaceAll(v, "/home/dev", home)
	}

	cmd := exec.CommandContext(ctx, local[0], local[1:]...)
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pipes, err := startLocal(ctx, cmd)
	if err != nil {
		return nil, err
	}
	pipes.Stdin = stdin
	return pipes, nil
}

// startLocal starts cmd with stdout/stderr pipes adapted to types.ExecPipes.
func startLocal(ctx context.Context, cmd *exec.Cmd) (*types.ExecPipes, error) {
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

type runHarness struct {
	st     types.Store
	lc     *runFakeLifecycle
	out    *bytes.Buffer
	errOut *bytes.Buffer
	remove func(ctx context.Context, b *types.Box, errOut io.Writer) error
}

func newRunHarness(t *testing.T, boxes ...*types.Box) *runHarness {
	t.Helper()
	return &runHarness{
		st:     newForkTestStore(t, boxes...),
		lc:     newRunFakeLifecycle(t),
		out:    &bytes.Buffer{},
		errOut: &bytes.Buffer{},
	}
}

func (h *runHarness) deps() runDeps {
	return runDeps{
		Store:          h.st,
		Lifecycle:      h.lc,
		BaseOpts:       types.CreateOpts{AppName: "modalbox", SSHPubKey: "ssh-ed25519 AAAAtest user@mac"},
		Out:            h.out,
		ErrOut:         h.errOut,
		Remove:         h.remove,
		NewRunID:       func() (string, error) { return "abc123", nil },
		InterruptGrace: 5 * time.Second,
	}
}

func (h *runHarness) requireNoBoxesLeft(t *testing.T) {
	t.Helper()
	boxes, err := h.st.ListBoxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range boxes {
		if strings.HasPrefix(b.Name, "run-") {
			t.Errorf("box %s left in local state (status %s)", b.Name, b.Status)
		}
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(data)
}

func TestRunCommandRegisteredWithFlags(t *testing.T) {
	sub, _, err := newRootCmd().Find([]string{"run"})
	if err != nil || sub.Name() != "run" {
		t.Fatalf("run command not registered (err=%v)", err)
	}
	for _, flag := range []string{"count", "name", "from", "image", "profile", "gpu", "idle", "secret", "volume", "env-file", "port",
		"parallel", "items", "item", "retries", "input", "collect", "output", "workdir", "after", "timeout", "max-runtime", "json"} {
		if sub.Flags().Lookup(flag) == nil {
			t.Errorf("run missing --%s", flag)
		}
	}
	if sub.Flags().ShorthandLookup("n") == nil {
		t.Errorf("run missing -n")
	}
	if !strings.Contains(sub.Flags().Lookup("idle").Usage, "UNVERIFIED") {
		t.Errorf("--idle help must say the exec/idle interaction is unverified")
	}
	if !strings.Contains(sub.Flags().Lookup("input").Usage, "Volume") {
		t.Errorf("--input help must point large inputs at a Modal Volume")
	}
	if got := sub.Flags().Lookup("after").DefValue; got != "rm" {
		t.Errorf("--after default = %q, want rm", got)
	}
}

func TestRunOptionsNormalize(t *testing.T) {
	dir := t.TempDir()
	itemsFile := filepath.Join(dir, "items.txt")
	if err := os.WriteFile(itemsFile, []byte("# frames\nf1\n\n  f2  \n#f3\nf4\r\nf5\nf6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, []byte("# nothing\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := []string{"true"}
	base := func() runOptions { return runOptions{Parallel: 4, Command: cmd} }

	cases := []struct {
		name    string
		mut     func(o *runOptions)
		wantErr string
		check   func(t *testing.T, o runOptions)
	}{
		{name: "no command", mut: func(o *runOptions) { o.Command = nil }, wantErr: "needs a command"},
		{name: "default command seam", mut: func(o *runOptions) { o.Command = nil; o.DefaultCommand = []string{"recipe"} },
			check: func(t *testing.T, o runOptions) {
				if fmt.Sprint(o.Command) != "[recipe]" {
					t.Errorf("Command = %v", o.Command)
				}
			}},
		{name: "defaults", check: func(t *testing.T, o runOptions) {
			if o.After != "rm" || o.Count != 1 || o.MaxRuntime != time.Hour || o.Profile != "dev" || o.OutputPath != "/home/dev/outputs" ||
				o.Workdir != "/home/dev/workspace" || o.BaseName != "run" || o.mode() != runModePerSandbox {
				t.Errorf("defaults = %+v", o)
			}
		}},
		{name: "gpu implies profile", mut: func(o *runOptions) { o.GPU = "L4" }, check: func(t *testing.T, o runOptions) {
			if o.Profile != "gpu" {
				t.Errorf("Profile = %q", o.Profile)
			}
		}},
		{name: "bad after", mut: func(o *runOptions) { o.After = "nuke" }, wantErr: "--after"},
		{name: "too many", mut: func(o *runOptions) { o.Count = runMaxCount + 1 }, wantErr: "maximum of 16"},
		{name: "retries need items", mut: func(o *runOptions) { o.Retries = 1 }, wantErr: "--retries needs work items"},
		{name: "timeout beyond lifetime", mut: func(o *runOptions) { o.Timeout = 2 * time.Hour }, wantErr: "longer than --max-runtime"},
		{name: "lifetime too long", mut: func(o *runOptions) { o.MaxRuntime = 25 * time.Hour }, wantErr: "--max-runtime"},
		{name: "lifetime too short", mut: func(o *runOptions) { o.MaxRuntime = time.Second }, wantErr: "--max-runtime"},
		{name: "from and image", mut: func(o *runOptions) { o.From = "base"; o.Image = "ubuntu" }, wantErr: "cannot combine"},
		{name: "items file default workers", mut: func(o *runOptions) { o.ItemsFile = itemsFile }, check: func(t *testing.T, o runOptions) {
			if fmt.Sprint(o.items) != "[f1 f2 f4 f5 f6]" || o.Count != runDefaultItemWorkers || o.mode() != runModeItems {
				t.Errorf("items=%q count=%d", o.items, o.Count)
			}
		}},
		{name: "items and item flags", mut: func(o *runOptions) { o.ItemsFile = itemsFile; o.Items = []string{"x y"}; o.Count = 9 }, check: func(t *testing.T, o runOptions) {
			if len(o.items) != 6 || o.items[5] != "x y" || o.Count != 6 || o.countNote == "" {
				t.Errorf("items=%q count=%d note=%q", o.items, o.Count, o.countNote)
			}
		}},
		{name: "few items", mut: func(o *runOptions) { o.Items = []string{"a", "b"} }, check: func(t *testing.T, o runOptions) {
			if o.Count != 2 {
				t.Errorf("Count = %d, want one worker per item", o.Count)
			}
		}},
		{name: "empty items file", mut: func(o *runOptions) { o.ItemsFile = empty }, wantErr: "has no items"},
		{name: "blank item", mut: func(o *runOptions) { o.Items = []string{" "} }, wantErr: "--item"},
		{name: "output is home", mut: func(o *runOptions) { o.OutputPath = "/home/dev" }, wantErr: "directory of its own"},
		{name: "output is root", mut: func(o *runOptions) { o.OutputPath = "/" }, wantErr: "directory of its own"},
		{name: "output relative", mut: func(o *runOptions) { o.OutputPath = "out" }, wantErr: "absolute"},
		{name: "output contains workdir", mut: func(o *runOptions) { o.OutputPath = "/srv/app"; o.Workdir = "/srv/app/src" }, wantErr: "contains the work directory"},
		{name: "output on volume", mut: func(o *runOptions) { o.Volumes = []string{"cache:/cache"}; o.OutputPath = "/cache/out" }, wantErr: "Modal Volume"},
		{name: "output above volume", mut: func(o *runOptions) { o.Volumes = []string{"cache:/home/dev/outputs/cache"} }, wantErr: "Modal Volume"},
		{name: "input into output", mut: func(o *runOptions) { o.Inputs = []string{dir + ":/home/dev/outputs/in"} }, wantErr: "would land in --output"},
		{name: "long base name", mut: func(o *runOptions) { o.BaseName = strings.Repeat("b", 57) }, wantErr: "longer than 63"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := base()
			if tc.mut != nil {
				tc.mut(&o)
			}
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
			if tc.check != nil {
				tc.check(t, o)
			}
		})
	}
}

func TestParseRunInput(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "scene.blend")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	in, err := parseRunInput(file)
	if err != nil || in.Remote != "/home/dev/inputs/scene.blend" || in.isDir {
		t.Fatalf("file default = %+v, %v", in, err)
	}
	in, err = parseRunInput(dir + ":/data/assets/")
	if err != nil || in.Remote != "/data/assets" || !in.isDir || in.Local != dir {
		t.Fatalf("dir:remote = %+v, %v", in, err)
	}
	// A ':' not followed by an absolute path is part of the local name (C:\data on Windows).
	if _, err := parseRunInput(`C:\definitely\missing`); err == nil || !strings.Contains(err.Error(), `C:\definitely\missing`) {
		t.Fatalf("windows-style path should be treated as local: %v", err)
	}
	if _, err := parseRunInput(filepath.Join(dir, "missing") + ":/x"); err == nil {
		t.Fatal("missing local input must fail")
	}
}

func TestRunCmdArgValidationAndHubRejection(t *testing.T) {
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
		{args: []string{"run"}, want: "needs a command"},
		{args: []string{"run", "echo", "hi"}, want: "after `--`"},
		{args: []string{"run", "box", "--", "echo"}, want: "no arguments before `--`"},
		{args: []string{"run", "-n", "17", "--", "true"}, want: "maximum of 16"},
		{args: []string{"run", "--retries", "2", "--", "true"}, want: "--retries needs work items"},
	} {
		if err := run(tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error = %v, want containing %q", tc.args, err, tc.want)
		}
	}

	t.Setenv("MODALBOX_HUB", "https://hub.example.ts.net")
	t.Setenv("MODALBOX_HUB_TOKEN", "tok")
	if err := run("run", "--", "true"); err == nil || !strings.Contains(err.Error(), "needs local Modal credentials") {
		t.Fatalf("hub mode error = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "state.db")); !os.IsNotExist(statErr) {
		t.Errorf("run in hub mode must not create a local state.db (stat err = %v)", statErr)
	}
}

func TestRunPerSandboxEnvCollectAndRemove(t *testing.T) {
	ctx := context.Background()
	h := newRunHarness(t)
	collect := filepath.Join(t.TempDir(), "renders")
	script := `printf '%s|%s|%s|%s|%s\n' "$MODALBOX_RUN_INDEX" "$MODALBOX_RUN_COUNT" "$MODALBOX_RUN_NAME" "$MODALBOX_RUN_ID" "$(pwd)"
for a in "$@"; do printf '<%s>' "$a"; done; echo
mkdir -p "$MODALBOX_OUTPUT/frames"
echo "frame from $MODALBOX_RUN_INDEX" > "$MODALBOX_OUTPUT/frames/f.txt"
echo "to-stderr" >&2`
	command := []string{"/bin/sh", "-c", script, "sh", "a b", "{}", "$HOME"}

	// Stale output from the snapshot must not be collected.
	h.lc.onExec = func(box *types.Box, argv []string) {
		if strings.Contains(strings.Join(argv, " "), "modalbox-run-prepare") {
			_ = os.MkdirAll(filepath.Join(h.lc.home(box.Name), "outputs"), 0o755)
			_ = os.WriteFile(filepath.Join(h.lc.home(box.Name), "outputs", "stale.txt"), []byte("old"), 0o644)
		}
	}

	err := runRun(ctx, h.deps(), runOptions{Count: 3, Parallel: 2, CollectDir: collect, Command: command, After: "rm"})
	if err != nil {
		t.Fatalf("runRun: %v\nstderr:\n%s", err, h.errOut.String())
	}

	stdout := h.out.String()
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("run-abc123-%d", i)
		if !regexp.MustCompile(regexp.QuoteMeta(fmt.Sprintf("[%s] %d|3|%s|abc123|", name, i, name)) + `.*/` + name + `/home/workspace\n`).MatchString(stdout) {
			t.Errorf("env/workdir line for %s missing:\n%s", name, stdout)
		}
		if !strings.Contains(stdout, fmt.Sprintf("[%s] <a b><{}><$HOME>\n", name)) {
			t.Errorf("argv must pass through unchanged (no {} substitution without items):\n%s", stdout)
		}
		got := readFile(t, filepath.Join(collect, "abc123", name, "frames", "f.txt"))
		if got != fmt.Sprintf("frame from %d\n", i) {
			t.Errorf("%s collected %q", name, got)
		}
		if _, err := os.Stat(filepath.Join(collect, "abc123", name, "stale.txt")); !os.IsNotExist(err) {
			t.Errorf("%s: stale output from before the run was collected", name)
		}
	}
	if !strings.Contains(h.errOut.String(), "[run-abc123-1] to-stderr") || strings.Contains(stdout, "to-stderr") {
		t.Errorf("stderr lines must go to stderr only")
	}
	if len(h.lc.createOpts) != 3 {
		t.Fatalf("creates = %d", len(h.lc.createOpts))
	}
	for _, o := range h.lc.createOpts {
		if o.SessionSecs != 3600 || o.Profile != types.ProfileDev || o.Image != "" || o.SSHPubKey == "" || o.AuthToken == "" {
			t.Errorf("create opts for %s: session=%d profile=%s image=%q", o.Name, o.SessionSecs, o.Profile, o.Image)
		}
	}
	if fmt.Sprint(sortedCopy(h.lc.terminated)) != "[run-abc123-0 run-abc123-1 run-abc123-2]" {
		t.Errorf("terminated = %v, want every sandbox removed", h.lc.terminated)
	}
	h.requireNoBoxesLeft(t)
	evs, _ := h.st.ListEvents(ctx, "run-abc123-0", 5)
	if len(evs) < 2 || evs[0].Event != types.EventRemoved || !strings.Contains(evs[len(evs)-1].Detail, "run abc123") || !strings.Contains(evs[len(evs)-1].Detail, "max-runtime=1h0m0s") {
		t.Errorf("events = %+v", evs)
	}
	for _, want := range []string{"Run abc123: 3 sandboxes", "NAME", "OUTPUT", "removed", filepath.Join(collect, "abc123")} {
		if !strings.Contains(stdout, want) {
			t.Errorf("summary missing %q:\n%s", want, stdout)
		}
	}
}

func TestRunItemsQueueRetriesAndCollect(t *testing.T) {
	ctx := context.Background()
	h := newRunHarness(t)
	shared := t.TempDir() // plain local dir, visible to every fake sandbox
	collect := filepath.Join(t.TempDir(), "out")
	itemsFile := filepath.Join(t.TempDir(), "items.txt")
	if err := os.WriteFile(itemsFile, []byte("# work\nimg one.png\nimg-2.png\nbad\nimg-4.png\nflaky\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `sleep 0.2
printf '%s|%s|%s\n' "$MODALBOX_ITEM_INDEX" "$MODALBOX_ITEM" "$1" > "$MODALBOX_OUTPUT/result.txt"
case "$MODALBOX_ITEM" in
  bad) exit 3 ;;
  flaky) if mkdir "` + shared + `/flaky-once" 2>/dev/null; then exit 1; fi ;;
esac`
	err := runRun(ctx, h.deps(), runOptions{
		Count: 2, Parallel: 2, ItemsFile: itemsFile, Retries: 1, CollectDir: collect,
		Command: []string{"/bin/sh", "-c", script, "sh", "item={}"},
	})
	if err == nil || !strings.Contains(err.Error(), `item #2 "bad": exit 3 after 2 attempts`) {
		t.Fatalf("runRun error = %v, want the always-failing item reported\nstderr:\n%s", err, h.errOut.String())
	}
	if strings.Contains(err.Error(), "flaky") || strings.Contains(err.Error(), "img") {
		t.Fatalf("only the bad item should be a problem: %v", err)
	}

	root := filepath.Join(collect, "abc123")
	want := map[string]string{
		"item-0-img_one.png": "0|img one.png|item=img one.png\n",
		"item-1-img-2.png":   "1|img-2.png|item=img-2.png\n",
		"item-2-bad":         "2|bad|item=bad\n",
		"item-3-img-4.png":   "3|img-4.png|item=img-4.png\n",
		"item-4-flaky":       "4|flaky|item=flaky\n",
	}
	for dir, content := range want {
		if got := readFile(t, filepath.Join(root, dir, "result.txt")); got != content {
			t.Errorf("%s/result.txt = %q, want %q", dir, got, content)
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != len(want) {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("collect root has %v, want exactly one directory per item", names)
	}

	// The flaky item failed once and was retried on the other worker.
	stderr := h.errOut.String()
	failedOn := regexp.MustCompile(`\[(run-abc123-\d) #4\] failed \(exit 1\).*re-queued`).FindStringSubmatch(stderr)
	doneOn := regexp.MustCompile(`\[(run-abc123-\d) #4\] done`).FindStringSubmatch(stderr)
	if failedOn == nil || doneOn == nil || failedOn[1] == doneOn[1] {
		t.Errorf("flaky item should fail on one worker and succeed on the other (failed=%v done=%v):\n%s", failedOn, doneOn, stderr)
	}
	if fmt.Sprint(sortedCopy(h.lc.terminated)) != "[run-abc123-0 run-abc123-1]" {
		t.Errorf("terminated = %v", h.lc.terminated)
	}
	h.requireNoBoxesLeft(t)
	stdout := h.out.String()
	for _, want := range []string{"#", "ITEM", "TRIES", "img one.png", "failed", "done"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("summary missing %q:\n%s", want, stdout)
		}
	}
	if testing.Verbose() {
		t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}

func TestRunInputsCopiedIntoEverySandbox(t *testing.T) {
	h := newRunHarness(t)
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "scene", "tex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "scene", "tex", "wood.png"), []byte("png-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(src, "settings.json")
	if err := os.WriteFile(cfgFile, []byte(`{"samples":64}`), 0o644); err != nil {
		t.Fatal(err)
	}
	collect := filepath.Join(t.TempDir(), "c")
	script := `cat /home/dev/inputs/scene/tex/wood.png /home/dev/job/config.json > "$MODALBOX_OUTPUT/seen.txt"`
	err := runRun(context.Background(), h.deps(), runOptions{
		Count: 2, Parallel: 2, CollectDir: collect,
		Inputs:  []string{filepath.Join(src, "scene"), cfgFile + ":/home/dev/job/config.json"},
		Command: []string{"/bin/sh", "-c", script},
	})
	if err != nil {
		t.Fatalf("runRun: %v\nstderr:\n%s", err, h.errOut.String())
	}
	for i := 0; i < 2; i++ {
		got := readFile(t, filepath.Join(collect, "abc123", fmt.Sprintf("run-abc123-%d", i), "seen.txt"))
		if got != `png-bytes{"samples":64}` {
			t.Errorf("sandbox %d saw %q", i, got)
		}
	}
	if !strings.Contains(h.errOut.String(), "copied "+filepath.Join(src, "scene")+" to /home/dev/inputs/scene: 1 file(s)") {
		t.Errorf("missing copy progress:\n%s", h.errOut.String())
	}
}

func TestRunTeardownOnFailureTimeoutAndPartialCreate(t *testing.T) {
	ctx := context.Background()
	h := newRunHarness(t)
	h.lc.createErr = map[string]error{"run-abc123-3": errors.New("modal quota exceeded")}
	script := `case "$MODALBOX_RUN_INDEX" in 0) exit 0 ;; 1) exit 7 ;; 2) sleep 30 ;; esac`
	start := time.Now()
	err := runRun(ctx, h.deps(), runOptions{Count: 4, Parallel: 4, Timeout: 500 * time.Millisecond, Command: []string{"/bin/sh", "-c", script}})
	if err == nil {
		t.Fatal("expected failure")
	}
	if time.Since(start) > 15*time.Second {
		t.Fatalf("timeout not enforced")
	}
	for _, want := range []string{"run-abc123-1: exit 7", "run-abc123-2: timed out after 500ms", "run-abc123-3: create failed (modal quota exceeded)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "run-abc123-0") {
		t.Errorf("the successful sandbox is not a problem: %v", err)
	}
	if fmt.Sprint(sortedCopy(h.lc.terminated)) != "[run-abc123-0 run-abc123-1 run-abc123-2]" {
		t.Errorf("terminated = %v, want every created sandbox removed whatever happened", h.lc.terminated)
	}
	h.requireNoBoxesLeft(t)
	if strings.Contains(h.errOut.String(), "may still be running") {
		t.Errorf("nothing should be left running:\n%s", h.errOut.String())
	}
	if !regexp.MustCompile(`run-abc123-2\s+sx-run-abc123-2\s+removed\s+timeout`).MatchString(h.out.String()) {
		t.Errorf("summary should show the timeout:\n%s", h.out.String())
	}
}

func TestRunInterruptRemovesEverything(t *testing.T) {
	h := newRunHarness(t)
	h.lc.createDelay = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	started := 0
	h.lc.onExec = func(_ *types.Box, argv []string) {
		if argv[len(argv)-1] != "30" {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		started++
		if started == 2 {
			// Two commands running, two more creates in flight, one queued.
			time.AfterFunc(100*time.Millisecond, cancel)
		}
	}
	done := make(chan error, 1)
	go func() {
		done <- runRun(ctx, h.deps(), runOptions{Count: 5, Parallel: 2, Command: []string{"sleep", "30"}})
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("runRun did not stop after the interrupt")
	}
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("error = %v, want interrupted", err)
	}
	h.lc.mu.Lock()
	created := len(h.lc.createOpts)
	terminated := len(h.lc.terminated)
	h.lc.mu.Unlock()
	if created < 3 || terminated != created-countCreateFailures(h) {
		t.Errorf("created %d, terminated %d: every sandbox that exists must be removed", created, terminated)
	}
	h.requireNoBoxesLeft(t)
	stderr := h.errOut.String()
	if !strings.Contains(stderr, "Interrupted") || strings.Contains(stderr, "may still be running") || strings.Contains(stderr, "mid-flight") {
		t.Errorf("interrupt report:\n%s", stderr)
	}
	if testing.Verbose() {
		t.Logf("stdout:\n%s\nstderr:\n%s", h.out.String(), stderr)
	}
}

func countCreateFailures(h *runHarness) int { return len(h.lc.createErr) }

func TestRunAfterKeepAndRmFailurePrintCleanupCommands(t *testing.T) {
	t.Run("keep", func(t *testing.T) {
		h := newRunHarness(t)
		if err := runRun(context.Background(), h.deps(), runOptions{Count: 2, Parallel: 2, After: "keep", Command: []string{"true"}}); err != nil {
			t.Fatalf("runRun: %v", err)
		}
		for _, name := range []string{"run-abc123-0", "run-abc123-1"} {
			if b, err := h.st.GetBox(context.Background(), name); err != nil || b.Status != types.StatusRunning {
				t.Errorf("%s should be kept running: %v %v", name, b, err)
			}
			if !strings.Contains(h.errOut.String(), "modalbox rm --force "+name) {
				t.Errorf("missing cleanup command for %s:\n%s", name, h.errOut.String())
			}
		}
	})
	t.Run("rm failure", func(t *testing.T) {
		h := newRunHarness(t)
		h.remove = func(ctx context.Context, b *types.Box, errOut io.Writer) error {
			if b.Name == "run-abc123-1" {
				return errors.New("modal 500")
			}
			return removeLocalBox(ctx, b, h.st, h.lc, false, errOut)
		}
		err := runRun(context.Background(), h.deps(), runOptions{Count: 2, Parallel: 2, Command: []string{"true"}})
		if err == nil || !strings.Contains(err.Error(), "run-abc123-1: --after rm failed (modal 500)") {
			t.Fatalf("error = %v", err)
		}
		if !strings.Contains(h.errOut.String(), "modalbox rm --force run-abc123-1") || strings.Contains(h.errOut.String(), "rm --force run-abc123-0") {
			t.Errorf("cleanup commands:\n%s", h.errOut.String())
		}
		if _, err := h.st.GetBox(context.Background(), "run-abc123-1"); err != nil {
			t.Errorf("a sandbox that could not be removed must stay in local state: %v", err)
		}
	})
}

func TestRunJSONOutputIsPure(t *testing.T) {
	h := newRunHarness(t)
	err := runRun(context.Background(), h.deps(), runOptions{
		Count: 2, Parallel: 2, JSON: true, Items: []string{"a", "b", "c"},
		Tags: map[string]string{"recipe": "test"}, Command: []string{"echo", "hello {}"},
	})
	if err != nil {
		t.Fatalf("runRun: %v", err)
	}
	var res struct {
		RunID          string            `json:"run_id"`
		Mode           string            `json:"mode"`
		MaxRuntimeSecs int               `json:"max_runtime_secs"`
		Tags           map[string]string `json:"tags"`
		OK             bool              `json:"ok"`
		Sandboxes      []struct {
			Name      string `json:"name"`
			SandboxID string `json:"sandbox_id"`
			Status    string `json:"status"`
			ItemsDone int    `json:"items_done"`
		} `json:"sandboxes"`
		Items []struct {
			Index    int    `json:"index"`
			Item     string `json:"item"`
			Status   string `json:"status"`
			Attempts []struct {
				Sandbox  string `json:"sandbox"`
				ExitCode *int   `json:"exit_code"`
			} `json:"attempts"`
		} `json:"items"`
	}
	if err := json.Unmarshal(h.out.Bytes(), &res); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, h.out.String())
	}
	if res.RunID != "abc123" || res.Mode != "items" || !res.OK || res.MaxRuntimeSecs != 3600 || res.Tags["recipe"] != "test" || len(res.Sandboxes) != 2 || len(res.Items) != 3 {
		t.Fatalf("result = %+v", res)
	}
	done := 0
	for _, s := range res.Sandboxes {
		if !strings.Contains(s.Name, res.RunID) || s.Status != "removed" || s.SandboxID == "" {
			t.Errorf("sandbox = %+v", s)
		}
		done += s.ItemsDone
	}
	if done != 3 {
		t.Errorf("items done = %d", done)
	}
	for _, it := range res.Items {
		if it.Status != "done" || len(it.Attempts) != 1 || it.Attempts[0].ExitCode == nil || *it.Attempts[0].ExitCode != 0 {
			t.Errorf("item = %+v", it)
		}
	}
	if !regexp.MustCompile(`\[run-abc123-\d #1\] hello b`).MatchString(h.errOut.String()) {
		t.Errorf("live output should go to stderr with {} replaced:\n%s", h.errOut.String())
	}
}

func TestRunFromSourcesAndGPUDefaults(t *testing.T) {
	ctx := context.Background()
	src := forkSourceBox("ml")
	h := newRunHarness(t, src)
	if err := h.st.CreateSnapshot(ctx, &types.Snapshot{ID: "render-base", ImageID: "im-render-base", BoxName: "ml", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	err := runRun(ctx, h.deps(), runOptions{Count: 2, Parallel: 2, From: "render-base", GPU: "l4", MaxRuntime: 90 * time.Minute, Command: []string{"true"}})
	if err != nil {
		t.Fatalf("runRun: %v", err)
	}
	if h.lc.snapshotCalls != 0 {
		t.Errorf("a saved snapshot must not be re-snapshotted")
	}
	for _, o := range h.lc.createOpts {
		if o.Image != "im-render-base" || o.Profile != types.ProfileGPU || o.GPU != "L4" || o.IdleSecs != types.DefaultGPUIdleSecs || o.SessionSecs != 5400 {
			t.Errorf("create opts = image=%q profile=%s gpu=%q idle=%d session=%d", o.Image, o.Profile, o.GPU, o.IdleSecs, o.SessionSecs)
		}
	}
	if !strings.Contains(h.errOut.String(), "idle timeout") || !strings.Contains(h.errOut.String(), "unverified") {
		t.Errorf("gpu runs must warn about the unverified idle behaviour:\n%s", h.errOut.String())
	}

	// --from a running box: one live snapshot for all sandboxes.
	h.lc.createOpts = nil
	if err := runRun(ctx, h.deps(), runOptions{Count: 3, Parallel: 3, From: "ml", Command: []string{"true"}}); err != nil {
		t.Fatalf("runRun --from box: %v", err)
	}
	if h.lc.snapshotCalls != 1 {
		t.Errorf("snapshot calls = %d, want 1", h.lc.snapshotCalls)
	}
	for _, o := range h.lc.createOpts {
		if o.Image != "im-fork-snap" {
			t.Errorf("Image = %q", o.Image)
		}
	}
	if _, err := h.st.GetBox(ctx, "ml"); err != nil {
		t.Errorf("source box must be untouched: %v", err)
	}
}

func TestRunCollectSkipsEscapingLinks(t *testing.T) {
	h := newRunHarness(t)
	collect := filepath.Join(t.TempDir(), "c")
	script := `cd "$MODALBOX_OUTPUT" && echo ok > f.txt && ln -s /etc/passwd abs-link && ln -s ../../../../escape up-link && ln -s f.txt good-link`
	err := runRun(context.Background(), h.deps(), runOptions{Count: 1, Parallel: 1, CollectDir: collect, Command: []string{"/bin/sh", "-c", script}})
	if err != nil {
		t.Fatalf("runRun: %v\nstderr:\n%s", err, h.errOut.String())
	}
	dir := filepath.Join(collect, "abc123", "run-abc123-0")
	if readFile(t, filepath.Join(dir, "f.txt")) != "ok\n" {
		t.Fatal("regular file not collected")
	}
	for _, name := range []string{"abs-link", "up-link"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("escaping link %s was extracted", name)
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "good-link")); err != nil || target != "f.txt" {
		t.Errorf("safe link = %q %v", target, err)
	}
	if !strings.Contains(h.errOut.String(), "skipped 2 unsafe or special entries") {
		t.Errorf("skipped links should be reported:\n%s", h.errOut.String())
	}
}

func TestRunRetiresBrokenSandboxAndHandsItemsBack(t *testing.T) {
	h := newRunHarness(t)
	// run-abc123-0 dies right after its first item command: every later exec
	// on it (the next output clean-up, the health probe) fails to start.
	var mu sync.Mutex
	dead := false
	h.lc.execErr = func(box *types.Box, argv []string) error {
		if box.Name != "run-abc123-0" {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		if dead {
			return errors.New("sandbox sb-dead has terminated")
		}
		if strings.Contains(strings.Join(argv, " "), "item-marker") {
			dead = true
		}
		return nil
	}
	err := runRun(context.Background(), h.deps(), runOptions{
		Count: 2, Parallel: 2, Items: []string{"a", "b", "c", "d"},
		Command: []string{"/bin/sh", "-c", "sleep 0.1; echo item-marker {}"},
	})
	if err == nil || !strings.Contains(err.Error(), "run-abc123-0: stopped taking items") {
		t.Fatalf("error = %v, want the broken sandbox reported", err)
	}
	if strings.Contains(err.Error(), "item #") {
		t.Fatalf("every item should still have been done by the healthy sandbox: %v\nstderr:\n%s", err, h.errOut.String())
	}
	if !strings.Contains(h.errOut.String(), "stops taking items") {
		t.Errorf("missing retire message:\n%s", h.errOut.String())
	}
	for _, it := range []string{"a", "b", "c", "d"} {
		if !strings.Contains(h.out.String(), "item-marker "+it) {
			t.Errorf("item %s never ran:\n%s", it, h.out.String())
		}
	}
	h.requireNoBoxesLeft(t)
	if testing.Verbose() {
		t.Logf("stdout:\n%s\nstderr:\n%s", h.out.String(), h.errOut.String())
	}
}

func TestRunItemLabel(t *testing.T) {
	for _, tc := range []struct {
		value string
		width int
		want  string
	}{
		{"frame_0001.exr", 3, "item-007-frame_0001.exr"},
		{"../../etc/passwd", 1, "item-7-etc_passwd"},
		{"https://example.com/a b?c=d", 2, "item-07-https_example.com_a_b_c_d"},
		{"///", 1, "item-7"},
		{strings.Repeat("x", 100), 1, "item-7-" + strings.Repeat("x", 40)},
	} {
		if got := runItemLabel(&fanout.Item{Index: 7, Value: tc.value}, tc.width); got != tc.want {
			t.Errorf("runItemLabel(%q) = %q, want %q", tc.value, got, tc.want)
		}
	}
}
