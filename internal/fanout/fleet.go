package fanout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// --after actions.
const (
	AfterPause = "pause"
	AfterKeep  = "keep"
	AfterRm    = "rm"
)

// Final per-sandbox states reported in summaries.
const (
	StateRunning     = "running"
	StatePaused      = "paused"
	StateRemoved     = "removed"
	StateCreateFail  = "create failed"
	StateNotCreated  = "not created"
	StatePauseFailed = "pause failed"
	StateRmFailed    = "rm failed"
)

// DefaultAfterTimeout bounds applying --after to one sandbox. It runs on a
// context detached from Ctrl-C so an interrupted fan-out still parks or removes
// its sandboxes. A pause gets at least types.PauseTimeout.
const DefaultAfterTimeout = 5 * time.Minute

// unreachableRetry is how long --after is tried again while Modal cannot be
// reached. What ended the work in a sandbox is often the same outage, and a
// sandbox that is given up here is billed until somebody notices.
const (
	unreachableRetry        = 2 * time.Minute
	unreachableRetryMaxWait = 10 * time.Second
)

// ErrNotStarted is the CreateError of a member whose create never began
// because the run was interrupted first.
const ErrNotStarted = "not started: interrupted"

// Member tracks one sandbox of a fan-out through create and --after.
type Member struct {
	Index       int
	Name        string
	SandboxID   string
	Status      string
	CreateError string
	AfterError  string

	// Opts are the fully resolved create options (Image included).
	Opts types.CreateOpts
	// Box is the created box; nil until (and unless) the create succeeded.
	Box *types.Box
	// InterruptedEarly is set when the create failed after Ctrl-C, so a
	// sandbox may exist remotely without a local record.
	InterruptedEarly bool

	// LeftRunning is set when the create failed and its sandbox, which has no
	// local record, could not be terminated; CreateError says which.
	LeftRunning bool

	// StartedAt is when the create returned, EndedAt when the sandbox was
	// paused or removed (zero while it is running); HourlyUSD is its
	// list-price rate. See EstimateCost.
	StartedAt  time.Time
	EndedAt    time.Time
	HourlyUSD  float64
	UpperBound bool
	// TagsRejected is set when the sandbox runs without tags because Modal
	// refused them.
	TagsRejected bool

	// Unsaved is set when results could not be copied and are only in the
	// sandbox. --after then pauses it instead of removing it.
	Unsaved *Unsaved
	// Lost is set by MarkLost: the sandbox has ended without modalbox ending it.
	Lost bool
	// LostOutput replaces Unsaved if the sandbox was removed all the same.
	LostOutput *Unsaved

	afterDone bool
}

// NewMember returns a member that has not been created yet.
func NewMember(index int, name string, opts types.CreateOpts) *Member {
	return &Member{Index: index, Name: name, Status: StateNotCreated, Opts: opts}
}

// Created reports whether the member's sandbox was created and recorded.
func (m *Member) Created() bool { return m.Box != nil }

// MarkLost records that Modal reports the sandbox as ended. It is not billed any
// more, but its record is still there, and Modal may have saved its disk: --after
// then removes the one or adopts the other.
func (m *Member) MarkLost(now time.Time) {
	m.Lost = true
	m.markEnded(now)
}

func (m *Member) markEnded(now time.Time) {
	if m.EndedAt.IsZero() {
		m.EndedAt = now
	}
}

// Deps are the collaborators a Fleet needs; tests substitute fakes.
type Deps struct {
	Store     types.Store
	Lifecycle types.LifecycleClient
	// Persist records a freshly created box in local state and logs its
	// created event. If the box cannot be saved it must terminate the sandbox
	// so nothing keeps billing without a local record, and return an error
	// wrapping types.ErrSandboxLeftRunning if it could not.
	Persist func(ctx context.Context, box *types.Box, detail string, errOut io.Writer) error
	// Pause parks a sandbox at $0 and records it as paused. The error is or
	// wraps ErrAlreadyRemoved if somebody else has removed it.
	Pause func(ctx context.Context, box *types.Box) (*types.Box, error)
	// Remove terminates a sandbox and deletes its local record.
	Remove func(ctx context.Context, box *types.Box, errOut io.Writer) error
	// AfterTimeout bounds --after for each sandbox (default
	// DefaultAfterTimeout). A pause gets at least types.PauseTimeout.
	AfterTimeout time.Duration
	// Live, if not nil, is kept up to date.
	Live *Live
}

// Fleet creates a set of members in parallel and applies --after to them.
type Fleet struct {
	Deps
	Console  *Console
	Members  []*Member // AddReplacement appends to it while Create is running
	Parallel int

	// Noun is the plural, capitalized name used in leftover messages
	// ("Clones", "Sandboxes").
	Noun string
	// CreatingNote completes the progress line "[name] creating <note>...".
	CreatingNote string
	// CreateDetail returns the detail text of the created event.
	CreateDetail func(m *Member, box *types.Box) string

	// InterruptGrace, when > 0, lets creates that are already in flight when
	// ctx is cancelled run on for up to this long, so the sandboxes they
	// produce are recorded and torn down instead of orphaned. Creates that
	// have not started are skipped either way. When 0, in-flight creates are
	// cancelled with ctx.
	InterruptGrace time.Duration
	// OrphanHint is appended to the message about creates that were
	// interrupted mid-flight.
	OrphanHint string
	// ReportKept lists members left running by --after keep, with the
	// command that removes them, even when the run was not interrupted.
	ReportKept bool

	mu       sync.Mutex // guards Members
	semOnce  sync.Once
	creating chan struct{} // limits creates to Parallel
}

func (f *Fleet) members() []*Member {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Members[:len(f.Members):len(f.Members)]
}

// createSlots is the semaphore that every create of the fleet goes through.
func (f *Fleet) createSlots() chan struct{} {
	f.semOnce.Do(func() { f.creating = make(chan struct{}, max(f.Parallel, 1)) })
	return f.creating
}

// createContext is ctx for creates: with InterruptGrace it ends that much later.
func (f *Fleet) createContext(ctx context.Context) (createCtx context.Context, stop func()) {
	if f.InterruptGrace <= 0 {
		return ctx, func() {}
	}
	createCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopTimer := context.AfterFunc(ctx, func() { time.AfterFunc(f.InterruptGrace, cancel) })
	return createCtx, func() { stopTimer(); cancel() }
}

func (f *Fleet) afterTimeout(after string) time.Duration {
	timeout := f.AfterTimeout
	if timeout <= 0 {
		timeout = DefaultAfterTimeout
	}
	if after == AfterPause {
		timeout = max(timeout, types.PauseTimeout)
	}
	return timeout
}

// Create creates every member with at most f.Parallel creates in flight,
// recording each success via Persist. Failures are recorded per member. When
// ready is non-nil it is called for each created member as soon as its own
// create finishes (outside the create limit), so work can start on early
// sandboxes while later ones are still being created; Create returns after
// every create and every ready call has finished.
func (f *Fleet) Create(ctx context.Context, ready func(m *Member)) {
	createCtx, stop := f.createContext(ctx)
	defer stop()
	var wg sync.WaitGroup
	for _, m := range f.members() {
		wg.Go(func() {
			f.createLimited(ctx, createCtx, m)
			if ready != nil && m.Created() {
				ready(m)
			}
		})
	}
	wg.Wait()
}

// AddReplacement adds m to the fleet and creates its sandbox like Create does,
// but returns as soon as that is done or has failed (see m.Created). It is for a
// sandbox that Modal took away, and is called from Create's ready.
func (f *Fleet) AddReplacement(ctx context.Context, m *Member) {
	f.mu.Lock()
	f.Members = append(f.Members, m)
	f.mu.Unlock()
	createCtx, stop := f.createContext(ctx)
	defer stop()
	f.createLimited(ctx, createCtx, m)
}

// createLimited is createOne with at most f.Parallel at a time. Once ctx is done
// it starts no more.
func (f *Fleet) createLimited(ctx, createCtx context.Context, m *Member) {
	sem := f.createSlots()
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		m.CreateError = ErrNotStarted
		return
	}
	defer func() { <-sem }()
	if ctx.Err() != nil {
		m.CreateError = ErrNotStarted
		return
	}
	f.createOne(ctx, createCtx, m)
}

func (f *Fleet) createOne(ctx, createCtx context.Context, m *Member) {
	f.Console.Progressf("[%s] creating %s...", m.Name, f.CreatingNote)
	f.Live.set(m.Name, doingCreate)
	defer func() {
		if m.Created() {
			f.Live.set(m.Name, doingWork)
		} else {
			f.Live.ended(m.Name)
		}
	}()

	box, err := f.Lifecycle.Create(createCtx, m.Opts)
	if err == nil && box == nil {
		err = errors.New("create returned no box")
	}
	if err != nil {
		m.Status = StateCreateFail
		m.CreateError = err.Error()
		m.InterruptedEarly = ctx.Err() != nil
		m.LeftRunning = errors.Is(err, types.ErrSandboxLeftRunning)
		f.Console.Progressf("[%s] create failed: %v", m.Name, err)
		return
	}
	m.markStarted(box, time.Now())
	if box.RepoURL == "" {
		box.RepoURL = m.Opts.RepoURL
	}

	detail := ""
	if f.CreateDetail != nil {
		detail = f.CreateDetail(m, box)
	}
	// Persist even if the user interrupts right now, so the sandbox is
	// tracked and --after can still park or remove it.
	if err := f.Persist(context.WithoutCancel(ctx), box, detail, f.Console.ErrWriter()); err != nil {
		m.Status = StateCreateFail
		m.SandboxID = box.SandboxID
		m.CreateError = err.Error()
		if m.LeftRunning = errors.Is(err, types.ErrSandboxLeftRunning); !m.LeftRunning {
			m.EndedAt = time.Now()
		}
		f.Console.Progressf("[%s] %v", m.Name, err)
		return
	}
	m.Box = box
	m.SandboxID = box.SandboxID
	m.Status = StateRunning
	f.Console.Progressf("[%s] created (sandbox %s)", m.Name, box.SandboxID)
	for _, w := range types.SandboxWarnings(box) {
		f.Console.Progressf("[%s] Warning: %s", m.Name, w)
	}
}

// ApplyAfter pauses, keeps, or removes every created member that has not had
// --after applied yet (see ApplyAfterOne). It uses a context detached from ctx
// (bounded per sandbox by AfterTimeout) so Ctrl-C during the run still parks or removes
// the sandboxes instead of leaving them billing.
//
// A member with Unsaved results is paused instead of removed, and the user is
// told where its results are. A Lost member cannot be kept running: it is paused,
// which only records the disk that Modal saved when it ended, or, if there is
// none, removed, because then nothing is left of it.
func (f *Fleet) ApplyAfter(ctx context.Context, after string) {
	sem := make(chan struct{}, max(f.Parallel, 1))
	var wg sync.WaitGroup
	for _, m := range f.members() {
		if !m.needsAfter(after) {
			continue
		}
		if m.Unsaved != nil {
			// Not counted as one of f.Parallel: saving a disk can take many
			// minutes, in which the others should not go on billing.
			wg.Go(func() { f.applyAfter(ctx, m, after) })
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			f.applyAfter(ctx, m, after)
		})
	}
	wg.Wait()
}

// ApplyAfterOne applies --after to one created member right away (on a
// context detached from ctx), so a sandbox whose work is done stops billing
// without waiting for the rest of the fleet. ApplyAfter skips it afterwards.
func (f *Fleet) ApplyAfterOne(ctx context.Context, m *Member, after string) {
	if m.needsAfter(after) {
		f.applyAfter(ctx, m, after)
	}
}

func (m *Member) needsAfter(after string) bool {
	return m.Created() && !m.afterDone && (after != AfterKeep || m.Unsaved != nil || m.Lost)
}

func (f *Fleet) applyAfter(ctx context.Context, m *Member, after string) {
	m.afterDone = true
	u := m.Unsaved
	action := after
	if u != nil {
		action = AfterUnsaved(after)
	}
	if m.Lost && action == AfterKeep {
		action = AfterPause
	}
	if u == nil {
		f.end(ctx, m, action)
		return
	}
	f.Live.Hold(m.Name, u)
	switch {
	case m.Lost:
		f.Console.Progressf("[%s] the sandbox has ended with the only copy of %s; looking for the disk that Modal saved", m.Name, u.what())
	case action == AfterPause:
		f.Console.Progressf("[%s] pausing the sandbox, because it has the only copy of %s. Saving a large disk can take many minutes.", m.Name, u.what())
	}
	f.end(ctx, m, action)
	if m.Status == StateRemoved {
		m.Unsaved, m.LostOutput = nil, u
		if m.Lost {
			f.Console.Progressf("[%s] %s is lost: Modal has no snapshot of the sandbox's disk", m.Name, u.what())
			return
		}
		f.Console.Progressf("[%s] %s is lost: the sandbox was removed before it could be paused", m.Name, u.what())
		return
	}
	f.Console.ReportUnsaved(m, u, after)
}

// whileUnreachable calls teardown, which must be safe to repeat, until it succeeds
// or fails for another reason than that Modal cannot be reached, for up to
// unreachableRetry.
func (f *Fleet) whileUnreachable(ctx context.Context, m *Member, what string, teardown func() error) error {
	deadline := time.Now().Add(unreachableRetry)
	for wait := time.Second; ; wait = min(2*wait, unreachableRetryMaxWait) {
		err := teardown()
		if !isUnreachable(err) || !time.Now().Add(wait).Before(deadline) {
			return err
		}
		if wait == time.Second {
			f.Console.Progressf("[%s] %s failed, trying again for up to %s: %v", m.Name, what, unreachableRetry, err)
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

func isUnreachable(err error) bool {
	return errors.Is(err, types.ErrModalUnreachable) || status.Code(err) == codes.Unavailable
}

// end pauses or removes m.
func (f *Fleet) end(ctx context.Context, m *Member, after string) {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.afterTimeout(after))
	defer cancel()
	switch after {
	case AfterPause:
		f.Live.set(m.Name, doingPause)
		var updated *types.Box
		err := f.whileUnreachable(actx, m, "pause", func() (err error) {
			updated, err = f.Pause(actx, m.Box)
			return err
		})
		if errors.Is(err, ErrAlreadyRemoved) {
			m.Status = StateRemoved
			m.markEnded(time.Now())
			f.Live.ended(m.Name)
			return
		}
		if m.Lost && errors.Is(err, types.ErrSandboxStopped) {
			// Modal certainly has no snapshot, so the record leads to nothing.
			f.Console.Progressf("[%s] cannot be paused, because Modal has no snapshot of its disk; removing its record", m.Name)
			f.Live.Release(m.Name)
			f.end(ctx, m, AfterRm)
			return
		}
		if err != nil {
			f.Live.set(m.Name, doingPauseError)
			m.Status = StatePauseFailed
			m.AfterError = err.Error()
			f.Console.Progressf("[%s] pause failed: %v", m.Name, err)
			return
		}
		if updated != nil {
			m.Box = updated
			if updated.SandboxID != "" {
				m.SandboxID = updated.SandboxID
			}
		}
		f.Live.ended(m.Name)
		m.Status = StatePaused
		m.markEnded(time.Now())
		f.Console.Progressf("[%s] paused ($0/hr)", m.Name)
	case AfterRm:
		f.Live.set(m.Name, doingRemove)
		err := f.whileUnreachable(actx, m, "rm", func() error {
			return f.Remove(actx, m.Box, f.Console.ErrWriter())
		})
		if err != nil {
			f.Live.set(m.Name, doingRemoveError)
			m.Status = StateRmFailed
			m.AfterError = err.Error()
			f.Console.Progressf("[%s] rm failed: %v", m.Name, err)
			return
		}
		f.Live.ended(m.Name)
		m.Status = StateRemoved
		m.markEnded(time.Now())
		f.Console.Progressf("[%s] removed", m.Name)
	}
}

// LeftoverNames returns the members that may still be running (and billing)
// after the run: those whose pause or rm failed, and those still running when
// the run was interrupted or (with ReportKept) kept on purpose.
func (f *Fleet) LeftoverNames(interrupted bool, after string) []string {
	var running []string
	for _, m := range f.members() {
		switch m.Status {
		case StatePauseFailed, StateRmFailed:
			running = append(running, m.Name)
		case StateRunning:
			if interrupted || (f.ReportKept && after == AfterKeep) {
				running = append(running, m.Name)
			}
		}
	}
	return running
}

// ReportLeftovers warns about members that may still be billing, with the
// exact command that removes each, and about failed or interrupted creates that
// left, or may have left, a sandbox with no local record.
func (f *Fleet) ReportLeftovers(interrupted bool, after string) {
	running := f.LeftoverNames(interrupted, after)
	var orphaned []string
	for _, m := range f.members() {
		if interrupted && m.InterruptedEarly && !m.LeftRunning {
			orphaned = append(orphaned, m.Name)
		}
	}
	if len(running) > 0 {
		f.Console.Progressf("%s that may still be running (and billing): %s", f.Noun, strings.Join(running, ", "))
		f.Console.Progressf("Remove them with (their record is kept if that fails, so it can be repeated):")
		for _, name := range running {
			f.Console.Progressf("  modalbox rm %s", name)
		}
	}
	for _, m := range f.members() {
		if m.LeftRunning {
			f.Console.Progressf("[%s] %s", m.Name, m.CreateError)
		}
	}
	if len(orphaned) > 0 {
		f.Console.Progressf("Creates interrupted mid-flight for %s; if a sandbox was created remotely it has no local record, so check the Modal dashboard.%s", strings.Join(orphaned, ", "), f.OrphanHint)
	}
}

// FormatDuration renders a run time for summary tables.
func FormatDuration(d time.Duration) string {
	if d < time.Second {
		return d.String()
	}
	if d < time.Minute {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// Plural returns "1 thing" / "2 things".
func Plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}
