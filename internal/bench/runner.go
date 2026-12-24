package bench

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// cleanupTimeout bounds the terminate + state removal of one bench box. It runs
// on a context detached from the caller's cancellation.
const cleanupTimeout = 2 * time.Minute

// Deps are the collaborators of Run.
type Deps struct {
	Lifecycle types.LifecycleClient
	Store     types.Store
	Driver    SSHDriver
	// Progress receives one line per completed phase (stderr in the CLI).
	Progress io.Writer
	// TempDir is the parent of the transfer payload directory (default: OS temp dir).
	TempDir string
}

// Run executes the benchmark. It always returns a report (possibly partial)
// once options are valid, together with the first error that stopped it. Every
// sandbox it creates is terminated before Run returns, also on error, context
// cancellation and panic.
func Run(ctx context.Context, deps Deps, opts Options) (*Report, error) {
	opts = opts.withDefaults()
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if deps.Lifecycle == nil || deps.Store == nil || deps.Driver == nil {
		return nil, fmt.Errorf("%w: bench requires a lifecycle client, a store and an ssh driver", types.ErrInvalidConfig)
	}
	resolved, err := opts.resolveCreateOpts(BoxNamePrefix+"000000", "")
	if err != nil {
		return nil, err
	}
	progress := deps.Progress
	if progress == nil {
		progress = io.Discard
	}

	r := &runner{
		lc:       deps.Lifecycle,
		store:    deps.Store,
		driver:   deps.Driver,
		progress: progress,
		tempDir:  deps.TempDir,
		opts:     opts,
		mux:      deps.Driver.MuxSupported(),
		col:      newCollector(),
	}
	r.report = &Report{
		SchemaVersion:   SchemaVersion,
		StartedAt:       time.Now().UTC(),
		ModalboxVersion: opts.ModalboxVersion,
		Options: ReportOptions{
			Profile:        string(resolved.Profile),
			Runtime:        string(resolved.Runtime),
			GPU:            resolved.GPU,
			Image:          resolved.Image,
			IdleSecs:       resolved.IdleSecs,
			Runs:           opts.Runs,
			PayloadBytes:   opts.PayloadBytes,
			Warmup:         opts.Warmup,
			ConnectSamples: opts.ConnectSamples,
			ExecSamples:    opts.ExecSamples,
			RTTSamples:     opts.RTTSamples,
		},
		Mode:          ReportMode{Multiplexed: r.mux},
		RunsRequested: opts.Runs,
	}

	runErr := r.run(ctx)
	r.report.RunsCompleted = r.completed
	r.report.Phases = r.col.stats()
	if runErr != nil {
		r.report.Error = runErr.Error()
	}
	return r.report, runErr
}

type runner struct {
	lc       types.LifecycleClient
	store    types.Store
	driver   SSHDriver
	logMu    sync.Mutex // wakeContext logs from its own goroutine
	progress io.Writer
	tempDir  string
	opts     Options
	mux      bool
	col      *collector
	report   *Report

	completed   int
	payloadPath string
	payloadSum  [sha256.Size]byte
}

// boxGuard tracks one bench box so cleanup knows what exists.
type boxGuard struct {
	name            string
	box             *types.Box // as last known in this process; may be stale after a wake
	stored          bool       // saved to the store
	done            bool       // terminated and removed
	pauseSnapshotID string     // NoExpiry pause snapshot taken on a snapshot-backed run
}

func (r *runner) logf(format string, args ...any) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.progress, format+"\n", args...)
}

func (r *runner) run(ctx context.Context) error {
	o := r.opts
	r.logf("modalbox-bench: creates real, billed Modal sandboxes (profile %s, %d run(s)) and removes them when done; Ctrl-C stops and cleans up.",
		r.report.Options.Profile, o.Runs)

	rec := timing.NewRecorder()
	start := time.Now()
	if err := r.lc.CheckAuth(timing.WithRecorder(ctx, rec)); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	d := time.Since(start)
	r.col.addWithSubs("auth", d, rec.Phases())
	r.logf("auth %s", FormatDuration(d))

	if o.PayloadBytes > 0 {
		dir, err := os.MkdirTemp(r.tempDir, "mbb-payload-")
		if err != nil {
			return fmt.Errorf("create payload dir: %w", err)
		}
		defer os.RemoveAll(dir)
		if err := r.writePayload(dir); err != nil {
			return err
		}
	}

	if o.Warmup {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.runOnce(ctx, "[warmup]", true); err != nil {
			return fmt.Errorf("warmup: %w", err)
		}
	}
	for i := 1; i <= o.Runs; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.runOnce(ctx, fmt.Sprintf("[run %d/%d]", i, o.Runs), false); err != nil {
			return fmt.Errorf("run %d/%d: %w", i, o.Runs, err)
		}
		r.completed++
	}
	return nil
}

func (r *runner) writePayload(dir string) error {
	path := filepath.Join(dir, "payload.bin")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create payload: %w", err)
	}
	h := sha256.New()
	// Random bytes so ssh compression or dedup cannot flatter the throughput.
	if _, err := io.CopyN(io.MultiWriter(f, h), rand.Reader, r.opts.PayloadBytes); err != nil {
		_ = f.Close()
		return fmt.Errorf("write payload: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write payload: %w", err)
	}
	r.payloadPath = path
	copy(r.payloadSum[:], h.Sum(nil))
	return nil
}

// runOnce creates one box, measures it (unless warmup), and always removes it.
func (r *runner) runOnce(ctx context.Context, label string, warmup bool) (err error) {
	suffix, err := randomHex(3)
	if err != nil {
		return err
	}
	g := &boxGuard{name: BoxNamePrefix + suffix}
	host := types.SSHHostPrefix + g.name

	// Deferred so it also runs on panic and on every early return.
	defer func() {
		if g.done || g.box == nil {
			return
		}
		sandboxID := g.box.SandboxID
		if _, cerr := r.terminate(ctx, g, nil); cerr != nil {
			r.logf("%s cleanup FAILED: %v", label, cerr)
			err = errors.Join(err, cerr)
			return
		}
		r.logf("%s cleanup: terminated and removed %s (sandbox %s)", label, g.name, sandboxID)
	}()

	copts, err := r.opts.resolveCreateOpts(g.name, r.driver.PublicKey())
	if err != nil {
		return err
	}

	// 1. create
	rec := timing.NewRecorder()
	start := time.Now()
	box, err := r.lc.Create(timing.WithRecorder(ctx, rec), copts)
	createDur := time.Since(start)
	if box != nil {
		g.box = box
	}
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if box == nil {
		return errors.New("create: lifecycle returned no box")
	}
	if err := r.store.CreateBox(ctx, box); err != nil {
		return fmt.Errorf("create: save box state: %w", err)
	}
	g.stored = true
	r.noteSandbox(box)

	if warmup {
		r.logf("%s create %s (%s, not measured)", label, FormatDuration(createDur), g.name)
		d, err := r.terminate(ctx, g, nil)
		if err != nil {
			return fmt.Errorf("terminate: %w", err)
		}
		r.logf("%s terminate %s (not measured)", label, FormatDuration(d))
		return nil
	}
	r.col.addWithSubs("create", createDur, rec.Phases())
	r.logf("%s create %s (%s, sandbox %s)", label, FormatDuration(createDur), g.name, box.SandboxID)

	// 2-3. fresh connects to the running box
	if err := r.connectPhase(ctx, label, "ssh.first", host, 1); err != nil {
		return err
	}
	if err := r.connectPhase(ctx, label, "ssh.connect", host, r.opts.ConnectSamples); err != nil {
		return err
	}

	// 4. per-command cost over an established master
	if r.mux {
		if err := r.driver.OpenMaster(ctx, host); err != nil {
			return fmt.Errorf("open ssh control master: %w", err)
		}
		samples := make([]time.Duration, 0, r.opts.ExecSamples)
		for i := 0; i < r.opts.ExecSamples; i++ {
			d, err := r.driver.Exec(ctx, host)
			if err != nil {
				return fmt.Errorf("ssh.exec: %w", err)
			}
			r.col.add("", "ssh.exec", d)
			samples = append(samples, d)
		}
		r.logSamples(label, "ssh.exec", samples)
	}

	// 5. interactive round trips
	rtts, err := r.driver.RoundTrips(ctx, host, r.opts.RTTSamples)
	for _, d := range rtts {
		r.col.add("", "ssh.rtt", d)
	}
	if err != nil {
		return fmt.Errorf("ssh.rtt: %w", err)
	}
	r.logSamples(label, "ssh.rtt", rtts)

	// 6. transfers
	if r.opts.PayloadBytes > 0 {
		if err := r.transfers(ctx, label, host); err != nil {
			return err
		}
	}

	// 7. pause (master closed first so the pause does not wait on its drain)
	if r.mux {
		if err := r.driver.CloseMaster(ctx, host); err != nil {
			return fmt.Errorf("close ssh control master: %w", err)
		}
	}
	current := r.latestBox(ctx, g)
	rec = timing.NewRecorder()
	start = time.Now()
	updated, err := r.lc.Pause(timing.WithRecorder(ctx, rec), current)
	pauseDur := time.Since(start)
	if err != nil {
		return fmt.Errorf("pause: %w", err)
	}
	// Noted before it is saved, because the image exists either way.
	if updated != nil && !updated.IsPersistent() {
		g.pauseSnapshotID = strings.TrimSpace(updated.SnapshotImageID)
	}
	if updated, err = boxops.SavePaused(ctx, r.store, r.lc, current, updated); err != nil {
		return fmt.Errorf("pause: update box state: %w", err)
	}
	g.box = updated
	r.col.addWithSubs("pause", pauseDur, rec.Phases())
	r.logf("%s pause %s", label, FormatDuration(pauseDur))

	// 8. wake-on-connect: the headline number. An interrupt stops the run
	// before the wake starts, but not once it is in flight (see wakeContext).
	if err := ctx.Err(); err != nil {
		return err
	}
	err = func() error {
		wakeCtx, release := r.wakeContext(ctx, label)
		defer release()
		return r.connectPhase(wakeCtx, label, "wake.ssh", host, 1)
	}()
	if err != nil {
		return err
	}

	// 9. terminate
	rec = timing.NewRecorder()
	d, err := r.terminate(ctx, g, rec)
	if err != nil {
		return fmt.Errorf("terminate: %w", err)
	}
	r.col.addWithSubs("terminate", d, rec.Phases())
	r.logf("%s terminate %s", label, FormatDuration(d))
	return nil
}

func (r *runner) transfers(ctx context.Context, label, host string) error {
	suffix, err := randomHex(4)
	if err != nil {
		return err
	}
	remote := "/tmp/mbb-" + suffix + ".bin"
	size := r.opts.PayloadBytes

	up, err := r.driver.Upload(ctx, host, r.payloadPath, remote)
	if err != nil {
		return fmt.Errorf("sftp.upload: %w", err)
	}
	r.col.addTransfer("sftp.upload", up, size)
	r.logf("%s sftp.upload %s (%s MiB/s)", label, FormatDuration(up), FormatRate(mibPerSec(size, up)))

	local := filepath.Join(filepath.Dir(r.payloadPath), "download.bin")
	_ = os.Remove(local)
	defer os.Remove(local)
	down, err := r.driver.Download(ctx, host, remote, local)
	if err != nil {
		return fmt.Errorf("sftp.download: %w", err)
	}
	got, err := fileSHA256(local)
	if err != nil {
		return fmt.Errorf("sftp.download: %w", err)
	}
	if !bytes.Equal(got, r.payloadSum[:]) {
		return fmt.Errorf("sftp.download: SHA-256 of downloaded file %x does not match the uploaded payload %x", got, r.payloadSum[:])
	}
	r.col.addTransfer("sftp.download", down, size)
	r.logf("%s sftp.download %s (%s MiB/s)", label, FormatDuration(down), FormatRate(mibPerSec(size, down)))
	return nil
}

// wakeContext returns the context for the wake-on-connect of one run. It
// outlives an interrupt of ctx by Options.WakeGrace.
//
// On a snapshot-backed box the wake creates a new sandbox inside the ssh-proxy
// child, and this process only learns its ID, through state.db, when the wake
// has finished. Stopping the wake part-way can therefore leave a sandbox that
// cleanup does not know about, with nothing but its idle timeout to stop it.
// Letting a wake that is already in flight finish costs a few seconds and
// leaves cleanup a recorded sandbox to terminate.
//
// release must be called once the wake is over.
func (r *runner) wakeContext(ctx context.Context, label string) (context.Context, func()) {
	wakeCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-wakeCtx.Done():
			return
		case <-ctx.Done():
		}
		if wakeCtx.Err() != nil {
			return
		}
		grace := r.opts.WakeGrace
		r.logf("%s interrupted: letting the wake that is in flight finish (up to %s) so the sandbox it starts can be removed", label, grace)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-wakeCtx.Done():
		case <-timer.C:
			idle := time.Duration(r.report.Options.IdleSecs) * time.Second
			r.logf("%s the wake did not finish within %s and was stopped; a sandbox it started but did not record keeps running until its %s idle timeout (check the Modal dashboard)", label, grace, idle)
			cancel()
		}
	}()
	return wakeCtx, func() {
		cancel()
		<-done
	}
}

// connectPhase takes n fresh-connect samples and attributes the ssh-proxy
// trace of each to the phase.
func (r *runner) connectPhase(ctx context.Context, label, phase, host string, n int) error {
	samples := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		wall, trace, err := r.driver.Connect(ctx, host)
		if err != nil {
			return fmt.Errorf("%s: %w", phase, err)
		}
		subs := append(append([]timing.Phase(nil), trace...), sessionRemainder(wall, trace)...)
		r.col.addWithSubs(phase, wall, subs)
		samples = append(samples, wall)
	}
	r.logSamples(label, phase, samples)
	return nil
}

// proxyPhases are the sequential top-level steps of one ssh-proxy invocation.
var proxyPhases = []string{"proxy.init", "proxy.wake", "proxy.exec_start", "proxy.first_byte"}

// sessionRemainder derives ssh.session: the connect's wall time not spent in
// ssh-proxy's own phases (process spawn, key exchange, auth, the command and
// teardown). It needs a trace and never goes below zero.
func sessionRemainder(wall time.Duration, trace []timing.Phase) []timing.Phase {
	if len(trace) == 0 {
		return nil
	}
	var proxy time.Duration
	for _, p := range trace {
		for _, name := range proxyPhases {
			if p.Name == name {
				proxy += p.Duration()
			}
		}
	}
	rem := wall - proxy
	if rem < 0 {
		rem = 0
	}
	return []timing.Phase{{Name: "ssh.session", MS: float64(rem) / float64(time.Millisecond)}}
}

func (r *runner) logSamples(label, phase string, samples []time.Duration) {
	switch len(samples) {
	case 0:
		return
	case 1:
		r.logf("%s %s %s", label, phase, FormatDuration(samples[0]))
	default:
		s := Summarize(samples)
		r.logf("%s %s %dx median %s (min %s, max %s)", label, phase, s.N,
			FormatDuration(s.Median), FormatDuration(s.Min), FormatDuration(s.Max))
	}
}

func (r *runner) noteSandbox(box *types.Box) {
	kind := SandboxSnapshot
	if box.IsPersistent() {
		kind = SandboxPersistent
	}
	switch r.report.Mode.Sandbox {
	case "":
		r.report.Mode.Sandbox = kind
	case kind:
	default:
		r.report.Mode.Sandbox = SandboxMixed
	}
}

// latestBox returns the store's record for the guarded box, falling back to
// the in-memory one. ssh-proxy children update the record (and, for
// snapshot-backed boxes, replace the sandbox ID on wake).
func (r *runner) latestBox(ctx context.Context, g *boxGuard) *types.Box {
	if g.stored {
		latest, err := r.store.GetBox(ctx, g.name)
		if err == nil && latest != nil {
			return latest
		}
		if err != nil && !errors.Is(err, types.ErrBoxNotFound) {
			r.logf("warning: re-read bench box %q from state.db: %v (using in-memory record, sandbox %s)", g.name, err, g.box.SandboxID)
		}
	}
	return g.box
}

// terminate closes any ssh master, terminates the box's latest sandbox and
// deletes its record, on a context that ignores the caller's cancellation. The
// record is kept when terminate fails so `modalbox rm` can retry.
func (r *runner) terminate(ctx context.Context, g *boxGuard, rec *timing.Recorder) (time.Duration, error) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	host := types.SSHHostPrefix + g.name
	if err := r.driver.CloseMaster(cctx, host); err != nil {
		r.logf("warning: %v", err)
	}

	target := r.latestBox(cctx, g)
	tctx := cctx
	if rec != nil {
		tctx = timing.WithRecorder(cctx, rec)
	}
	start := time.Now()
	err := r.lc.Terminate(tctx, target)
	d := time.Since(start)
	if err != nil && !isAlreadyGone(err) {
		if g.stored {
			return d, fmt.Errorf("terminate bench box %q (sandbox %s): %w; it may still be running and billed: run `modalbox rm %s`",
				g.name, target.SandboxID, err, g.name)
		}
		return d, fmt.Errorf("terminate sandbox %s of bench box %q: %w; it was not saved to state.db, so stop it from the Modal dashboard",
			target.SandboxID, g.name, err)
	}
	if g.stored {
		if err := r.store.DeleteBox(cctx, g.name); err != nil && !errors.Is(err, types.ErrBoxNotFound) {
			return d, fmt.Errorf("terminated sandbox %s but could not delete bench box %q from state.db: %w (run `modalbox rm %s`)",
				target.SandboxID, g.name, err, g.name)
		}
	}
	g.done = true

	snapID := strings.TrimSpace(g.pauseSnapshotID)
	if snapID == "" && target != nil && !target.IsPersistent() {
		snapID = strings.TrimSpace(target.SnapshotImageID)
	}
	if snapID != "" {
		if deleter, ok := r.lc.(types.ImageDeleter); ok {
			if delErr := deleter.DeleteImage(cctx, snapID); delErr != nil {
				r.logf("warning: could not delete bench pause snapshot %s on Modal: %v (it does not expire; an hour from now `modalbox snapshot prune --older-than 1h` lists it, and --delete removes what is listed)",
					snapID, delErr)
			} else {
				g.pauseSnapshotID = ""
			}
		}
	}
	return d, nil
}

func isAlreadyGone(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, types.ErrBoxNotFound) || errors.Is(err, types.ErrSandboxStopped) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "notfound") || strings.Contains(msg, "already terminated")
}

func fileSHA256(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

func mibPerSec(size int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(size) / (1 << 20) / d.Seconds()
}

type phaseKey struct{ parent, name string }

// collector accumulates samples per (parent, name) in first-seen order.
type collector struct {
	order   []phaseKey
	samples map[phaseKey][]time.Duration
	bytes   map[phaseKey]int64
}

func newCollector() *collector {
	return &collector{samples: map[phaseKey][]time.Duration{}, bytes: map[phaseKey]int64{}}
}

func (c *collector) add(parent, name string, d time.Duration) {
	k := phaseKey{parent, name}
	if _, ok := c.samples[k]; !ok {
		c.order = append(c.order, k)
	}
	c.samples[k] = append(c.samples[k], d)
}

// addWithSubs records one sample of phase plus its sub-phases; a sub-phase
// recorded several times within the sample is summed into one sample.
func (c *collector) addWithSubs(phase string, d time.Duration, subs []timing.Phase) {
	c.add("", phase, d)
	var names []string
	sums := map[string]time.Duration{}
	for _, p := range subs {
		if _, ok := sums[p.Name]; !ok {
			names = append(names, p.Name)
		}
		sums[p.Name] += p.Duration()
	}
	for _, n := range names {
		c.add(phase, n, sums[n])
	}
}

func (c *collector) addTransfer(phase string, d time.Duration, size int64) {
	c.add("", phase, d)
	c.bytes[phaseKey{"", phase}] = size
}

// stats lists each phase followed by its sub-phases. ensure.* steps happen
// inside proxy.wake, so they are listed right after it, one level deeper.
func (c *collector) stats() []PhaseStats {
	out := []PhaseStats{}
	for _, top := range c.order {
		if top.parent != "" {
			continue
		}
		out = append(out, c.statsFor(top, 0))

		var children, nested []phaseKey
		hasWake := false
		for _, k := range c.order {
			if k.parent != top.name {
				continue
			}
			if strings.HasPrefix(k.name, "ensure.") {
				nested = append(nested, k)
				continue
			}
			if k.name == "proxy.wake" {
				hasWake = true
			}
			children = append(children, k)
		}
		for _, k := range children {
			out = append(out, c.statsFor(k, 1))
			if k.name == "proxy.wake" {
				for _, n := range nested {
					out = append(out, c.statsFor(n, 2))
				}
			}
		}
		if !hasWake {
			for _, n := range nested {
				out = append(out, c.statsFor(n, 1))
			}
		}
	}
	return out
}

func (c *collector) statsFor(k phaseKey, depth int) PhaseStats {
	samples := c.samples[k]
	s := Summarize(samples)
	ps := PhaseStats{
		Name:      k.name,
		Parent:    k.parent,
		Depth:     depth,
		N:         s.N,
		MinMS:     durationMS(s.Min),
		MedianMS:  durationMS(s.Median),
		P90MS:     durationMS(s.P90),
		MaxMS:     durationMS(s.Max),
		MeanMS:    durationMS(s.Mean),
		SamplesMS: make([]float64, 0, len(samples)),
	}
	for _, d := range samples {
		ps.SamplesMS = append(ps.SamplesMS, durationMS(d))
	}
	if size, ok := c.bytes[k]; ok && size > 0 {
		ps.Bytes = size
		ps.MiBPerSec = roundTo(mibPerSec(size, s.Median), 2)
	}
	return ps
}

func roundTo(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}
