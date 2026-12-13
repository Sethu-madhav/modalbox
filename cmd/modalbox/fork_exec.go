package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	forkPrepareTimeout = 2 * time.Minute
	forkCollectTimeout = 10 * time.Minute
	// forkOutputDrainGrace is how long to keep reading a command's output after
	// it exits (background children can hold the streams open forever).
	forkOutputDrainGrace = 10 * time.Second
	// forkMaxLineBytes bounds the per-stream line buffer; longer lines are
	// emitted in chunks.
	forkMaxLineBytes = 64 * 1024

	forkErrInterrupted = "interrupted"
)

// forkDevOuterScript runs as whatever user Modal execs as (root in the
// modalbox image) and re-execs the inner script as the dev user, the same way
// core's cloneRepoExec does. Positional args: $1 inner script, $2 workdir,
// $3... argv. argv is passed through "$@" untouched: never joined or re-split.
const forkDevOuterScript = `set -eu
inner="$1"
shift
if [ "$(id -u)" = "0" ] && id -u dev >/dev/null 2>&1; then
  if command -v sudo >/dev/null 2>&1; then
    exec sudo -E -u dev -H -- /bin/bash -c "$inner" modalbox-fork "$@"
  fi
  exec su -s /bin/bash -c "$inner" -- dev modalbox-fork "$@"
fi
exec /bin/bash -c "$inner" modalbox-fork "$@"`

// forkDevInnerScript runs as dev: same PATH and env file as an SSH login
// (see /etc/profile.d/modalbox.sh in the image), cd to $1, exec $2....
const forkDevInnerScript = `export PATH="/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH:-/usr/bin:/bin}"
if [ -f /home/dev/.modalbox_env ]; then . /home/dev/.modalbox_env; fi
cd -- "$1" || { echo "modalbox fork: cannot change directory to $1" >&2; exit 127; }
shift
exec "$@"`

// forkPrepareScript picks the working directory ($1 if it is a directory,
// else $2) and, if it is inside a git work tree, records the base commit (the
// empty tree for a repository without commits). When $3 is "tree" it also
// records the work tree exactly as it is right now, uncommitted and untracked
// files included, as a tree object, so a later collect can diff against the
// state the command started from rather than against HEAD. That step stages
// into a throwaway index and is best effort: without a tree line the caller
// falls back to the base commit.
const forkPrepareScript = `d="$2"
if [ -n "$1" ] && [ -d "$1" ]; then d="$1"; fi
printf 'workdir=%s\n' "$d"
if git -C "$d" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  if ! base="$(git -C "$d" rev-parse --verify --quiet 'HEAD^{commit}' 2>/dev/null)"; then
    base="$(git -C "$d" hash-object -t tree /dev/null)"
  fi
  printf 'base=%s\n' "$base"
  if [ "${3:-}" = "tree" ] && cd -- "$d"; then
    real_index="$(git rev-parse --git-path index)"
    if tmp_index="$(mktemp "${TMPDIR:-/tmp}/modalbox-fork-index.XXXXXX")"; then
      trap 'rm -f "$tmp_index"' EXIT
      if [ -f "$real_index" ]; then cp "$real_index" "$tmp_index"; else rm -f "$tmp_index"; fi
      if tree="$(GIT_INDEX_FILE="$tmp_index" git add -A >/dev/null 2>&1 && GIT_INDEX_FILE="$tmp_index" git write-tree 2>/dev/null)" && [ -n "$tree" ]; then
        printf 'tree=%s\n' "$tree"
      fi
    fi
  fi
fi`

// forkCollectScript prints everything that changed relative to base $1 (a
// commit or tree: committed, staged, unstaged, and untracked-but-not-ignored
// files) as a binary-safe patch, or a --shortstat line when $2 is "stat". It
// stages into a throwaway index so the clone's real index is left untouched.
const forkCollectScript = `set -eu
base="$1"
mode="$2"
real_index="$(git rev-parse --git-path index)"
tmp_index="$(mktemp "${TMPDIR:-/tmp}/modalbox-fork-index.XXXXXX")"
trap 'rm -f "$tmp_index"' EXIT
if [ -f "$real_index" ]; then cp "$real_index" "$tmp_index"; else rm -f "$tmp_index"; fi
export GIT_INDEX_FILE="$tmp_index"
git add -A
if [ "$mode" = "stat" ]; then
  git diff --cached --no-color --no-ext-diff --no-textconv --no-relative --shortstat "$base" --
else
  git diff --cached --no-color --no-ext-diff --no-textconv --no-relative --src-prefix=a/ --dst-prefix=b/ --binary "$base" --
fi`

// forkDevArgv wraps argv so it runs as dev in workdir with the box env loaded.
func forkDevArgv(workdir string, argv []string) []string {
	out := make([]string, 0, 6+len(argv))
	out = append(out, "/bin/bash", "-c", forkDevOuterScript, "modalbox-fork", forkDevInnerScript, workdir)
	return append(out, argv...)
}

// forkConsole serializes all local output so lines from concurrent clones and
// progress messages never interleave mid-line.
type forkConsole struct {
	mu     sync.Mutex
	out    io.Writer // summary destination (stdout)
	errOut io.Writer // progress (stderr)
	live   io.Writer // live command stdout (stdout, or stderr with --json)
}

func (c *forkConsole) progressf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.WriteString(c.errOut, line)
}

// errWriter returns a stderr writer that holds the console lock per Write.
func (c *forkConsole) errWriter() io.Writer { return &lockedWriter{mu: &c.mu, w: c.errOut} }

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// prefixLineWriter emits each complete line written to it as one
// "<prefix><line>\n" write under the console lock. Close flushes a trailing
// partial line and drops anything written afterwards.
type prefixLineWriter struct {
	mu     *sync.Mutex
	dst    io.Writer
	prefix []byte
	buf    []byte
	closed bool
}

func newPrefixLineWriter(mu *sync.Mutex, dst io.Writer, prefix string) *prefixLineWriter {
	return &prefixLineWriter{mu: mu, dst: dst, prefix: []byte(prefix)}
}

func (w *prefixLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return len(p), nil
	}
	w.buf = append(w.buf, p...)
	start := 0
	for {
		i := bytes.IndexByte(w.buf[start:], '\n')
		if i < 0 {
			break
		}
		w.emit(w.buf[start : start+i+1])
		start += i + 1
	}
	for len(w.buf)-start >= forkMaxLineBytes {
		w.emit(append(w.buf[start:start+forkMaxLineBytes:start+forkMaxLineBytes], '\n'))
		start += forkMaxLineBytes
	}
	w.buf = append(w.buf[:0], w.buf[start:]...)
	return len(p), nil
}

func (w *prefixLineWriter) emit(line []byte) {
	out := make([]byte, 0, len(w.prefix)+len(line))
	out = append(out, w.prefix...)
	out = append(out, line...)
	_, _ = w.dst.Write(out)
}

func (w *prefixLineWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	if len(w.buf) > 0 {
		w.emit(append(w.buf, '\n'))
		w.buf = nil
	}
	w.closed = true
	return nil
}

// runForkCommands runs opts.Command in every created clone concurrently.
func runForkCommands(ctx context.Context, deps forkDeps, src *types.Box, clones []*forkClone, opts forkOptions, console *forkConsole) {
	repoDir := ""
	if strings.TrimSpace(src.RepoURL) != "" {
		repoDir = core.RepoCloneDir(src.RepoURL)
	}
	var wg sync.WaitGroup
	for _, c := range clones {
		if !c.created() {
			continue
		}
		wg.Go(func() {
			runForkClone(ctx, deps, src, c, repoDir, len(clones), opts, console)
		})
	}
	wg.Wait()
}

func runForkClone(ctx context.Context, deps forkDeps, src *types.Box, c *forkClone, repoDir string, count int, opts forkOptions, console *forkConsole) {
	lc := deps.Lifecycle

	pctx, cancel := context.WithTimeout(ctx, forkPrepareTimeout)
	workdir, base, startTree, err := forkPrepare(pctx, lc, c.box, repoDir, opts.CollectDir != "")
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			c.CommandError = forkErrInterrupted
		} else {
			c.CommandError = fmt.Sprintf("prepare failed: %v", err)
		}
		console.progressf("[%s] %s", c.Name, c.CommandError)
		return
	}
	c.Workdir = workdir
	if opts.CollectDir != "" {
		c.BaseCommit = base
	}

	env := map[string]string{
		"MODALBOX_FORK_INDEX":  strconv.Itoa(c.Index),
		"MODALBOX_FORK_COUNT":  strconv.Itoa(count),
		"MODALBOX_FORK_NAME":   c.Name,
		"MODALBOX_FORK_SOURCE": src.Name,
	}
	stdoutW := newPrefixLineWriter(&console.mu, console.live, "["+c.Name+"] ")
	stderrW := newPrefixLineWriter(&console.mu, console.errOut, "["+c.Name+"] ")

	console.progressf("[%s] running in %s", c.Name, workdir)
	start := time.Now()
	code, started, err := forkStreamCommand(ctx, lc, c.box, forkDevArgv(workdir, opts.Command), env, opts.Timeout, stdoutW, stderrW)
	c.ran = started
	c.DurationMS = time.Since(start).Milliseconds()
	switch {
	case err == nil:
		c.ExitCode = &code
		console.progressf("[%s] exited %d after %s", c.Name, code, time.Duration(c.DurationMS)*time.Millisecond)
	default:
		c.CommandError = err.Error()
		console.progressf("[%s] %s", c.Name, c.CommandError)
	}

	if opts.CollectDir == "" || !started || ctx.Err() != nil {
		return
	}
	if c.BaseCommit == "" {
		c.CollectNote = "not a git repository"
		console.progressf("[%s] %s is not a git repository; skipping --collect for this clone", c.Name, workdir)
		return
	}
	// Diff against the work tree as it was when the command started, so the
	// patch holds only what the command did. Uncommitted changes the source box
	// already had are in that starting tree and therefore left out.
	diffBase := startTree
	if diffBase == "" {
		diffBase = c.BaseCommit
	}
	cctx, cancel := context.WithTimeout(ctx, forkCollectTimeout)
	defer cancel()
	patch, stat, err := forkCollect(cctx, lc, c.box, workdir, diffBase, opts.CollectDir, c.Name)
	switch {
	case err != nil:
		c.CollectError = err.Error()
		console.progressf("[%s] collect failed: %v", c.Name, err)
	case patch == "":
		c.CollectNote = "no changes"
		console.progressf("[%s] the command changed nothing; no patch written", c.Name)
	default:
		c.Patch = patch
		c.PatchStat = stat
		console.progressf("[%s] %s | %s", c.Name, patch, stat)
	}
}

// forkPrepare resolves the clone's working directory and git base commit.
// With snapshotTree it also records the starting work tree (uncommitted and
// untracked files included) and returns its tree ID; tree is "" when that was
// not requested or could not be recorded.
func forkPrepare(ctx context.Context, lc types.LifecycleClient, box *types.Box, repoDir string, snapshotTree bool) (workdir, base, tree string, err error) {
	var out limitedBuffer
	out.limit = 64 * 1024
	mode := "commit"
	if snapshotTree {
		mode = "tree"
	}
	argv := forkDevArgv("/", []string{"/bin/bash", "-c", forkPrepareScript, "modalbox-fork-prepare", repoDir, core.WorkspaceDir, mode})
	code, stderr, err := forkExecCapture(ctx, lc, box, argv, nil, forkPrepareTimeout, &out)
	if err != nil {
		return "", "", "", err
	}
	if code != 0 {
		return "", "", "", exitErrorWithStderr(code, stderr)
	}
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "workdir="):
			workdir = strings.TrimPrefix(line, "workdir=")
		case strings.HasPrefix(line, "base="):
			base = strings.TrimSpace(strings.TrimPrefix(line, "base="))
		case strings.HasPrefix(line, "tree="):
			tree = strings.TrimSpace(strings.TrimPrefix(line, "tree="))
		}
	}
	if workdir == "" {
		return "", "", "", errors.New("could not determine working directory")
	}
	return workdir, base, tree, nil
}

// forkCollect streams the clone's changes since base into dir/<name>.patch.
// It returns patch == "" (and writes nothing) when there are no changes.
func forkCollect(ctx context.Context, lc types.LifecycleClient, box *types.Box, workdir, base, dir, name string) (patch, stat string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("create collect directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+name+".patch.*.tmp")
	if err != nil {
		return "", "", fmt.Errorf("create patch file: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	counter := &countingWriter{w: tmp}
	argv := forkDevArgv(workdir, []string{"/bin/bash", "-c", forkCollectScript, "modalbox-fork-collect", base, "patch"})
	code, stderr, execErr := forkExecCapture(ctx, lc, box, argv, nil, forkCollectTimeout, counter)
	closeErr := tmp.Close()
	switch {
	case execErr != nil:
		return "", "", execErr
	case code != 0:
		return "", "", exitErrorWithStderr(code, stderr)
	case counter.writeErr() != nil:
		return "", "", fmt.Errorf("write patch: %w", counter.writeErr())
	case closeErr != nil:
		return "", "", fmt.Errorf("write patch: %w", closeErr)
	case counter.n.Load() == 0:
		return "", "", nil
	}

	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return "", "", fmt.Errorf("chmod patch: %w", err)
	}
	patch = filepath.Join(dir, name+".patch")
	if err := os.Rename(tmpPath, patch); err != nil {
		return "", "", fmt.Errorf("save patch: %w", err)
	}
	keep = true

	var statOut limitedBuffer
	statOut.limit = 4096
	statArgv := forkDevArgv(workdir, []string{"/bin/bash", "-c", forkCollectScript, "modalbox-fork-collect", base, "stat"})
	if code, _, err := forkExecCapture(ctx, lc, box, statArgv, nil, forkCollectTimeout, &statOut); err == nil && code == 0 {
		stat = strings.TrimSpace(statOut.String())
	}
	if stat == "" {
		stat = fmt.Sprintf("%d bytes", counter.n.Load())
	}
	return patch, stat, nil
}

// forkStreamCommand runs argv in box, streaming stdout/stderr through the
// prefix writers, and returns the exit code. started reports whether the
// remote process was launched. A non-nil error means no exit code is known
// (timeout, interrupt, or transport failure).
func forkStreamCommand(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, env map[string]string, timeout time.Duration, stdoutW, stderrW *prefixLineWriter) (code int, started bool, err error) {
	defer stdoutW.Close()
	defer stderrW.Close()

	cctx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		cctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	pipes, err := lc.ExecStream(cctx, box, argv, &types.ExecOpts{Env: env, Timeout: timeout})
	if err == nil && pipes == nil {
		err = errors.New("exec returned no pipes")
	}
	if err != nil {
		if ctx.Err() != nil {
			return -1, false, errors.New(forkErrInterrupted)
		}
		return -1, false, fmt.Errorf("start command: %w", err)
	}

	code, waitErr := waitExecDrained(cctx, pipes, stdoutW, stderrW, forkOutputDrainGrace)
	if waitErr != nil {
		var exitErr *types.ExitError
		switch {
		case errors.As(waitErr, &exitErr):
			return exitErr.Code, true, nil
		case ctx.Err() != nil:
			return -1, true, errors.New(forkErrInterrupted)
		case timeout > 0 && errors.Is(cctx.Err(), context.DeadlineExceeded):
			return -1, true, fmt.Errorf("timed out after %s", timeout)
		default:
			return -1, true, fmt.Errorf("wait for command: %w", waitErr)
		}
	}
	return code, true, nil
}

// forkExecCapture runs argv in box, streaming stdout into stdout and keeping
// up to 8 KiB of stderr for error messages.
func forkExecCapture(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, env map[string]string, timeout time.Duration, stdout io.Writer) (code int, stderr string, err error) {
	pipes, err := lc.ExecStream(ctx, box, argv, &types.ExecOpts{Env: env, Timeout: timeout})
	if err == nil && pipes == nil {
		err = errors.New("exec returned no pipes")
	}
	if err != nil {
		return -1, "", err
	}
	errBuf := &limitedBuffer{limit: 8192}
	code, err = waitExecDrained(ctx, pipes, stdout, errBuf, 0)
	if err != nil {
		var exitErr *types.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.Code, errBuf.String(), nil
		}
		return -1, errBuf.String(), err
	}
	return code, errBuf.String(), nil
}

// waitExecDrained copies the exec's stdout/stderr into the writers while
// waiting for it to exit. After exit it keeps draining output for up to grace
// (0 = until ctx is done); if ctx ends first, the streams are closed so the
// caller stops waiting.
func waitExecDrained(ctx context.Context, pipes *types.ExecPipes, stdout, stderr io.Writer, grace time.Duration) (int, error) {
	if pipes.Stdin != nil {
		_ = pipes.Stdin.Close()
	}
	var wg sync.WaitGroup
	copyStream := func(r io.ReadCloser, w io.Writer) {
		if r == nil {
			return
		}
		wg.Go(func() {
			_, _ = io.Copy(w, r)
		})
	}
	copyStream(pipes.Stdout, stdout)
	copyStream(pipes.Stderr, stderr)
	drained := make(chan struct{})
	go func() {
		wg.Wait()
		close(drained)
	}()

	code, waitErr := pipes.WaitContext(ctx)

	var graceC <-chan time.Time
	if grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		graceC = timer.C
	}
	select {
	case <-drained:
	case <-ctx.Done():
	case <-graceC:
	}
	select {
	case <-drained:
	default:
		if pipes.Stdout != nil {
			_ = pipes.Stdout.Close()
		}
		if pipes.Stderr != nil {
			_ = pipes.Stderr.Close()
		}
		select {
		case <-drained:
		case <-time.After(2 * time.Second):
		}
	}
	return code, waitErr
}

func exitErrorWithStderr(code int, stderr string) error {
	if s := strings.TrimSpace(stderr); s != "" {
		return fmt.Errorf("%w: %s", &types.ExitError{Code: code}, s)
	}
	return &types.ExitError{Code: code}
}

// limitedBuffer keeps the first limit bytes written and discards the rest.
// It is safe for concurrent use.
type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// countingWriter counts bytes written and remembers the first write error
// (after which it discards, so the remote stream is still drained).
type countingWriter struct {
	mu  sync.Mutex
	w   io.Writer
	n   atomic.Int64
	err error
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return len(p), nil
	}
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	if err != nil {
		c.err = err
	}
	return len(p), nil
}

func (c *countingWriter) writeErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
