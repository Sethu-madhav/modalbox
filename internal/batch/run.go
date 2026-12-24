package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// defaultInterruptGrace is how long creates already in flight at Ctrl-C
	// may finish, so their sandboxes are recorded and removed instead of
	// orphaned.
	defaultInterruptGrace = 3 * time.Minute
	prepareTimeout        = 2 * time.Minute
	transferTimeout       = 30 * time.Minute
	probeTimeout          = 30 * time.Second
)

// prepareScript creates the output directory $1 and the input directory $2 if
// needed and empties the first. The second is there without --input too, so that
// a command can list $MODALBOX_INPUT and find it empty.
const prepareScript = `set -eu
out="$1"
mkdir -p -- "$out" "$2"
find "$out" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +`

// uploadScript unpacks a tar stream from stdin into $1 (created if needed).
const uploadScript = `set -eu
mkdir -p -- "$1"
exec tar -x -f - -C "$1"`

// collectScript writes the contents of $1 to stdout as a tar stream. It exits
// with exitNoOutputDir if there is no such directory, which GNU tar never does:
// it uses 1 for "some files changed while being read" and 2 for errors.
const collectScript = `set -eu
[ -e "$1" ] || [ -L "$1" ] || { echo "output directory $1 does not exist" >&2; exit 3; }
cd -- "$1" 2>/dev/null || { echo "output directory $1 cannot be opened" >&2; exit 4; }
exec tar -c -f - .`

const exitNoOutputDir = 3

// Deps are the collaborators Run and Prepare need; tests substitute fakes.
type Deps struct {
	Store     types.Store
	Lifecycle types.LifecycleClient
	// BaseOpts supplies AppName, SSHPubKey, the init scripts, and the default
	// Image (config default_image) shared by every sandbox.
	BaseOpts types.CreateOpts
	// Out receives the commands' live stdout, ErrOut progress and stderr.
	// Nil discards.
	Out    io.Writer
	ErrOut io.Writer
	// Workspace says which Modal workspace and environment Lifecycle talks
	// to, in any stable form. Saved recipe snapshots are kept apart by it,
	// because an image exists only where it was created.
	Workspace string
	// Pause and Remove default to boxops.Pause and boxops.Remove on Lifecycle.
	// Leave them unset outside tests: one that calls another client hides what
	// it does from a wrapper that the MCP server puts around Lifecycle.
	Pause  func(ctx context.Context, box *types.Box) (*types.Box, error)
	Remove func(ctx context.Context, box *types.Box, errOut io.Writer) error
	// BeforeTeardown, if set, is called by the default Pause and Remove first.
	BeforeTeardown func(ctx context.Context, box *types.Box)
	// AfterTimeout bounds teardown of each sandbox (default 5m).
	AfterTimeout time.Duration
	// NewRunID generates run ids (default fanout.NewRunID).
	NewRunID func() (string, error)
	// InterruptGrace overrides defaultInterruptGrace.
	InterruptGrace time.Duration
	// CollectBackoff is the wait before a failed collect is tried again
	// (default fanout.TransferBackoff).
	CollectBackoff time.Duration
	// Live, if not nil, is kept up to date with what the sandboxes are doing.
	Live *fanout.Live
}

func (d *Deps) fillDefaults() {
	if d.Out == nil {
		d.Out = io.Discard
	}
	if d.ErrOut == nil {
		d.ErrOut = io.Discard
	}
	if d.Pause == nil {
		d.Pause = func(ctx context.Context, b *types.Box) (*types.Box, error) {
			if d.BeforeTeardown != nil {
				d.BeforeTeardown(ctx, b)
			}
			return boxops.Pause(ctx, b, d.Store, d.Lifecycle)
		}
	}
	if d.Remove == nil {
		d.Remove = func(ctx context.Context, b *types.Box, _ io.Writer) error {
			if d.BeforeTeardown != nil {
				d.BeforeTeardown(ctx, b)
			}
			return boxops.Remove(ctx, b, d.Store, d.Lifecycle)
		}
	}
	if d.NewRunID == nil {
		d.NewRunID = fanout.NewRunID
	}
	if d.InterruptGrace <= 0 {
		d.InterruptGrace = defaultInterruptGrace
	}
}

func (d *Deps) fleetDeps() fanout.Deps {
	return fanout.Deps{
		Store:     d.Store,
		Lifecycle: d.Lifecycle,
		Persist: func(ctx context.Context, box *types.Box, detail string, errOut io.Writer) error {
			return boxops.PersistCreated(ctx, d.Store, d.Lifecycle, box, detail, errOut)
		},
		Pause:        d.Pause,
		Remove:       d.Remove,
		AfterTimeout: d.AfterTimeout,
		Live:         d.Live,
	}
}

// template is create with the caller's BaseOpts filled in.
func (d *Deps) template(create types.CreateOpts) types.CreateOpts {
	create.AppName = d.BaseOpts.AppName
	create.SSHPubKey = d.BaseOpts.SSHPubKey
	create.InitScript = d.BaseOpts.InitScript
	create.DockerLazyScript = d.BaseOpts.DockerLazyScript
	if create.Image == "" && !create.ImageBuild.IsSet() {
		create.Image = strings.TrimSpace(d.BaseOpts.Image)
	}
	return create
}

// runner holds the state of one run.
type runner struct {
	deps    Deps
	opts    Options
	console *fanout.Console
	fleet   *fanout.Fleet
	queue   *fanout.Queue
	res     *Result
	// collectRoot is CollectDir/<run id> ("" without CollectDir).
	collectRoot string
}

// Run creates the sandboxes, runs the work, collects outputs, and applies
// opts.After to each sandbox as soon as its work is over, except that a sandbox
// whose output could not be copied is paused instead of removed. Cancelling ctx
// stops the commands and copies, and still tears every sandbox down before Run
// returns; output of a finished command that was not copied by then is kept in
// the same way.
//
// The error is non-nil unless every sandbox was created, every command or item
// succeeded, and collection and teardown worked. The Result is non-nil
// whenever the run got as far as creating sandboxes, also with an error; it is
// nil when the options were invalid or the source image or recipe snapshot
// could not be produced.
func Run(ctx context.Context, deps Deps, opts Options) (*Result, error) {
	if err := opts.Normalize(); err != nil {
		return nil, err
	}
	deps.fillDefaults()

	runID, names, err := allocateNames(ctx, deps.Store, deps.NewRunID, opts)
	if err != nil {
		return nil, err
	}
	opts.RunID = runID

	template := withRunTag(deps.template(opts.create), runID)
	members := make([]*fanout.Member, 0, len(names))
	sandboxes := make([]*Sandbox, 0, len(names))
	var hourly float64
	for i, name := range names {
		o := template
		o.Name = name
		resolved, _, err := core.ResolveCreateOpts(o)
		if err != nil {
			return nil, err
		}
		hourly += hourlyRate(resolved)
		m := fanout.NewMember(i, name, resolved)
		members = append(members, m)
		sandboxes = append(sandboxes, &Sandbox{Member: m})
	}
	first := members[0].Opts

	console := fanout.NewConsole(deps.Out, deps.ErrOut, opts.JSON)
	r := &runner{deps: deps, opts: opts, console: console}
	if opts.items != nil {
		r.queue = fanout.NewQueue(opts.items, opts.Retries)
	}
	if opts.CollectDir != "" {
		// Before anything is billed: the results need a place to go to.
		r.collectRoot = filepath.Join(opts.CollectDir, runID)
		if err := os.MkdirAll(r.collectRoot, 0o755); err != nil {
			return nil, fmt.Errorf("create collect directory: %w", err)
		}
		defer func() {
			if r.res == nil {
				_ = os.Remove(r.collectRoot) // the run did not start; only if empty
			}
		}()
	}
	r.printPlan(names, first, hourly)

	var prep *Prepared
	var imageID, imageLabel string
	if opts.needsPrepare() {
		if prep, err = prepareRecipe(ctx, deps, console, &opts, runID); err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			msg := fmt.Sprintf("interrupted after preparing recipe %s; no sandbox of the run was created", prep.Name)
			return nil, errors.New(strings.Join(append([]string{msg}, prep.problems()...), "; "))
		}
		imageID, imageLabel = prep.ImageID, fmt.Sprintf("from snapshot %s of recipe %s", prep.ImageID, prep.Name)
	} else if imageID, imageLabel, err = sourceImage(ctx, deps.Store, deps.Lifecycle, opts, first, len(names), console); err != nil {
		return nil, err
	}
	if imageID != "" {
		for _, m := range members {
			m.Opts.Image, m.Opts.ImageBuild = imageID, types.ImageBuild{}
		}
	}

	r.res = &Result{
		RunID:             runID,
		Mode:              opts.mode(),
		Command:           opts.Command,
		Prepared:          prep,
		From:              opts.From,
		Image:             imageID,
		Profile:           string(first.Profile),
		GPU:               first.GPU,
		Count:             len(names),
		After:             opts.After,
		MaxRuntimeSecs:    int(opts.MaxRuntime / time.Second),
		TimeoutSecs:       int(opts.Timeout / time.Second),
		Retries:           opts.Retries,
		OutputPath:        opts.OutputPath,
		CollectDir:        r.collectRoot,
		Inputs:            opts.inputs,
		Tags:              first.Tags,
		EstHourlyUSD:      hourly,
		BilledCostCommand: fanout.BilledCostCommand(fanout.TagRun, runID),
		Sandboxes:         sandboxes,
	}
	if opts.recipe != nil {
		r.res.Recipe = opts.recipe.Name
	}

	r.fleet = &fanout.Fleet{
		Deps:         deps.fleetDeps(),
		Console:      console,
		Members:      members,
		Parallel:     opts.Parallel,
		Noun:         "Sandboxes",
		CreatingNote: imageLabel,
		CreateDetail: func(_ *fanout.Member, box *types.Box) string {
			detail := fmt.Sprintf("run %s profile=%s runtime=%s sandbox=%s max-runtime=%s", runID, box.Profile, box.Runtime, box.SandboxID, opts.MaxRuntime)
			if box.GPU != "" {
				detail += " gpu=" + box.GPU
			}
			if imageID != "" {
				detail += " image=" + imageID
			}
			return detail
		},
		InterruptGrace: deps.InterruptGrace,
		OrphanHint:     orphanHint(first.Profile, fmt.Sprintf("--max-runtime (%s)", opts.MaxRuntime)),
		ReportKept:     true,
	}

	keepNote := ""
	if opts.CollectDir != "" && opts.After == fanout.AfterRm {
		keepNote = " A sandbox that has finished output which is not copied yet is paused instead."
	}
	stopNotice := context.AfterFunc(ctx, func() {
		console.Progressf("Interrupted: stopping commands, letting in-flight creates finish (up to %s), and applying --after=%s to every sandbox...%s", deps.InterruptGrace, opts.After, keepNote)
		if r.queue != nil {
			r.queue.Stop()
		}
	})
	defer stopNotice()

	bySandbox := make(map[*fanout.Member]*Sandbox, len(sandboxes))
	for _, s := range sandboxes {
		bySandbox[s.Member] = s
	}
	r.fleet.Create(ctx, func(m *fanout.Member) {
		r.work(ctx, bySandbox[m])
		r.fleet.ApplyAfterOne(ctx, m, opts.After)
	})
	// Anything not torn down yet (e.g. a work goroutine that bailed out).
	r.fleet.ApplyAfter(ctx, opts.After)

	res := r.res
	if r.queue != nil {
		if ctx.Err() != nil {
			r.queue.Stop() // stopNotice may not have got to it yet
		}
		r.queue.Close()
		res.Items = r.queue.Items()
	}
	res.Interrupted = ctx.Err() != nil
	res.Problems = res.problems()
	res.OK = len(res.Problems) == 0
	billed := members
	if prep != nil && prep.member != nil {
		billed = append([]*fanout.Member{prep.member}, members...)
	}
	res.Estimate = fanout.EstimateCost(billed, time.Now())
	res.BilledCostNote = fanout.BilledCostNote(billed)
	r.fleet.ReportLeftovers(res.Interrupted, opts.After)
	for _, s := range sandboxes {
		if s.Unsaved != nil && s.Status != fanout.StatePaused {
			console.Progressf("[%s] Before removing it, copy its output: %s", s.Name, s.Unsaved.CopyCommand)
		}
	}
	if prep != nil && prep.Cached && !res.Interrupted && noneCreated(members) {
		console.Progressf("No sandbox could be created from the saved snapshot %s. If Modal no longer has its image %s, prepare the recipe again with --rebuild.", prep.SnapshotID, prep.ImageID)
	}

	if !res.OK {
		return res, fmt.Errorf("run %s finished with %d problem(s): %s", runID, len(res.Problems), strings.Join(res.Problems, "; "))
	}
	return res, nil
}

// orphanHint says what ends a sandbox of the profile that has no local record.
func orphanHint(profile types.ProfileName, after string) string {
	if profile == types.ProfileGPU {
		return fmt.Sprintf(" Modal ends such a sandbox by itself after %s.", after)
	}
	return fmt.Sprintf(" modalbox asked Modal to end such a sandbox after %s, but cannot confirm that it does so for persistent ones.", after)
}

func noneCreated(members []*fanout.Member) bool {
	for _, m := range members {
		if m.Created() {
			return false
		}
	}
	return true
}

// hourlyRate is the list-price rate of a sandbox created with resolved.
func hourlyRate(resolved types.CreateOpts) float64 {
	return types.EstimateHourlyRate(&types.Box{Status: types.StatusRunning, Profile: resolved.Profile, GPU: resolved.GPU})
}

func (r *runner) printPlan(names []string, first types.CreateOpts, hourly float64) {
	opts, console := r.opts, r.console
	work := "command once per sandbox"
	if opts.items != nil {
		work = fmt.Sprintf("%s over %s, retries=%d", fanout.Plural(len(opts.items), "item", "items"), fanout.Plural(len(names), "worker", "workers"), opts.Retries)
	}
	extra := ""
	if first.GPU != "" {
		extra = " gpu=" + first.GPU
	}
	if opts.recipe != nil {
		extra += " recipe=" + opts.recipe.Name
	}
	command := commandSummary(opts.Command)
	if opts.batchCommand {
		command = "the recipe's [batch] command"
	}
	about := "~"
	if len(types.SplitGPUList(first.GPU)) > 1 {
		about = "up to ~"
	}
	console.Progressf("Plan: run %s: %s [%s] profile=%s%s parallel=%d after=%s max-runtime=%s (%s; command: %s); est. %s$%.2f/hr combined while running",
		opts.RunID, fanout.Plural(len(names), "sandbox", "sandboxes"), strings.Join(names, ", "), first.Profile, extra, opts.Parallel, opts.After,
		opts.MaxRuntime, work, command, about, hourly)
	if opts.recipe != nil {
		console.Progressf("Recipe %q (%s): %s", opts.recipe.Name, opts.recipe.Status, opts.recipe.StatusNote)
	}
	if opts.countNote != "" {
		console.Progressf("Note: %s.", opts.countNote)
	}
	for _, w := range opts.warnings {
		console.Progressf("Warning: %s.", w)
	}
	for _, n := range types.GPUNotes(first.GPU) {
		console.Progressf("Note: %s.", n)
	}
	if first.Profile == types.ProfileGPU {
		console.Progressf("Note: gpu sandboxes have a %s idle timeout. Whether a running command counts as activity for it is unverified; if a long command is cut off early, this is the first suspect.", shortDuration(time.Duration(first.IdleSecs)*time.Second))
	}
}

// shortDuration drops zero minutes and seconds: "10m", not "10m0s".
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// allocateNames picks a run id whose sandbox names are all free (a generated
// id is regenerated on the unlikely collision).
func allocateNames(ctx context.Context, st types.Store, gen func() (string, error), opts Options) (string, []string, error) {
	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("list boxes: %w", err)
	}
	existing := make(map[string]bool, len(boxes))
	for _, b := range boxes {
		if b != nil {
			existing[b.Name] = true
		}
	}
	for attempt := 0; attempt < 5; attempt++ {
		runID := opts.RunID
		if runID == "" {
			if runID, err = gen(); err != nil {
				return "", nil, fmt.Errorf("generate run id: %w", err)
			}
		}
		names := make([]string, opts.Count)
		free := true
		for i := range names {
			names[i] = sandboxName(opts.BaseName, runID, i)
			if err := types.ValidateBoxName(names[i]); err != nil {
				return "", nil, fmt.Errorf("sandbox name %q: %w", names[i], err)
			}
			free = free && !existing[names[i]]
		}
		if free {
			return runID, names, nil
		}
		if opts.RunID != "" {
			return "", nil, fmt.Errorf("%w: sandboxes of run %s already exist (see `modalbox ls`)", types.ErrBoxExists, runID)
		}
	}
	return "", nil, fmt.Errorf("could not find a free run id after 5 attempts")
}

// sourceImage resolves what every sandbox starts from when no recipe has to be
// prepared: --from (taking one snapshot of a running box, like `up --from` and
// fork), --image, the recipe's image build, the configured default image, or
// the built-in image. It returns the image ("" for a build described in the
// create options) and a label for progress lines.
func sourceImage(ctx context.Context, st types.Store, lc types.LifecycleClient, opts Options, first types.CreateOpts, count int, console *fanout.Console) (string, string, error) {
	if opts.From == "" {
		switch {
		case first.ImageBuild.IsSet():
			return "", "from the recipe's image (built on Modal first if it is not cached)", nil
		case first.Image == "":
			return "", "from the default image", nil
		}
		return first.Image, "from image " + first.Image, nil
	}
	imageID, box, err := boxops.ResolveSource(ctx, opts.From, st)
	if err != nil {
		return "", "", err
	}
	if box != nil {
		console.Progressf("Snapshotting source box %q once for all %d sandbox(es)...", box.Name, count)
		imageID, err = boxops.SnapshotSource(ctx, lc, box)
		if err != nil {
			_ = st.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("run snapshot failed: %v", err))
			return "", "", err
		}
		if w := boxops.SourceWarning(ctx, st, box.Name, imageID); w != "" {
			console.Progressf("Warning: %s.", w)
		}
		_ = st.LogEvent(ctx, box.Name, types.EventSnapshot, fmt.Sprintf("image=%s run sandboxes=%d", imageID, count))
	} else {
		console.Progressf("Using %s for --from %s.", imageID, opts.From)
	}
	return imageID, "from snapshot " + imageID, nil
}

// work runs everything a created sandbox has to do before --after.
func (r *runner) work(ctx context.Context, s *Sandbox) {
	if ctx.Err() != nil {
		if r.queue == nil {
			s.CommandError = fanout.ErrInterrupted
		}
		return
	}
	if err := r.prepare(ctx, s); err != nil {
		if ctx.Err() != nil {
			s.PrepareError = fanout.ErrInterrupted
		} else {
			s.PrepareError = err.Error()
		}
		r.console.Progressf("[%s] prepare failed: %s", s.Name, s.PrepareError)
		return
	}
	if r.queue == nil {
		r.runOnce(ctx, s)
		return
	}
	r.runWorker(ctx, s)
}

// prepare empties the output directory and copies the inputs in.
func (r *runner) prepare(ctx context.Context, s *Sandbox) error {
	if err := r.cleanOutput(ctx, s); err != nil {
		return err
	}
	for _, in := range r.opts.inputs {
		start := time.Now()
		res, err := r.upload(ctx, s, in)
		if err != nil {
			return fmt.Errorf("--input %s: %w", in.Local, err)
		}
		note := ""
		if res.Skipped > 0 {
			note = fmt.Sprintf(" (skipped %d special file(s): %s)", res.Skipped, strings.Join(res.Notes, "; "))
		}
		r.console.Progressf("[%s] copied %s to %s: %d file(s), %d bytes in %s%s", s.Name, in.Local, in.Remote, res.Files, res.Bytes, fanout.FormatDuration(time.Since(start)), note)
	}
	return nil
}

func (r *runner) cleanOutput(ctx context.Context, s *Sandbox) error {
	pctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", prepareScript, "modalbox-run-prepare", r.opts.OutputPath, r.opts.inputDir})
	code, stderr, err := fanout.ExecCapture(pctx, r.deps.Lifecycle, s.Box, argv, nil, prepareTimeout, io.Discard)
	if err != nil {
		return fmt.Errorf("prepare output directory %s: %w", r.opts.OutputPath, err)
	}
	if code != 0 {
		return fmt.Errorf("prepare output directory %s: %w", r.opts.OutputPath, fanout.ExitErrorWithStderr(code, stderr))
	}
	return nil
}

// upload streams one input into the sandbox as a tar archive on stdin.
func (r *runner) upload(ctx context.Context, s *Sandbox, in Input) (fanout.TarResult, error) {
	destDir, fileName := in.Remote, ""
	if !in.isDir {
		destDir, fileName = path.Dir(in.Remote), path.Base(in.Remote)
	}
	pr, pw := io.Pipe()
	resC := make(chan fanout.TarResult, 1)
	go func() {
		res, err := fanout.WriteTar(pw, in.Local, fileName)
		resC <- res
		_ = pw.CloseWithError(err)
	}()

	uctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", uploadScript, "modalbox-run-input", destDir})
	code, stderr, err := fanout.ExecWithStdin(uctx, r.deps.Lifecycle, s.Box, argv, nil, transferTimeout, pr, io.Discard)
	_ = pr.CloseWithError(io.ErrClosedPipe) // unblock the archiver if the exec ended early
	res := <-resC
	if err != nil {
		return res, err
	}
	if code != 0 {
		return res, fanout.ExitErrorWithStderr(code, stderr)
	}
	return res, nil
}

// baseEnv is the environment every command run sees.
func (r *runner) baseEnv(s *Sandbox) map[string]string {
	return map[string]string{
		"MODALBOX_RUN_ID":    r.opts.RunID,
		"MODALBOX_RUN_INDEX": fmt.Sprint(s.Index),
		"MODALBOX_RUN_COUNT": fmt.Sprint(r.res.Count),
		"MODALBOX_RUN_NAME":  s.Name,
		"MODALBOX_INPUT":     r.opts.inputDir,
		"MODALBOX_OUTPUT":    r.opts.OutputPath,
	}
}

// runOnce is per-sandbox mode: the command runs once, then the output is
// collected into <collect>/<run id>/<sandbox name>.
func (r *runner) runOnce(ctx context.Context, s *Sandbox) {
	r.console.Progressf("[%s] running in %s", s.Name, r.opts.Workdir)
	hold := func() { r.hold(s, nil) }
	start := time.Now()
	code, started, err := fanout.StreamCommand(ctx, r.deps.Lifecycle, s.Box, core.DevArgv(r.opts.Workdir, r.opts.Command),
		r.baseEnv(s), r.opts.Timeout, fanout.Hooks{Exited: hold}, r.console.LiveWriter(s.Name), r.console.StderrWriter(s.Name))
	s.Ran = started
	s.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		s.CommandError = err.Error()
		r.console.Progressf("[%s] %s", s.Name, s.CommandError)
	} else {
		s.ExitCode = &code
		r.console.Progressf("[%s] exited %d after %s", s.Name, code, fanout.FormatDuration(time.Duration(s.DurationMS)*time.Millisecond))
	}
	if r.collectRoot == "" || !started || fanout.IsInterrupted(err) {
		return
	}
	hold() // also after a timeout
	c := r.collect(ctx, s, s.Name)
	s.Output, s.CollectNote, s.CollectError = c.output, c.note, c.err
	if c.unsaved {
		r.keepOutput(ctx, s, nil)
	} else {
		r.deps.Live.Release(s.Name)
	}
}

// unsaved describes the output, of item it if not nil, that is in s.
func (r *runner) unsaved(s *Sandbox, it *fanout.Item) *fanout.Unsaved {
	u := fanout.NewUnsaved(s.Name, r.opts.OutputPath)
	if it != nil {
		index := it.Index
		u.Item = &index
	}
	return u
}

// hold tells others that s must not be removed: a command has finished, and its
// output is yet to be collected.
func (r *runner) hold(s *Sandbox, it *fanout.Item) {
	if r.collectRoot != "" {
		r.deps.Live.Hold(s.Name, r.unsaved(s, it))
	}
}

// keepOutput records that output, of item it if not nil, exists only in s and
// will not be copied.
func (r *runner) keepOutput(ctx context.Context, s *Sandbox, it *fanout.Item) {
	s.Unsaved = r.unsaved(s, it)
	why, of := s.CollectError, ""
	if it != nil {
		why, of = it.CollectError, fmt.Sprintf(" of item #%d", it.Index)
	}
	_ = r.deps.Store.LogEvent(context.WithoutCancel(ctx), s.Name, types.EventError, fmt.Sprintf("output%s in %s could not be copied: %s", of, r.opts.OutputPath, why))
}

// runWorker is items mode: take items from the shared queue until none is
// left for this sandbox, or until output cannot be copied: the next item would
// destroy it.
func (r *runner) runWorker(ctx context.Context, s *Sandbox) {
	q := r.queue
	q.Join(s.Name)
	defer q.Leave(s.Name)
	width := len(fmt.Sprint(len(q.Items()) - 1))

	for first := true; ; first = false {
		it, ok := q.Next(ctx, s.Name)
		if !ok {
			return
		}
		label := fmt.Sprintf("%s #%d", s.Name, it.Index)
		att := fanout.Attempt{Sandbox: s.Name}
		start := time.Now()

		var code int
		var started bool
		var err error
		if !first {
			err = r.cleanOutput(ctx, s)
		}
		if err == nil {
			env := r.baseEnv(s)
			env["MODALBOX_ITEM"] = it.Value
			env["MODALBOX_ITEM_INDEX"] = fmt.Sprint(it.Index)
			argv := make([]string, len(r.opts.Command))
			for i, a := range r.opts.Command {
				// A recipe's script takes the item from MODALBOX_ITEM: a {}
				// in it is code, such as an empty dict.
				if !r.opts.batchCommand {
					a = strings.ReplaceAll(a, "{}", it.Value)
				}
				argv[i] = a
			}
			r.console.Progressf("[%s] item %q", label, it.Value)
			code, started, err = fanout.StreamCommand(ctx, r.deps.Lifecycle, s.Box, core.DevArgv(r.opts.Workdir, argv),
				env, r.opts.Timeout, fanout.Hooks{Started: func() { q.Started(it) }, Exited: func() { r.hold(s, it) }}, r.console.LiveWriter(label), r.console.StderrWriter(label))
		}
		att.DurationMS = time.Since(start).Milliseconds()

		switch {
		case ctx.Err() != nil && (!started || fanout.IsInterrupted(err)):
			att.Error = fanout.ErrInterrupted
			q.Interrupt(it, att)
			return
		case ctx.Err() != nil:
			// The command was over before the interrupt. Nobody will try the
			// item again, so what it left behind counts even if it failed.
			q.Stop()
		case !started && !r.healthy(ctx, s):
			// The sandbox cannot run commands any more (ended, idled out,
			// hit --max-runtime): hand the item back without using a retry.
			att.Error = err.Error()
			q.Release(it, att)
			s.Retired = err.Error()
			r.console.Progressf("[%s] cannot run commands (%v); this sandbox stops taking items and item #%d goes back to the queue", s.Name, err, it.Index)
			return
		}

		if err != nil {
			att.Error = err.Error()
		} else {
			att.ExitCode = &code
		}
		ok = err == nil && code == 0
		final := q.Finish(it, att, ok)
		dur := fanout.FormatDuration(time.Duration(att.DurationMS) * time.Millisecond)
		switch {
		case ok:
			s.ItemsDone++
			r.console.Progressf("[%s] done after %s", label, dur)
		default:
			s.ItemsFailed++
			what := att.Error
			if what == "" {
				what = fmt.Sprintf("exit %d", code)
			}
			if final {
				r.console.Progressf("[%s] failed (%s) after %s; no retries left", label, what, dur)
			} else {
				r.console.Progressf("[%s] failed (%s) after %s; re-queued", label, what, dur)
			}
		}
		if final && started && r.collectRoot != "" {
			r.hold(s, it) // also after a timeout
			c := r.collect(ctx, s, itemLabel(it, width))
			it.Output, it.CollectNote, it.CollectError = c.output, c.note, c.err
			if c.unsaved {
				r.keepOutput(ctx, s, it)
				r.console.Progressf("[%s] takes no more items, because the next one would replace the output of item #%d", s.Name, it.Index)
				return
			}
		}
		r.deps.Live.Release(s.Name)
	}
}

// healthy reports whether the sandbox can still run a trivial command, to
// tell a broken sandbox from a command that could not start.
func (r *runner) healthy(ctx context.Context, s *Sandbox) bool {
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	code, _, err := fanout.ExecCapture(pctx, r.deps.Lifecycle, s.Box, []string{"true"}, nil, probeTimeout, io.Discard)
	return err == nil && code == 0
}

var slugUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// itemLabel is the collect directory name of an item: item-<index>-<slug>.
func itemLabel(it *fanout.Item, width int) string {
	slug := slugUnsafe.ReplaceAllString(it.Value, "_")
	slug = strings.Trim(slug, "._-")
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "._-")
	}
	label := fmt.Sprintf("item-%0*d", width, it.Index)
	if slug != "" {
		label += "-" + slug
	}
	return label
}

// collected is how fetching an output directory ended.
type collected struct {
	output, note, err string
	// unsaved is set when the directory's contents may exist only in the
	// sandbox.
	unsaved bool
}

// errNoOutputDir means that there is nothing to collect or to lose.
var errNoOutputDir = errors.New("no output directory")

// collect fetches the output directory into <collect root>/<label>, trying
// again when the transfer breaks. Until it is complete it is in a temporary
// directory; if that never happens the most that arrived in one try is kept as
// <label>.partial.
func (r *runner) collect(ctx context.Context, s *Sandbox, label string) collected {
	dest := filepath.Join(r.collectRoot, label)
	var partial string // directory with the most that arrived so far
	var partialSize int64
	var res fanout.TarResult
	var changed bool

	transfer := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := os.Lstat(dest); err == nil {
			return fanout.Permanent(fmt.Errorf("%s already exists", dest))
		}
		tmp, err := os.MkdirTemp(r.collectRoot, "."+label+".tmp-*")
		if err != nil {
			return fanout.Permanent(fmt.Errorf("create directory in %s: %w", r.collectRoot, err))
		}
		res, changed, err = r.fetch(ctx, s, tmp)
		got := res.Files + res.Links + res.Dirs
		switch {
		case err == nil && got > 0:
			if err := os.Rename(tmp, dest); err == nil {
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
	err := fanout.RetryTransfer(ctx, r.deps.CollectBackoff, func(err error, wait time.Duration) {
		r.console.Progressf("[%s] copying the output failed (%v); trying again in %s", s.Name, err, wait)
	}, transfer)

	if err != nil {
		c := collected{err: err.Error(), unsaved: !errors.Is(err, errNoOutputDir)}
		if ctx.Err() != nil && !fanout.IsPermanent(err) {
			c.err = fanout.ErrInterrupted
		}
		if partial != "" {
			kept := dest + ".partial"
			if rerr := os.Rename(partial, kept); rerr != nil {
				c.err += fmt.Sprintf(" (and naming the partial output %s failed: %v)", kept, rerr)
			} else {
				c.err += fmt.Sprintf(" (partial output kept in %s)", kept)
			}
		}
		r.console.Progressf("[%s] collect failed: %s", s.Name, c.err)
		return c
	}
	if partial != "" {
		_ = os.RemoveAll(partial)
	}

	var c collected
	var notes []string
	if changed {
		notes = append(notes, "tar reported files that changed while being read")
	}
	if res.Skipped > 0 {
		notes = append(notes, fmt.Sprintf("skipped %d unsafe or special entries: %s", res.Skipped, strings.Join(res.Notes, "; ")))
	}
	if res.Files+res.Links+res.Dirs == 0 {
		r.console.Progressf("[%s] %s is empty; nothing collected", s.Name, r.opts.OutputPath)
		notes = append([]string{"no output files"}, notes...)
	} else {
		c.output = dest
		r.console.Progressf("[%s] collected %d file(s), %d bytes into %s", s.Name, res.Files, res.Bytes, dest)
		for _, n := range notes {
			r.console.Progressf("[%s] note: %s", s.Name, n)
		}
	}
	c.note = strings.Join(notes, "; ")
	return c
}

// fetch extracts the output directory into dir once. changed is set when files
// changed while tar read them.
func (r *runner) fetch(ctx context.Context, s *Sandbox, dir string) (res fanout.TarResult, changed bool, err error) {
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
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", collectScript, "modalbox-run-collect", r.opts.OutputPath})
	code, stderr, execErr := fanout.ExecCapture(cctx, r.deps.Lifecycle, s.Box, argv, nil, transferTimeout, pw)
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
