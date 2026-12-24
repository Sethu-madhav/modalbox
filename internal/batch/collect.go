package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	forkCollectTimeout = 10 * time.Minute

	// forkCollectScript prints everything that changed relative to base $1 (a
	// commit or tree: committed, staged, unstaged, and untracked-but-not-ignored
	// files) as a binary-safe patch, or a --shortstat line when $2 is "stat". It
	// stages into a throwaway index so the clone's real index is left untouched.
	// After the patch comes forkPatchEnd, also if there are no changes: without it
	// something is missing.
	forkCollectScript = `set -eu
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
	forkPatchEnd = "\nmodalbox-patch-complete\n"
)

// CollectRequest names what a Collector should copy out of one sandbox.
type CollectRequest struct {
	Label      string // destination name under collectRoot (sandbox, item label, or clone name)
	RemotePath string // directory inside the sandbox (output dir or git workdir)
	DiffBase   string // git commit or tree to diff against (used by patchCollector)
	// Replace is set if this work was done before and Label may have the output of
	// that attempt. It stays until the new output is complete.
	Replace bool
}

// CollectResult is how copying results out of one sandbox ended.
type CollectResult struct {
	Path string // local directory or patch file written ("" when nothing written)
	Stat string // optional summary (e.g. git diff --shortstat)
	Note string
	Err  string
	// Unsaved is true when the results may exist only in the sandbox.
	Unsaved bool
}

// Collector copies a sandbox's results into the run's collect directory.
type Collector interface {
	Collect(ctx context.Context, m *fanout.Member, req CollectRequest) CollectResult
}

// retryCollect is fanout.RetryTransfer with a progress line before each retry.
func retryCollect(ctx context.Context, backoff time.Duration, console *fanout.Console, name, what string, transfer func() error) error {
	return fanout.RetryTransfer(ctx, backoff, func(err error, wait time.Duration) {
		console.Progressf("[%s] copying %s failed (%v); trying again in %s", name, what, err, wait)
	}, transfer)
}

// collectErrText is how a summary shows err: an interrupt as such, unless
// something else had already gone wrong for good.
func collectErrText(ctx context.Context, err error) string {
	if ctx.Err() != nil && !fanout.IsPermanent(err) {
		return fanout.ErrInterrupted
	}
	return err.Error()
}

// tarCollector copies a remote output directory into <collectRoot>/<label>,
// trying again when the transfer breaks. Until it is complete it is in a
// temporary directory; if that never happens the most that arrived in one try is
// kept as <label>.partial.
type tarCollector struct {
	deps        Deps
	console     *fanout.Console
	collectRoot string
}

func (t *tarCollector) Collect(ctx context.Context, m *fanout.Member, req CollectRequest) CollectResult {
	dest := filepath.Join(t.collectRoot, req.Label)
	var partial string // directory with the most that arrived so far
	var partialSize int64
	var res fanout.TarResult
	var changed bool

	transfer := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := os.Lstat(dest); err == nil && !req.Replace {
			return fanout.Permanent(fmt.Errorf("%s already exists", dest))
		}
		tmp, err := os.MkdirTemp(t.collectRoot, "."+req.Label+".tmp-*")
		if err != nil {
			return fanout.Permanent(fmt.Errorf("create directory in %s: %w", t.collectRoot, err))
		}
		res, changed, err = t.fetch(ctx, m.Box, req.RemotePath, tmp)
		got := res.Files + res.Links + res.Dirs
		switch {
		case err == nil && got > 0:
			if err := saveDir(tmp, dest, req.Replace); err == nil {
				return nil
			} else {
				partial, tmp = tmp, partial // complete, so more than any other
				_ = os.RemoveAll(tmp)
				return fanout.Permanent(fmt.Errorf("save output: %w", err))
			}
		case err != nil && got > 0 && (partial == "" || res.Bytes >= partialSize):
			partial, tmp, partialSize = tmp, partial, res.Bytes
		}
		if tmp != "" {
			_ = os.RemoveAll(tmp)
		}
		return err
	}

	err := retryCollect(ctx, t.deps.CollectBackoff, t.console, m.Name, "the output", transfer)
	if err != nil {
		c := CollectResult{
			Err:     collectErrText(ctx, err),
			Unsaved: !errors.Is(err, errNoOutputDir),
		}
		if partial != "" {
			kept := dest + ".partial"
			if req.Replace {
				_ = os.RemoveAll(kept)
			}
			if rerr := os.Rename(partial, kept); rerr != nil {
				c.Err += fmt.Sprintf(" (and naming the partial output %s failed: %v)", kept, rerr)
			} else {
				c.Err += fmt.Sprintf(" (partial output kept in %s)", kept)
			}
		}
		t.console.Progressf("[%s] collect failed: %s", m.Name, c.Err)
		return c
	}
	if partial != "" {
		_ = os.RemoveAll(partial)
	}
	empty := res.Files+res.Links+res.Dirs == 0
	if req.Replace {
		t.removeStale(req.Label, empty)
	}

	var c CollectResult
	var notes []string
	if changed {
		notes = append(notes, "tar reported files that changed while being read")
	}
	if res.Skipped > 0 {
		notes = append(notes, fmt.Sprintf("skipped %d unsafe or special entries: %s", res.Skipped, strings.Join(res.Notes, "; ")))
	}
	if empty {
		t.console.Progressf("[%s] %s is empty; nothing collected", m.Name, req.RemotePath)
		notes = append([]string{"no output files"}, notes...)
	} else {
		c.Path = dest
		t.console.Progressf("[%s] collected %d file(s), %d bytes into %s", m.Name, res.Files, res.Bytes, dest)
		for _, n := range notes {
			t.console.Progressf("[%s] note: %s", m.Name, n)
		}
	}
	c.Note = strings.Join(notes, "; ")
	return c
}

// saveDir gives the complete directory tmp the name dest. With replace, one that
// is already there goes away, but not before the new one has its place.
func saveDir(tmp, dest string, replace bool) error {
	old := tmp + ".old"
	if replace {
		if err := os.Rename(dest, old); errors.Is(err, fs.ErrNotExist) {
			replace = false
		} else if err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		if replace {
			_ = os.Rename(old, dest)
		}
		return err
	}
	if replace {
		_ = os.RemoveAll(old)
	}
	return nil
}

// removeStale deletes what earlier attempts left of the output called label, now
// that there is a complete one: incomplete copies, also those of a process that
// was killed, and if the new output is empty, the old one.
func (t *tarCollector) removeStale(label string, empty bool) {
	entries, _ := os.ReadDir(t.collectRoot)
	for _, e := range entries {
		name := e.Name()
		if name == label+".partial" || strings.HasPrefix(name, "."+label+".tmp-") || empty && name == label {
			_ = os.RemoveAll(filepath.Join(t.collectRoot, name))
		}
	}
}

// fetch extracts remotePath into dir once. changed is set when files changed
// while tar read them.
func (t *tarCollector) fetch(ctx context.Context, box *types.Box, remotePath, dir string) (res fanout.TarResult, changed bool, err error) {
	cctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	pr, pw := io.Pipe()
	extracted := make(chan error, 1)
	go func() {
		var err error
		if res, err = fanout.ExtractTar(pr, dir); err != nil {
			cancel() // no use in receiving the rest
			_ = pr.CloseWithError(err)
		}
		_, _ = io.Copy(io.Discard, pr) // tar pads its archives
		extracted <- err
	}()
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", collectScript, "modalbox-run-collect", remotePath})
	code, stderr, execErr := fanout.ExecCapture(cctx, t.deps.Lifecycle, box, argv, nil, transferTimeout, pw)
	timedOut := errors.Is(cctx.Err(), context.DeadlineExceeded)
	_ = pw.Close()
	tarErr := <-extracted

	switch {
	case tarErr != nil && !errors.Is(tarErr, fanout.ErrTruncated) && !errors.Is(tarErr, io.ErrUnexpectedEOF):
		return res, false, tarErr // came first, and cut the command short
	case timedOut && ctx.Err() == nil:
		return res, false, fanout.Permanent(fmt.Errorf("not finished after %s", transferTimeout))
	case execErr != nil:
		return res, false, execErr
	case code == exitNoOutputDir:
		return res, false, fanout.Permanent(fmt.Errorf("%w: %w", errNoOutputDir, fanout.ExitErrorWithStderr(code, stderr)))
	case code >= 128: // killed, for example with the connection
		return res, false, fanout.ExitErrorWithStderr(code, stderr)
	case code > 1:
		return res, false, fanout.Permanent(fanout.ExitErrorWithStderr(code, stderr))
	}
	return res, code == 1, tarErr
}

// patchCollector copies a clone's git diff into <collectRoot>/<label>.patch. It
// never replaces a file that is already there.
type patchCollector struct {
	deps        Deps
	console     *fanout.Console
	collectRoot string
}

func (p *patchCollector) Collect(ctx context.Context, m *fanout.Member, req CollectRequest) CollectResult {
	var patch, stat string
	err := retryCollect(ctx, p.deps.CollectBackoff, p.console, m.Name, "the changes", func() (err error) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cctx, cancel := context.WithTimeout(ctx, forkCollectTimeout)
		defer cancel()
		patch, stat, err = forkCollect(cctx, p.deps.Lifecycle, m.Box, req.RemotePath, req.DiffBase, p.collectRoot, req.Label)
		if err != nil && errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = fanout.Permanent(fmt.Errorf("not finished after %s", forkCollectTimeout))
		}
		return err
	})
	switch {
	case err != nil:
		c := CollectResult{
			Err:     collectErrText(ctx, err),
			Unsaved: true,
		}
		p.console.Progressf("[%s] collect failed: %s", m.Name, c.Err)
		return c
	case patch == "":
		p.console.Progressf("[%s] the command changed nothing; no patch written", m.Name)
		return CollectResult{Note: "no changes"}
	default:
		p.console.Progressf("[%s] %s | %s", m.Name, patch, stat)
		return CollectResult{Path: patch, Stat: stat}
	}
}

// forkCollect streams the clone's changes since base into dir/<name>.patch.
// It returns patch == "" (and writes nothing) when there are no changes. A patch
// that did not arrive completely is an error, never saved, and so is one whose
// file already exists. Errors that another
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
	defer func() { _ = os.Remove(tmpPath) }()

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
	if err := saveNew(tmpPath, patch); err != nil {
		return "", "", fanout.Permanent(fmt.Errorf("save patch: %w", err))
	}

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

// linkFile is replaced by tests.
var linkFile = os.Link

// saveNew gives the complete file tmp the name dest as well, and fails if dest
// exists. os.Rename would replace dest, on Windows too, and checking for it
// first would leave a gap. A link is made all at once or not at all; on a disk
// without links the contents are copied into a file that must be new.
func saveNew(tmp, dest string) error {
	if linkFile(tmp, dest) == nil {
		return nil
	}
	in, err := os.Open(tmp)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already exists and is not replaced", dest)
	}
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dest) // incomplete, and made here
	}
	return err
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
