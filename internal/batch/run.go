package batch

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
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

	// archiverGrace is how long a failed upload waits for the reader of the local
	// files, which may know the reason but may also be stuck, for example on a
	// network disk, while the sandbox is billed.
	archiverGrace = 2 * time.Second
)

// prepareScript creates the output directory $1 and the input directory $2 if
// needed and empties the first. The second is there without --input too, so that
// a command can list $MODALBOX_INPUT and find it empty.
const prepareScript = `set -eu
out="$1"
mkdir -p -- "$out" "$2"
find "$out" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +`

// gzipProbe follows prepareScript when there are inputs to copy, and says on
// stderr whether they can be sent compressed. It has gzip unpack a short stream,
// because a custom image may have none or something else under that name. The exit
// status counts too: uploadGzipScript fails for a gzip that unpacks everything but
// reports a warning. If the answer is lost, the inputs are sent uncompressed.
const gzipProbe = `
if said="$(printf '` + gzippedProbe + `' | gzip -dc 2>/dev/null)" && [ "$said" = modalbox ]; then
	echo ` + hasGzip + ` >&2
fi`

// gzippedProbe is "modalbox" as a gzip stream, written for printf.
const gzippedProbe = `\037\213\010\000\000\000\000\000\002\377\313\315\117\111\314\111\312\257\000\000\055\234\035\342\010\000\000\000`

const hasGzip = "modalbox-has-gzip"

// uploadScript unpacks a tar stream from stdin into $1 (created if needed).
const uploadScript = `set -eu
mkdir -p -- "$1"
exec tar -x -f - -C "$1"`

// uploadGzipScript is uploadScript for a compressed stream. It does not use
// tar -z, which not every tar has. With pipefail it fails for a stream that was
// cut anywhere, also where tar alone sees nothing wrong.
const uploadGzipScript = `set -eu -o pipefail
mkdir -p -- "$1"
gzip -dc | tar -x -f - -C "$1"`

// collectScript writes the contents of $1 to stdout as a tar stream. It exits
// with exitNoOutputDir if there is no such directory, which GNU tar never does:
// it uses 1 for "some files changed while being read" and 2 for errors.
const collectScript = `set -eu
[ -e "$1" ] || [ -L "$1" ] || { echo "output directory $1 does not exist" >&2; exit 3; }
cd -- "$1" 2>/dev/null || { echo "output directory $1 cannot be opened" >&2; exit 4; }
exec tar -c -f - .`

const exitNoOutputDir = 3

// Deps are the collaborators Run, Fork, and Prepare need; tests substitute fakes.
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
	// RunsDir is where Run saves its logs, in a directory named after the run id.
	// Empty saves none. The record of the run goes to Store, if that is a
	// types.RunStore.
	RunsDir string
	// WatchInterval overrides defaultWatchInterval.
	WatchInterval time.Duration
	// LockDir is where Run locks its run, so that no other process continues it
	// meanwhile (see core.LockDir). Empty takes no lock and rules out
	// Options.Resume.
	LockDir string
}

func (d *Deps) fillDefaults() {
	if d.WatchInterval <= 0 {
		d.WatchInterval = defaultWatchInterval
	}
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
	deps      Deps
	opts      Options
	console   *fanout.Console
	fleet     *fanout.Fleet
	queue     *fanout.Queue
	res       *Result
	collector Collector // nil without CollectDir
	logs      *runLogs  // nil without Deps.RunsDir
	history   *history  // nil if Deps.Store keeps none
	// template makes the create options of a replacement; see replace.
	template types.CreateOpts

	mu sync.Mutex // guards res.Sandboxes while sandboxes work
}

// Run creates the sandboxes, runs the work, collects outputs, and applies
// opts.After to each sandbox as soon as its work is over, except that a sandbox
// whose output could not be copied is paused instead of removed. A sandbox that
// Modal took away is replaced, up to MaxReplacementsPerSlot times. Cancelling ctx
// stops the commands and copies, and still tears every sandbox down before Run
// returns; output of a finished command that was not copied by then is kept in
// the same way.
//
// The error is non-nil unless every sandbox was created, every command or item
// succeeded, and collection and teardown worked. The Result is non-nil
// whenever the run got as far as creating sandboxes, also with an error; it is
// nil when the options were invalid or the source image or recipe snapshot
// could not be produced.
//
// From then on the run is on record in deps.Store and its logs are kept in
// deps.RunsDir. Neither can make a run fail.
//
// With opts.Resume it does only what that run has not done, and the Result has
// both. If nothing is left, it creates no sandbox and no record.
func Run(ctx context.Context, deps Deps, opts Options) (*Result, error) {
	deps.fillDefaults()
	var cont *continuation
	if opts.Resume = strings.TrimSpace(opts.Resume); opts.Resume != "" {
		c, release, err := loadContinuation(ctx, deps, opts.Resume)
		if err != nil {
			return nil, err
		}
		defer release()
		if c.left() == 0 {
			return c.nothingLeft(), nil
		}
		if opts, err = c.options(opts); err != nil {
			return nil, err
		}
		if c.parent.Spec.Image == "" {
			deps.BaseOpts.Image = "" // not configured at the time
		}
		cont = c
	}
	if err := opts.Normalize(); err != nil {
		return nil, err
	}
	startedAt := time.Now()

	indexes := make([]int, opts.Count)
	for i := range indexes {
		indexes[i] = i
	}
	if cont != nil && opts.items == nil {
		indexes = cont.indexes
	}
	runID, names, err := allocateNames(ctx, deps.Store, deps.NewRunID, opts, indexes)
	if err != nil {
		return nil, err
	}
	opts.RunID = runID
	if deps.LockDir != "" {
		release, err := lockRun(deps.LockDir, runID)
		if err != nil {
			return nil, err
		}
		defer release()
	}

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
		m := fanout.NewMember(indexes[i], name, resolved)
		members = append(members, m)
		sandboxes = append(sandboxes, &Sandbox{Member: m})
	}
	first := members[0].Opts

	console := fanout.NewConsole(deps.Out, deps.ErrOut, opts.JSON)
	r := &runner{deps: deps, opts: opts, console: console}
	if opts.items != nil {
		var done map[int]*fanout.Item
		if cont != nil {
			done = cont.doneItems
		}
		r.queue = fanout.ContinueQueue(opts.items, opts.Retries, done)
	}
	collectRoot := ""
	if opts.CollectDir != "" {
		// Before anything is billed: the results need a place to go to.
		collectRoot = filepath.Join(opts.CollectDir, runID)
		if cont != nil {
			collectRoot = cont.parent.Spec.CollectDir // all outputs in one place
		}
		_, statErr := os.Stat(collectRoot)
		if err := os.MkdirAll(collectRoot, 0o755); err != nil {
			return nil, fmt.Errorf("create collect directory: %w", err)
		}
		r.collector = &tarCollector{deps: deps, console: console, collectRoot: collectRoot}
		defer func() {
			if r.res == nil && statErr != nil {
				_ = os.Remove(collectRoot) // the run did not start; only if empty
			}
		}()
	}
	if deps.RunsDir != "" {
		if r.logs, err = openRunLogs(deps.RunsDir, runID, console); err != nil {
			console.Progressf("Warning: the logs of this run are not saved: %v", err)
		}
		defer func() {
			if r.res == nil {
				r.logs.discard()
			} else {
				r.logs.close()
			}
		}()
	}
	if cont != nil {
		cont.report(ctx, deps.Store, console)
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
		template.Image, template.ImageBuild = imageID, types.ImageBuild{}
	}
	r.template = template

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
		CollectDir:        collectRoot,
		LogDir:            r.logs.path(),
		Inputs:            opts.inputs,
		Tags:              first.Tags,
		EstHourlyUSD:      hourly,
		BilledCostCommand: fanout.BilledCostCommand(fanout.TagRun, runID),
		Sandboxes:         sandboxes,
	}
	if opts.recipe != nil {
		r.res.Recipe = opts.recipe.Name
	}
	var doneLogs map[int]string
	if cont != nil {
		r.res.ParentRunID, r.res.Skipped, r.res.From = cont.parent.ID, cont.done(), cont.parent.Spec.From
		r.res.Sandboxes = cont.withDone(sandboxes)
		doneLogs = cont.adoptLogs(r.logs)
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
	r.history = startHistory(ctx, deps.Store, console, r.queue, r.record(startedAt), doneLogs)
	stopNotice := context.AfterFunc(ctx, func() {
		console.Progressf("Interrupted: stopping commands, letting in-flight creates finish (up to %s), and applying --after=%s to every sandbox...%s", deps.InterruptGrace, opts.After, keepNote)
		if r.queue != nil {
			r.queue.Stop()
		}
		r.history.interrupted()
	})
	defer stopNotice()

	bySandbox := make(map[*fanout.Member]*Sandbox, len(sandboxes))
	for _, s := range sandboxes {
		bySandbox[s.Member] = s
	}
	r.fleet.Create(ctx, func(m *fanout.Member) {
		for s := bySandbox[m]; s != nil; s = r.replace(ctx, s) {
			r.work(ctx, s)
			r.fleet.ApplyAfterOne(ctx, s.Member, opts.After)
		}
	})
	members = r.fleet.Members // with the replacements
	slices.SortStableFunc(r.res.Sandboxes, func(a, b *Sandbox) int { return a.Index - b.Index })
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
	reportUnsavedCopyHints(console, members, "output")
	if prep != nil && prep.Cached && !res.Interrupted && noneCreated(members) {
		console.Progressf("No sandbox could be created from the saved snapshot %s. If Modal no longer has its image %s, prepare the recipe again with --rebuild.", prep.SnapshotID, prep.ImageID)
	}
	if cont != nil && imageID != "" && !res.Interrupted && noneCreated(members) {
		console.Progressf("No sandbox could be created from %s, which run %s started from. If Modal no longer has this image, start a new run instead.", imageID, cont.parent.ID)
	}
	r.logs.note("Run %s ended (%s) after %s", runID, runStatus(res), fanout.FormatDuration(time.Since(startedAt)))
	for _, p := range res.Problems {
		r.logs.note("  problem: %s", p)
	}
	r.history.finish(res)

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
	return fmt.Sprintf(" After %s, Modal pauses such a sandbox if it is persistent (sx-), and otherwise ends it.", after)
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
		left := len(opts.items)
		if opts.cont != nil {
			left = opts.cont.left()
		}
		work = fmt.Sprintf("%s over %s, retries=%d", fanout.Plural(left, "item", "items"), fanout.Plural(len(names), "worker", "workers"), opts.Retries)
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
		console.Progressf("%s", opts.recipe.Heading())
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

// allocateNames picks a run id that is not in the run history and whose sandbox
// names are all free (a generated id is regenerated on the unlikely collision).
// The sandboxes are those with the given indexes.
func allocateNames(ctx context.Context, st types.Store, gen func() (string, error), opts Options, indexes []int) (string, []string, error) {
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
	history, _ := st.(types.RunStore)
	for attempt := 0; attempt < 5; attempt++ {
		runID := opts.RunID
		if runID == "" {
			if runID, err = gen(); err != nil {
				return "", nil, fmt.Errorf("generate run id: %w", err)
			}
		}
		names := make([]string, len(indexes))
		free := true
		for i, index := range indexes {
			names[i] = sandboxName(opts.BaseName, runID, index)
			for n := 1; n <= MaxReplacementsPerSlot; n++ {
				free = free && !existing[replacementName(opts.BaseName, runID, index, n)]
			}
			if err := types.ValidateBoxName(names[i]); err != nil {
				return "", nil, fmt.Errorf("sandbox name %q: %w", names[i], err)
			}
			free = free && !existing[names[i]]
		}
		if history != nil && free {
			if _, err := history.GetRun(ctx, runID); err == nil {
				if opts.RunID != "" {
					return "", nil, fmt.Errorf("%w: run %s is already in the history (see `modalbox run show %s`)", types.ErrInvalidConfig, runID, runID)
				}
				free = false
			}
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
	work, stop := r.watch(ctx, s)
	defer stop()
	if err := r.prepare(work, s); err != nil {
		s.PrepareError = err.Error()
		if ctx.Err() == nil {
			// After a lost input, another exec would only wait for the same
			// connection, while the sandbox is billed.
			if info, _ := r.checkEnded(ctx, s, !fanout.IsInputLost(err)); info != nil {
				s.PrepareError = info.Summary()
				s.wantsReplacement = info.IsInfrastructureLoss() || r.queue != nil && info.ShouldReplaceWorker()
			}
		}
		if ctx.Err() != nil && s.end == nil {
			s.PrepareError = fanout.ErrInterrupted
		}
		r.console.Progressf("[%s] prepare failed: %s", s.Name, s.PrepareError)
		return
	}
	if r.queue == nil {
		r.runOnce(ctx, work, s)
		return
	}
	r.runWorker(ctx, work, s)
}

// prepare empties the output directory and copies the inputs in.
func (r *runner) prepare(ctx context.Context, s *Sandbox) error {
	script := prepareScript
	if len(r.opts.inputs) > 0 {
		script += gzipProbe // here, because an exec of its own is another round trip
	}
	said, err := r.runPrepareScript(ctx, s, script)
	if err != nil {
		return err
	}
	compress := strings.Contains(said, hasGzip)
	for _, in := range r.opts.inputs {
		start := time.Now()
		res, err := r.upload(ctx, s, in, compress)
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
	_, err := r.runPrepareScript(ctx, s, prepareScript)
	return err
}

// runPrepareScript runs prepareScript, or a script that starts with it, and
// returns its stderr.
func (r *runner) runPrepareScript(ctx context.Context, s *Sandbox, script string) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", script, "modalbox-run-prepare", r.opts.OutputPath, r.opts.inputDir})
	code, stderr, err := fanout.ExecCapture(pctx, r.deps.Lifecycle, s.Box, argv, nil, prepareTimeout, io.Discard)
	if err != nil {
		return "", fmt.Errorf("prepare output directory %s: %w", r.opts.OutputPath, err)
	}
	if code != 0 {
		return "", fmt.Errorf("prepare output directory %s: %w", r.opts.OutputPath, fanout.ExitErrorWithStderr(code, stderr))
	}
	return stderr, nil
}

// writeInput is fanout.WriteTar, through gzip if compress is set. It uses the
// fastest level for every file: what does not get smaller, such as a JPEG, costs
// next to nothing (see NOTES.md, section 6). After an error the gzip stream has no
// end, so that the other side cannot take it for complete.
func writeInput(w io.Writer, local, fileName string, compress bool) (fanout.TarResult, error) {
	if !compress {
		return fanout.WriteTar(w, local, fileName)
	}
	// gzip writes a few hundred bytes at a time, and each write to w may be a
	// round trip (see stream.WrapExecStdin).
	bw := bufio.NewWriterSize(w, 64<<10)
	zw, err := gzip.NewWriterLevel(bw, gzip.BestSpeed)
	if err != nil {
		return fanout.TarResult{}, err
	}
	res, err := fanout.WriteTar(zw, local, fileName)
	if err != nil {
		return res, err
	}
	if err := zw.Close(); err != nil {
		return res, err
	}
	return res, bw.Flush()
}

var archiveInput = writeInput // replaced by a test

// upload streams one input into the sandbox as a tar archive on stdin,
// compressed if compress is set, which needs gzip there.
func (r *runner) upload(ctx context.Context, s *Sandbox, in Input, compress bool) (fanout.TarResult, error) {
	destDir, fileName := in.Remote, ""
	if !in.isDir {
		destDir, fileName = path.Dir(in.Remote), path.Base(in.Remote)
	}
	pr, pw := io.Pipe()
	var res fanout.TarResult
	var readErr error
	written := make(chan struct{})
	archive := archiveInput
	go func() {
		defer close(written)
		res, readErr = archive(pw, in.Local, fileName, compress)
		_ = pw.CloseWithError(readErr)
	}()

	uctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	script := uploadScript
	if compress {
		script = uploadGzipScript
	}
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", script, "modalbox-run-input", destDir})
	code, stderr, err := fanout.ExecWithStdin(uctx, r.deps.Lifecycle, s.Box, argv, nil, transferTimeout, pr, io.Discard)
	_ = pr.CloseWithError(io.ErrClosedPipe) // unblock the archiver if the exec ended early
	var stuck <-chan time.Time
	if err != nil || code != 0 {
		stuck = time.After(archiverGrace)
	}
	select {
	case <-written:
	case <-stuck:
		if err == nil {
			err = fanout.ExitErrorWithStderr(code, stderr)
		}
		return fanout.TarResult{}, err // res still belongs to the archiver
	}
	if readErr != nil && !errors.Is(readErr, io.ErrClosedPipe) {
		// Reading the input failed here. The box saw only a stream that stops,
		// and its complaint about that would hide the reason.
		return res, readErr
	}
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
		"MODALBOX_RUN_COUNT": fmt.Sprint(r.opts.Count),
		"MODALBOX_RUN_NAME":  s.Name,
		"MODALBOX_INPUT":     r.opts.inputDir,
		"MODALBOX_OUTPUT":    r.opts.OutputPath,
	}
}

// runOnce is per-sandbox mode: the command runs once, then the output is
// collected into <collect>/<run id>/<sandbox name>. If Modal takes the sandbox away
// while the command runs, another one is to run it again from the start. work is the
// context from watch.
func (r *runner) runOnce(ctx, work context.Context, s *Sandbox) {
	r.console.Progressf("[%s] running in %s", s.Name, r.opts.Workdir)
	hold := func() { r.hold(s, nil) }
	log := r.logs.command(SandboxLogFile(s.Name))
	start := time.Now()
	code, started, err := r.stream(ctx, work, s, r.opts.Command, r.baseEnv(s), fanout.Hooks{Exited: hold}, log, s.Name)
	s.Ran = started
	s.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		s.CommandError = err.Error()
		r.console.Progressf("[%s] %s", s.Name, s.CommandError)
	} else {
		s.ExitCode = &code
		r.console.Progressf("[%s] exited %d after %s", s.Name, code, fanout.FormatDuration(time.Duration(s.DurationMS)*time.Millisecond))
	}
	var info *types.TerminationInfo
	if ctx.Err() == nil && (err != nil || code != 0) {
		info, _ = r.checkEnded(ctx, s, looksLost(started, code, err))
	}
	log.end(err, info)
	if info != nil {
		s.CommandError = info.Summary()
		r.console.Progressf("[%s] the sandbox has ended: %s", s.Name, s.CommandError)
		s.wantsReplacement = info.IsInfrastructureLoss()
		if s.wantsReplacement && r.canReplace(ctx, s) {
			r.deps.Live.Release(s.Name) // it is all done again
			return
		}
	}
	if r.collector == nil || !started || fanout.IsInterrupted(err) {
		return
	}
	hold() // also after a timeout
	c := r.collect(ctx, work, s, s.Name)
	s.Output, s.CollectNote, s.CollectError = c.Path, c.Note, c.Err
	if c.Unsaved {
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
	if r.collector != nil {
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
// destroy it. It also stops when the sandbox has ended, and then says in s whether
// another one may take its place. work is the context from watch.
func (r *runner) runWorker(ctx, work context.Context, s *Sandbox) {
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
		logFile := itemLogFile(itemLabel(it, width))
		log := r.logs.command(logFile)
		if log != nil {
			log.mark("attempt %d on %s", len(it.Attempts)+1, s.Name)
			r.history.setItemLog(it.Index, logFile)
		}
		r.history.saveItem(it, "")
		start := time.Now()

		var code int
		var started bool
		var err error
		if !first {
			err = r.cleanOutput(work, s)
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
			code, started, err = r.stream(ctx, work, s, argv, env, fanout.Hooks{Started: func() { q.Started(it) }, Exited: func() { r.hold(s, it) }}, log, label)
		}
		att.DurationMS = time.Since(start).Milliseconds()
		if err != nil {
			att.Error = err.Error()
		} else {
			att.ExitCode = &code
		}

		var info *types.TerminationInfo
		var ended bool
		if ctx.Err() == nil && (err != nil || code != 0) {
			info, ended = r.checkEnded(ctx, s, looksLost(started, code, err))
		}
		if info != nil {
			att.TerminationReason, att.Error = info.Code(), info.Summary()
		}
		log.end(err, info) // before another worker can take the item and add to the file

		switch {
		case ctx.Err() != nil && (!started || fanout.IsInterrupted(err)):
			att.Error = fanout.ErrInterrupted
			q.Interrupt(it, att)
			r.history.saveItem(it, "")
			return
		case ctx.Err() != nil:
			// The command was over before the interrupt. Nobody will try the
			// item again, so what it left behind counts even if it failed.
			q.Stop()
		case ended && (!started || info.IsInfrastructureLoss()):
			// Not the item's fault: hand it back without using a retry. What a
			// command that was cut short has written is not worth keeping.
			q.Release(it, att)
			r.history.saveItem(it, "")
			r.deps.Live.Release(s.Name)
			r.retire(s, att.Error)
			r.console.Progressf("[%s] cannot run commands any more (%s); this sandbox stops taking items and item #%d goes back to the queue", s.Name, att.Error, it.Index)
			return
		}

		ok = err == nil && code == 0
		final := q.Finish(it, att, ok)
		collect := final && started && r.collector != nil
		if collect {
			// Not done yet: if modalbox is killed now, the output is lost.
			r.history.saveItem(it, types.RunItemCollecting)
		} else {
			r.history.saveItem(it, "")
		}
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
		if collect {
			r.hold(s, it) // also after a timeout
			c := r.collect(ctx, work, s, itemLabel(it, width))
			q.Collected(it, c.Path, c.Note, c.Err)
			r.history.saveItem(it, "")
			if c.Unsaved {
				r.keepOutput(ctx, s, it)
				if s.end != nil {
					r.retire(s, s.end.Summary())
				}
				r.console.Progressf("[%s] takes no more items, because the next one would replace the output of item #%d", s.Name, it.Index)
				return
			}
		}
		r.deps.Live.Release(s.Name)
		if ended {
			why := att.Error
			if why == "" {
				why = fmt.Sprintf("exit %d", code)
			}
			r.retire(s, why)
			r.console.Progressf("[%s] cannot run commands any more (%s); this sandbox stops taking items", s.Name, why)
			return
		}
	}
}

// retire records that s has stopped taking items because its sandbox has ended,
// and asks for another one unless the reason speaks against it.
func (r *runner) retire(s *Sandbox, why string) {
	s.Retired = why
	s.wantsReplacement = s.end.ShouldReplaceWorker()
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

// errNoOutputDir means that there is nothing to collect or to lose.
var errNoOutputDir = errors.New("no output directory")

// reportUnsavedCopyHints repeats how to copy what only a sandbox that was not
// paused still has.
func reportUnsavedCopyHints(console *fanout.Console, members []*fanout.Member, what string) {
	for _, m := range members {
		if m.Unsaved != nil && m.Status != fanout.StatePaused {
			console.Progressf("[%s] Before removing it, copy its %s: %s", m.Name, what, m.Unsaved.CopyCommand)
		}
	}
}
