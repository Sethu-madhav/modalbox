package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	forkPrepareTimeout = 2 * time.Minute
	forkCollectTimeout = 10 * time.Minute

	forkErrInterrupted = fanout.ErrInterrupted
)

// forkPrepareScript picks the working directory ($1 if it is a directory,
// else $2) and, if it is inside a git work tree, records the base commit (the
// empty tree for a repository without commits). When $3 is "tree" it also
// records the work tree exactly as it is right now, uncommitted and untracked
// files included, as a tree object, so a later collect can diff against the
// state the command started from rather than against HEAD. That step stages
// into a throwaway index and is best effort: without a tree line the caller
// falls back to the base commit. The last line, done=1, shows that no line got
// lost on the way.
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
fi
echo done=1`

// forkCollectScript prints everything that changed relative to base $1 (a
// commit or tree: committed, staged, unstaged, and untracked-but-not-ignored
// files) as a binary-safe patch, or a --shortstat line when $2 is "stat". It
// stages into a throwaway index so the clone's real index is left untouched.
// After the patch comes forkPatchEnd, also if there are no changes: without it
// something is missing.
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
  printf '\nmodalbox-patch-complete\n'
fi`

// forkPatchEnd is what forkCollectScript sends last. A patch cannot contain it:
// after an empty line, which only ends a binary hunk, comes the next "diff".
const forkPatchEnd = "\nmodalbox-patch-complete\n"

// runForkCommands runs opts.Command in every created clone concurrently.
func runForkCommands(ctx context.Context, deps forkDeps, src *types.Box, clones []*forkClone, opts forkOptions, console *fanout.Console) {
	repoDir := ""
	if strings.TrimSpace(src.RepoURL) != "" {
		repoDir = core.RepoCloneDir(src.RepoURL)
	}
	var wg sync.WaitGroup
	for _, c := range clones {
		if !c.Created() {
			continue
		}
		wg.Go(func() {
			runForkClone(ctx, deps, src, c, repoDir, len(clones), opts, console)
		})
	}
	wg.Wait()
}

func runForkClone(ctx context.Context, deps forkDeps, src *types.Box, c *forkClone, repoDir string, count int, opts forkOptions, console *fanout.Console) {
	lc := deps.Lifecycle

	pctx, cancel := context.WithTimeout(ctx, forkPrepareTimeout)
	workdir, base, startTree, err := forkPrepare(pctx, lc, c.Box, repoDir, opts.CollectDir != "")
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			c.CommandError = forkErrInterrupted
		} else {
			c.CommandError = fmt.Sprintf("prepare failed: %v", err)
		}
		console.Progressf("[%s] %s", c.Name, c.CommandError)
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
	stdoutW := console.LiveWriter(c.Name)
	stderrW := console.StderrWriter(c.Name)

	console.Progressf("[%s] running in %s", c.Name, workdir)
	start := time.Now()
	code, started, err := fanout.StreamCommand(ctx, lc, c.Box, core.DevArgv(workdir, opts.Command), env, opts.Timeout, nil, stdoutW, stderrW)
	c.ran = started
	c.DurationMS = time.Since(start).Milliseconds()
	switch {
	case err == nil:
		c.ExitCode = &code
		console.Progressf("[%s] exited %d after %s", c.Name, code, time.Duration(c.DurationMS)*time.Millisecond)
	default:
		c.CommandError = err.Error()
		console.Progressf("[%s] %s", c.Name, c.CommandError)
	}

	if opts.CollectDir == "" || !started {
		return
	}
	if ctx.Err() != nil {
		if err == nil { // the command was done, so this is what got lost
			c.CollectError = forkErrInterrupted
		}
		return
	}
	if c.BaseCommit == "" {
		c.CollectNote = "not a git repository"
		console.Progressf("[%s] %s is not a git repository; skipping --collect for this clone", c.Name, workdir)
		return
	}
	// Diff against the work tree as it was when the command started, so the
	// patch holds only what the command did. Uncommitted changes the source box
	// already had are in that starting tree and therefore left out.
	diffBase := startTree
	if diffBase == "" {
		diffBase = c.BaseCommit
	}
	var patch, stat string
	err = fanout.RetryTransfer(ctx, deps.CollectBackoff, func(err error, wait time.Duration) {
		console.Progressf("[%s] copying the changes failed (%v); trying again in %s", c.Name, err, wait)
	}, func() (err error) {
		cctx, cancel := context.WithTimeout(ctx, forkCollectTimeout)
		defer cancel()
		patch, stat, err = forkCollect(cctx, lc, c.Box, workdir, diffBase, opts.CollectDir, c.Name)
		if err != nil && errors.Is(cctx.Err(), context.DeadlineExceeded) {
			err = fanout.Permanent(fmt.Errorf("not finished after %s", forkCollectTimeout))
		}
		return err
	})
	switch {
	case err != nil && ctx.Err() != nil:
		c.CollectError = forkErrInterrupted
		console.Progressf("[%s] collect failed: %s", c.Name, c.CollectError)
	case err != nil:
		c.CollectError = err.Error()
		console.Progressf("[%s] collect failed: %v", c.Name, err)
		c.Unsaved = fanout.NewUnsaved(c.Name, workdir)
		_ = deps.Store.LogEvent(ctx, c.Name, types.EventError, fmt.Sprintf("changes in %s could not be copied: %v", workdir, err))
	case patch == "":
		c.CollectNote = "no changes"
		console.Progressf("[%s] the command changed nothing; no patch written", c.Name)
	default:
		c.Patch = patch
		c.PatchStat = stat
		console.Progressf("[%s] %s | %s", c.Name, patch, stat)
	}
}

// forkPrepare resolves the clone's working directory and git base commit.
// With snapshotTree it also records the starting work tree (uncommitted and
// untracked files included) and returns its tree ID; tree is "" when that was
// not requested or could not be recorded.
func forkPrepare(ctx context.Context, lc types.LifecycleClient, box *types.Box, repoDir string, snapshotTree bool) (workdir, base, tree string, err error) {
	out := fanout.NewLimitedBuffer(64 * 1024)
	mode := "commit"
	if snapshotTree {
		mode = "tree"
	}
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", forkPrepareScript, "modalbox-fork-prepare", repoDir, core.WorkspaceDir, mode})
	code, stderr, err := fanout.ExecCapture(ctx, lc, box, argv, nil, forkPrepareTimeout, out)
	if err != nil {
		return "", "", "", err
	}
	if code != 0 {
		return "", "", "", fanout.ExitErrorWithStderr(code, stderr)
	}
	complete := false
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
		case line == "done=1":
			complete = true
		}
	}
	if !complete {
		return "", "", "", errors.New("the clone's answer is incomplete")
	}
	if workdir == "" {
		return "", "", "", errors.New("could not determine working directory")
	}
	return workdir, base, tree, nil
}

// forkCollect streams the clone's changes since base into dir/<name>.patch.
// It returns patch == "" (and writes nothing) when there are no changes. A patch
// that did not arrive completely is an error, never saved. Errors that another
// try cannot fix are fanout.Permanent.
func forkCollect(ctx context.Context, lc types.LifecycleClient, box *types.Box, workdir, base, dir, name string) (patch, stat string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fanout.Permanent(fmt.Errorf("create collect directory: %w", err))
	}
	tmp, err := os.CreateTemp(dir, "."+name+".patch.*.tmp")
	if err != nil {
		return "", "", fanout.Permanent(fmt.Errorf("create patch file: %w", err))
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	counter := &fanout.CountingWriter{W: tmp}
	argv := core.DevArgv(workdir, []string{"/bin/bash", "-c", forkCollectScript, "modalbox-fork-collect", base, "patch"})
	code, stderr, execErr := fanout.ExecCapture(ctx, lc, box, argv, nil, forkCollectTimeout, counter)
	size, complete, tailErr := cutPatchEnd(tmp)
	closeErr := tmp.Close()
	switch {
	case counter.Err() != nil:
		return "", "", fanout.Permanent(fmt.Errorf("write patch: %w", counter.Err()))
	case execErr != nil:
		return "", "", execErr
	case code >= 128: // killed, for example with the connection
		return "", "", fanout.ExitErrorWithStderr(code, stderr)
	case code != 0:
		return "", "", fanout.Permanent(fanout.ExitErrorWithStderr(code, stderr))
	case closeErr != nil:
		return "", "", fanout.Permanent(fmt.Errorf("write patch: %w", closeErr))
	case tailErr != nil:
		return "", "", fanout.Permanent(fmt.Errorf("check patch: %w", tailErr))
	case !complete:
		return "", "", errors.New("the patch is incomplete: it stops before its end marker")
	case size == 0:
		return "", "", nil
	}

	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return "", "", fanout.Permanent(fmt.Errorf("chmod patch: %w", err))
	}
	patch = filepath.Join(dir, name+".patch")
	if err := os.Rename(tmpPath, patch); err != nil {
		return "", "", fanout.Permanent(fmt.Errorf("save patch: %w", err))
	}
	keep = true

	statOut := fanout.NewLimitedBuffer(4096)
	statArgv := core.DevArgv(workdir, []string{"/bin/bash", "-c", forkCollectScript, "modalbox-fork-collect", base, "stat"})
	if code, _, err := fanout.ExecCapture(ctx, lc, box, statArgv, nil, forkCollectTimeout, statOut); err == nil && code == 0 {
		stat = strings.TrimSpace(statOut.String())
	}
	if stat == "" {
		stat = fmt.Sprintf("%d bytes", size)
	}
	return patch, stat, nil
}

// cutPatchEnd removes forkPatchEnd from the end of f and returns the size of
// what is left, or complete == false if f does not end with it.
func cutPatchEnd(f *os.File) (size int64, complete bool, err error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, false, err
	}
	size = fi.Size() - int64(len(forkPatchEnd))
	if size < 0 {
		return 0, false, nil
	}
	tail := make([]byte, len(forkPatchEnd))
	if _, err := f.ReadAt(tail, size); err != nil {
		return 0, false, err
	}
	if string(tail) != forkPatchEnd {
		return 0, false, nil
	}
	return size, true, f.Truncate(size)
}
