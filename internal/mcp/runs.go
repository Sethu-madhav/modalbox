package mcp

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
	"sync/atomic"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// maxActiveRuns and maxActiveSandboxes bound what one server can have
	// billing at a time: together, its runs get no more sandboxes than a
	// single `modalbox run`. A sandbox that prepares a recipe is extra.
	maxActiveRuns      = 3
	maxActiveSandboxes = batch.MaxCount

	maxFinishedRuns   = 20        // kept for status queries
	maxRunOutputBytes = 256 << 10 // kept per run
	defaultStopWait   = 5 * time.Minute
	stopRemoveTimeout = time.Minute
	// defaultKeepWait is how much longer the server stays when it stops while a
	// sandbox with the only copy of finished output is being paused.
	defaultKeepWait = types.PauseTimeout
)

// Run states.
const (
	runRunning   = "running"
	runStopping  = "stopping"
	runSucceeded = "succeeded"
	runFailed    = "failed"
	runCancelled = "cancelled"
)

// RunsConfig enables the modalbox_run tools; see WithRuns.
type RunsConfig struct {
	// Deps are used for every run. Out and ErrOut are ignored (a run's output
	// is kept in memory for modalbox_run_status), and SSHPubKey is filled in
	// from the server's PublicKeyProvider if empty.
	Deps batch.Deps
	// AllowedDirs are the directories runs may read inputs from and write
	// outputs to; see ResolveAllowedDirs.
	AllowedDirs []string
	// Unavailable, when set, is why this server cannot do runs.
	Unavailable error
	// Log receives a message when the server stops while runs are active.
	Log io.Writer
}

// WithRuns adds the tools that start, follow and stop runs. A run lives until
// it is done, cancelled, or the server stops: ServeStdio cancels all runs and
// waits for their sandboxes to be removed before it returns. Anything else
// that serves requests must call StopRuns itself.
func WithRuns(cfg RunsConfig) ServerOption {
	return func(s *Server) {
		if cfg.Log == nil {
			cfg.Log = io.Discard
		}
		if cfg.Deps.NewRunID == nil {
			cfg.Deps.NewRunID = fanout.NewRunID
		}
		s.runs = &runManager{cfg: cfg, paths: localPaths{dirs: cfg.AllowedDirs}, stopWait: defaultStopWait, keepWait: defaultKeepWait, stopping: make(chan struct{})}
	}
}

// runManager owns the runs of one server. Their contexts do not descend from
// any request's.
type runManager struct {
	cfg      RunsConfig
	paths    localPaths
	stopWait time.Duration
	keepWait time.Duration

	mu       sync.Mutex
	runs     []*managedRun // oldest first
	stopOnce sync.Once
	stopping chan struct{} // closed when the server is stopping
	wg       sync.WaitGroup
}

func (m *runManager) isStopping() bool {
	select {
	case <-m.stopping:
		return true
	default:
		return false
	}
}

// start registers and launches a run and returns at once.
func (m *runManager) start(deps batch.Deps, opts batch.Options, plan runPlan) (*managedRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isStopping() {
		return nil, errors.New("the server is stopping")
	}
	active, sandboxes := 0, 0
	for _, r := range m.runs {
		if !r.finished() {
			active++
			sandboxes += r.plan.Sandboxes
		}
	}
	if active >= maxActiveRuns {
		return nil, fmt.Errorf("%d runs are already active, the most this server allows; wait for one or cancel it", active)
	}
	if sandboxes+plan.Sandboxes > maxActiveSandboxes {
		return nil, fmt.Errorf("the active runs use %d sandboxes and this one needs %d; this server allows %d at a time", sandboxes, plan.Sandboxes, maxActiveSandboxes)
	}

	id, err := m.newRunID(deps.NewRunID, opts.CollectDir)
	if err != nil {
		return nil, err
	}
	opts.RunID = id
	opts.JSON = true // live stdout goes to ErrOut with the rest
	if opts.CollectDir != "" {
		plan.CollectDir = filepath.Join(opts.CollectDir, id)
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &managedRun{id: id, plan: plan, cancel: cancel, startedAt: time.Now(), done: make(chan struct{}), log: &outputLog{limit: maxRunOutputBytes}}
	r.boxes = trackBoxes(&deps)
	deps.Out, deps.ErrOut = io.Discard, r.log
	m.runs = append(m.runs, r)
	m.wg.Go(func() {
		defer cancel()
		res, err := batch.Run(ctx, deps, opts)
		r.finish(res, err, ctx.Err() != nil)
		m.forgetOld()
	})
	return r, nil
}

// newRunID picks an id that no run of this server has and whose collect
// directory does not exist yet, so a run only ever writes into a new one.
func (m *runManager) newRunID(gen func() (string, error), collectDir string) (string, error) {
	for range 10 {
		id, err := gen()
		if err != nil {
			return "", fmt.Errorf("generate run id: %w", err)
		}
		if m.find(id) != nil {
			continue
		}
		if collectDir != "" {
			if _, err := os.Lstat(filepath.Join(collectDir, id)); err == nil {
				continue
			}
		}
		return id, nil
	}
	return "", errors.New("could not find a free run id")
}

func (m *runManager) find(id string) *managedRun {
	for _, r := range m.runs {
		if r.id == id {
			return r
		}
	}
	return nil
}

func (m *runManager) get(id string) (*managedRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.find(strings.TrimSpace(id)); r != nil {
		return r, nil
	}
	return nil, fmt.Errorf("no run %q in this server; it knows the runs it started itself, and the last %d finished ones", id, maxFinishedRuns)
}

func (m *runManager) list() []*managedRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*managedRun(nil), m.runs...)
}

// forgetOld drops the oldest finished runs beyond maxFinishedRuns.
func (m *runManager) forgetOld() {
	m.mu.Lock()
	defer m.mu.Unlock()
	finished := 0
	for _, r := range m.runs {
		if r.finished() {
			finished++
		}
	}
	kept := m.runs[:0]
	for _, r := range m.runs {
		if finished > maxFinishedRuns && r.finished() {
			finished--
			continue
		}
		kept = append(kept, r)
	}
	clear(m.runs[len(kept):])
	m.runs = kept
}

// beginStop refuses new runs and stops the active ones, without waiting.
//
// It removes their sandboxes itself instead of leaving that to batch.Run,
// which first waits for the interrupted commands: MCP clients typically give
// a server a few seconds between closing its stdin and killing it, and every
// sandbox still there at that point is billed until its max_runtime. It leaves
// alone those with finished output that is not copied yet: batch.Run pauses them.
// If the server is killed before that is done, such a sandbox goes on billing, but
// it stays on record and the log has said so, while removing it would destroy
// results that were paid for.
func (m *runManager) beginStop() {
	if m == nil {
		return
	}
	m.stopOnce.Do(func() {
		m.mu.Lock()
		close(m.stopping)
		var active []*managedRun
		for _, r := range m.runs {
			if !r.finished() {
				active = append(active, r)
			}
		}
		m.mu.Unlock()
		// The log can block if the client does not read it, so it comes second. A
		// pause, and with it the run, may be done by then; it is logged all the same.
		start := time.Now()
		for _, r := range active {
			r.stop()
			r.boxes.removeAll(&m.wg)
		}
		for _, r := range active {
			for _, k := range r.boxes.keptSince(start) {
				if k.pauseFailed {
					m.logKept(r, k)
					continue
				}
				fmt.Fprintf(m.cfg.Log, "[modalbox mcp] run %s: %s has the only copy of finished output and is being paused. If this server is killed first, it stays running and billed. Then save it with `modalbox pause %s`, or copy the output with: %s. %s\n", r.id, k.box.Name, k.box.Name, k.unsaved.CopyCommand, runtimeLimitNote(k.box))
			}
		}
	})
}

// waitStopped waits up to stopWait for beginStop to take effect, and keepWait
// longer if a sandbox is being paused to keep its output. It reports sandboxes
// that may still be running and those that were paused.
func (m *runManager) waitStopped() {
	if m == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	start := time.Now()
	wait := func(d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-done:
			return true
		case <-timer.C:
			return false
		}
	}
	if !wait(m.stopWait) && !(m.pausing() && wait(m.keepWait)) {
		fmt.Fprintf(m.cfg.Log, "[modalbox mcp] gave up waiting for runs to stop after %s\n", time.Since(start).Round(time.Second))
	}
	for _, r := range m.list() {
		if r.finished() && r.stopped.Load() {
			for _, s := range r.outcome.sandboxes {
				if s.UnsavedOutput != nil && s.Status == fanout.StatePaused {
					fmt.Fprintf(m.cfg.Log, "[modalbox mcp] run %s: %s is paused ($0/hr) and has the only copy of finished output. Copy it with: %s. Discard it with: %s\n", r.id, s.Name, s.UnsavedOutput.CopyCommand, s.UnsavedOutput.RemoveCommand)
				}
			}
		}
		kept := map[string]bool{}
		for _, k := range r.boxes.keeping() {
			kept[k.box.Name] = true
			m.logKept(r, k)
		}
		var left []string
		var boxes []*types.Box
		for _, b := range r.boxes.snapshot() {
			if b.EndedAt.IsZero() && !kept[b.Name] {
				left, boxes = append(left, b.Name), append(boxes, b.Box)
			}
		}
		if len(left) > 0 {
			fmt.Fprintf(m.cfg.Log, "[modalbox mcp] run %s: may still be running and billed: %s. Remove each with `modalbox rm NAME`, which can be repeated if it fails. %s\n", r.id, strings.Join(left, ", "), runtimeLimitNote(boxes...))
		}
	}
}

func (m *runManager) logKept(r *managedRun, k keptBox) {
	fmt.Fprintf(m.cfg.Log, "[modalbox mcp] run %s: %s is still running and billed, and has the only copy of finished output. Save it with `modalbox pause %s`, or copy the output with: %s. %s\n", r.id, k.box.Name, k.box.Name, k.unsaved.CopyCommand, runtimeLimitNote(k.box))
}

// runtimeLimitNote says what ends boxes that nobody removes.
func runtimeLimitNote(boxes ...*types.Box) string {
	for _, b := range boxes {
		if b.IsPersistent() {
			return "Modal pauses a persistent (sx-) sandbox at its maximum runtime, but does not remove it"
		}
	}
	return "Modal ends it at its maximum runtime"
}

// pausing reports whether a sandbox is yet to be paused to keep its output.
func (m *runManager) pausing() bool {
	for _, r := range m.list() {
		if r.finished() {
			continue
		}
		for _, k := range r.boxes.keeping() {
			if !k.pauseFailed {
				return true
			}
		}
	}
	return false
}

// StopRuns cancels every active run, removes its sandboxes and waits for that:
// at most a few minutes, or about half an hour if the disk of a sandbox with
// finished output has to be saved. No run can be started afterwards.
func (s *Server) StopRuns() {
	s.runs.beginStop()
	s.runs.waitStopped()
}

// managedRun is one run, active or finished.
type managedRun struct {
	id        string
	plan      runPlan
	cancel    context.CancelFunc
	startedAt time.Time
	done      chan struct{} // closed when outcome is set
	log       *outputLog
	boxes     *boxTracker

	stopped atomic.Bool
	outcome *runOutcome // set before done is closed
}

// runOutcome is what is kept of a finished run.
type runOutcome struct {
	state      string
	err        string
	finishedAt time.Time
	sandboxes  []sandboxView
	items      []itemView
	problems   []string
	cost       fanout.CostEstimate
	billedNote string
	running    []string
}

func (r *managedRun) finished() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *managedRun) stop() {
	r.stopped.Store(true)
	r.cancel()
}

// activeState is the state of a run that is not finished.
func (r *managedRun) activeState() string {
	if r.stopped.Load() {
		return runStopping
	}
	return runRunning
}

func (r *managedRun) finish(res *batch.Result, err error, cancelled bool) {
	now := time.Now()
	members := r.boxes.snapshot()
	o := &runOutcome{
		state:      runSucceeded,
		finishedAt: now,
		cost:       fanout.EstimateCost(members, now),
		billedNote: fanout.BilledCostNote(members),
		running:    r.boxes.running(),
	}
	switch {
	case err == nil:
	case cancelled:
		o.state = runCancelled
	default:
		o.state = runFailed
	}
	inResult := map[string]bool{}
	if res != nil {
		for _, s := range res.Sandboxes {
			inResult[s.Name] = true
			o.sandboxes = append(o.sandboxes, newSandboxView(s, now))
		}
		for _, it := range res.Items {
			o.items = append(o.items, newItemView(it))
		}
		o.problems = clipList(res.Problems, 20)
	} else if err != nil {
		o.err = clip(err.Error(), 4000)
	}
	for _, m := range members { // the sandbox that prepared the recipe
		if !inResult[m.Name] {
			o.sandboxes = append(o.sandboxes, liveSandboxView(m, now))
		}
	}
	r.outcome = o
	close(r.done)
}

// boxTracker follows the sandboxes a run creates, for status while batch.Run
// is still going and for removing them quickly when the server stops.
type boxTracker struct {
	remove func(ctx context.Context, box *types.Box, errOut io.Writer) error
	pause  func(ctx context.Context, box *types.Box) (*types.Box, error)
	live   *fanout.Live // knows which sandboxes have finished output

	mu       sync.Mutex
	boxes    []*trackedBox
	warnings []string // about the box the run starts from
}

type trackedBox struct {
	member fanout.Member // guarded by boxTracker.mu

	// keep is set once the sandbox is to be paused because it has the only copy
	// of an output, and stays set. removing is set while a removal is going on.
	keep, pauseFailed, removing bool // guarded by boxTracker.mu

	// unsaved is the output for which keep was set. Live forgets it once the
	// sandbox is paused.
	unsaved *fanout.Unsaved // guarded by boxTracker.mu

	removeMu  sync.Mutex // held while removing or pausing
	removed   bool       // guarded by removeMu
	removeErr error      // of the last removal; guarded by removeMu
}

// trackBoxes makes deps report to a new tracker. A deps.Remove that ends the
// sandbox through another client than deps.Lifecycle and then fails would leave
// the tracker believing that the sandbox still runs.
func trackBoxes(deps *batch.Deps) *boxTracker {
	t := &boxTracker{remove: deps.Remove, pause: deps.Pause, live: &fanout.Live{}}
	deps.Live = t.live
	st, lc := deps.Store, deps.Lifecycle
	before := deps.BeforeTeardown
	if before == nil {
		before = func(context.Context, *types.Box) {}
	}
	tracked := trackedLifecycle{terminateObserver: terminateObserver{lc, t.terminated}, store: st, boxes: t}
	if t.remove == nil {
		t.remove = func(ctx context.Context, b *types.Box, _ io.Writer) error {
			before(ctx, b)
			return boxops.Remove(ctx, b, st, tracked)
		}
	}
	if t.pause == nil {
		t.pause = func(ctx context.Context, b *types.Box) (*types.Box, error) {
			before(ctx, b)
			return boxops.Pause(ctx, b, st, tracked)
		}
	}
	deps.Lifecycle = tracked
	deps.Remove, deps.Pause = t.removeOnce, t.pauseToKeep
	return t
}

// terminateObserver reports to seen how each attempt to terminate a box ended.
// It is a types.BoxRemover: a wrapper that only embeds the client would hide that
// the client is one, and a box could be woken while it is being removed.
type terminateObserver struct {
	types.LifecycleClient
	seen func(latest *types.Box, err error)
}

func (o terminateObserver) Terminate(ctx context.Context, box *types.Box) error {
	err := o.LifecycleClient.Terminate(ctx, box)
	o.seen(box, err)
	return err
}

func (o terminateObserver) TerminateThen(ctx context.Context, box *types.Box, then func(latest *types.Box, err error) error) error {
	r, ok := o.LifecycleClient.(types.BoxRemover)
	if !ok {
		return then(box, o.Terminate(ctx, box))
	}
	return r.TerminateThen(ctx, box, func(latest *types.Box, err error) error {
		o.seen(latest, err)
		return then(latest, err)
	})
}

// PersistsTo implements types.BoxStatePersister.
func (o terminateObserver) PersistsTo(st types.Store) bool {
	return types.PersistsTo(o.LifecycleClient, st)
}

// InspectTermination implements types.SandboxStatusInspector. It returns nil if
// the client inside does not.
func (o terminateObserver) InspectTermination(ctx context.Context, box *types.Box) (*types.TerminationInfo, error) {
	return types.InspectTermination(ctx, o.LifecycleClient, box)
}

type trackedLifecycle struct {
	terminateObserver
	store types.Store
	boxes *boxTracker
}

// Snapshot keeps the warning about an outdated source box, which batch.Run only
// prints among the run's other output.
func (l trackedLifecycle) Snapshot(ctx context.Context, box *types.Box) (string, error) {
	imageID, err := l.LifecycleClient.Snapshot(ctx, box)
	if err == nil && box != nil {
		if w := boxops.SourceWarning(ctx, l.store, box.Name, strings.TrimSpace(imageID)); w != "" {
			l.boxes.mu.Lock()
			l.boxes.warnings = append(l.boxes.warnings, w)
			l.boxes.mu.Unlock()
		}
	}
	return imageID, err
}

func (l trackedLifecycle) Create(ctx context.Context, opts types.CreateOpts) (*types.Box, error) {
	box, err := l.LifecycleClient.Create(ctx, opts)
	if err == nil && box != nil {
		l.boxes.add(box)
	}
	return box, err
}

// terminated notes that a sandbox has ended, also if its record then stays.
func (t *boxTracker) terminated(box *types.Box, err error) {
	if box != nil && (err == nil || boxops.IsGone(err)) {
		t.ended(box.Name, fanout.StateRemoved)
	}
}

func (t *boxTracker) sourceWarnings() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.warnings...)
}

func (t *boxTracker) add(box *types.Box) {
	cp := *box
	cp.Status = types.StatusRunning
	t.mu.Lock()
	defer t.mu.Unlock()
	t.boxes = append(t.boxes, &trackedBox{member: fanout.Member{
		Name: cp.Name, SandboxID: cp.SandboxID, Status: fanout.StateRunning, Box: &cp,
		StartedAt: time.Now(), HourlyUSD: types.EstimateHourlyRate(&cp), UpperBound: types.EstimateIsUpperBound(&cp),
	}})
}

func (t *boxTracker) find(name string) *trackedBox {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, b := range t.boxes {
		if b.member.Name == name {
			return b
		}
	}
	return nil
}

func (t *boxTracker) ended(name, state string) {
	b := t.find(name)
	if b == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if b.member.EndedAt.IsZero() {
		b.member.EndedAt, b.member.Status = time.Now(), state
	}
}

// errOnlyCopy is why a sandbox is not removed.
var errOnlyCopy = errors.New("not removed: the sandbox has the only copy of finished output")

// startRemove marks b as being removed, unless it has the only copy of an output.
func (t *boxTracker) startRemove(b *trackedBox) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	b.removing = !b.keep && t.live.Unsaved(b.member.Name) == nil
	return b.removing
}

// removeOnce removes a sandbox unless that was already done, so that batch.Run
// and a stopping server can both ask for it. A failed attempt can be repeated.
// It refuses to remove one with the only copy of an output, whether that one was
// paused, is about to be, or could not be paused.
func (t *boxTracker) removeOnce(ctx context.Context, box *types.Box, errOut io.Writer) error {
	b := t.find(box.Name)
	if b == nil {
		return t.remove(ctx, box, errOut)
	}
	b.removeMu.Lock()
	defer b.removeMu.Unlock()
	if b.removed {
		return nil
	}
	if !t.startRemove(b) {
		return errOnlyCopy
	}
	b.removeErr = t.remove(ctx, box, errOut)
	b.removed = b.removeErr == nil
	if b.removed {
		t.ended(box.Name, fanout.StateRemoved)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	b.removing = false
	return b.removeErr
}

// pauseToKeep pauses a sandbox. Runs of this server always remove their
// sandboxes, except one whose output could not be copied.
func (t *boxTracker) pauseToKeep(ctx context.Context, box *types.Box) (*types.Box, error) {
	b := t.find(box.Name)
	if b == nil {
		return t.pause(ctx, box)
	}
	t.mu.Lock()
	b.keep, b.unsaved = true, t.live.Unsaved(box.Name)
	t.mu.Unlock()
	b.removeMu.Lock()
	defer b.removeMu.Unlock()
	t.mu.Lock()
	gone := b.member.Status == fanout.StateRemoved // also if the removal failed after that
	t.mu.Unlock()
	if gone {
		return nil, fmt.Errorf("%w, because the server is stopping", fanout.ErrAlreadyRemoved)
	}
	updated, err := t.pause(ctx, box)
	if err == nil {
		t.ended(box.Name, fanout.StatePaused)
		return updated, nil
	}
	t.mu.Lock()
	if errors.Is(err, types.ErrSandboxStopped) {
		b.keep, b.unsaved = false, nil // it has ended, and there is no disk to keep
	} else {
		b.pauseFailed = true
	}
	t.mu.Unlock()
	if b.removeErr != nil {
		err = fmt.Errorf("%w (the sandbox may be gone: the stopping server had tried to remove it: %w)", err, b.removeErr)
	}
	return nil, err
}

// removeAll starts removing every sandbox that is still running, except those
// with finished output that is not copied.
func (t *boxTracker) removeAll(wg *sync.WaitGroup) {
	for _, m := range t.snapshot() {
		if !m.EndedAt.IsZero() {
			continue
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), stopRemoveTimeout)
			defer cancel()
			_ = t.removeOnce(ctx, m.Box, io.Discard) // batch.Run tries again and reports it
		})
	}
}

// keptBox is a running sandbox with the only copy of an output.
type keptBox struct {
	box         *types.Box
	unsaved     *fanout.Unsaved
	pauseFailed bool
}

// keeping returns the running sandboxes that must not be removed.
func (t *boxTracker) keeping() []keptBox {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []keptBox
	for _, b := range t.boxes {
		if u := t.live.Unsaved(b.member.Name); u != nil && b.member.EndedAt.IsZero() && !b.removing {
			out = append(out, keptBox{box: b.member.Box, unsaved: u, pauseFailed: b.pauseFailed})
		}
	}
	return out
}

// keptSince returns what keeping does, and also the sandboxes that were paused
// for their output after start.
func (t *boxTracker) keptSince(start time.Time) []keptBox {
	out := t.keeping()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, b := range t.boxes {
		if b.unsaved != nil && b.member.Status == fanout.StatePaused && !b.member.EndedAt.Before(start) &&
			!slices.ContainsFunc(out, func(k keptBox) bool { return k.box == b.member.Box }) {
			out = append(out, keptBox{box: b.member.Box, unsaved: b.unsaved})
		}
	}
	return out
}

// snapshot returns copies of the tracked sandboxes.
func (t *boxTracker) snapshot() []*fanout.Member {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]*fanout.Member, 0, len(t.boxes))
	for _, b := range t.boxes {
		m := b.member
		out = append(out, &m)
	}
	return out
}

func (t *boxTracker) running() []string {
	var names []string
	for _, m := range t.snapshot() {
		if m.EndedAt.IsZero() {
			names = append(names, m.Name)
		}
	}
	return names
}

// outputLog keeps the last limit bytes of a run's output.
type outputLog struct {
	limit int

	mu      sync.Mutex
	buf     []byte
	dropped bool
}

func (l *outputLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	// Cut only now and then, so that not every write moves the buffer.
	if len(l.buf) > 2*l.limit {
		l.buf = append([]byte(nil), l.buf[len(l.buf)-l.limit:]...)
		if i := bytes.IndexByte(l.buf, '\n'); i >= 0 {
			l.buf = l.buf[i+1:]
		}
		l.dropped = true
	}
	return len(p), nil
}

// tail returns at most n lines and maxBytes bytes from the end, and whether
// there was more before them. Of a line rewritten with carriage returns, as
// progress bars do, only the last state is returned.
func (l *outputLog) tail(n, maxBytes int) (text string, more bool) {
	l.mu.Lock()
	data, more := string(l.buf), l.dropped
	l.mu.Unlock()
	lines := strings.Split(strings.TrimRight(data, "\n"), "\n")
	size, first := 0, len(lines)
	for first > 0 && len(lines)-first < n {
		line := strings.TrimRight(lines[first-1], "\r")
		if i := strings.LastIndexByte(line, '\r'); i >= 0 {
			line = line[i+1:]
		}
		line = clip(line, 1000)
		if size += len(line) + 1; size > maxBytes {
			break
		}
		first--
		lines[first] = line
	}
	return strings.Join(lines[first:], "\n"), more || first > 0
}

// clip shortens s to about n bytes without splitting a character.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

func clipList(list []string, n int) []string {
	out := make([]string, 0, min(len(list), n+1))
	for i, s := range list {
		if i == n {
			return append(out, fmt.Sprintf("... and %d more", len(list)-n))
		}
		out = append(out, clip(s, 500))
	}
	return out
}
