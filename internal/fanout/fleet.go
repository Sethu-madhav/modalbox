package fanout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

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

	afterDone bool
}

// NewMember returns a member that has not been created yet.
func NewMember(index int, name string, opts types.CreateOpts) *Member {
	return &Member{Index: index, Name: name, Status: StateNotCreated, Opts: opts}
}

// Created reports whether the member's sandbox was created and recorded.
func (m *Member) Created() bool { return m.Box != nil }

// Deps are the collaborators a Fleet needs; tests substitute fakes.
type Deps struct {
	Store     types.Store
	Lifecycle types.LifecycleClient
	// Persist records a freshly created box in local state and logs its
	// created event. If the box cannot be saved it must terminate the sandbox
	// so nothing keeps billing without a local record, and return an error
	// wrapping types.ErrSandboxLeftRunning if it could not.
	Persist func(ctx context.Context, box *types.Box, detail string, errOut io.Writer) error
	// Pause parks a sandbox at $0 and records it as paused.
	Pause func(ctx context.Context, box *types.Box) (*types.Box, error)
	// Remove terminates a sandbox and deletes its local record.
	Remove func(ctx context.Context, box *types.Box, errOut io.Writer) error
	// AfterTimeout bounds --after for each sandbox (default
	// DefaultAfterTimeout). A pause gets at least types.PauseTimeout.
	AfterTimeout time.Duration
}

// Fleet creates a set of members in parallel and applies --after to them.
type Fleet struct {
	Deps
	Console  *Console
	Members  []*Member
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
	createCtx := ctx
	if f.InterruptGrace > 0 {
		var cancel context.CancelFunc
		createCtx, cancel = context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		grace := f.InterruptGrace
		stop := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
		defer stop()
	}

	parallel := max(f.Parallel, 1)
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for _, m := range f.Members {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				m.CreateError = ErrNotStarted
				return
			}
			if ctx.Err() != nil {
				<-sem
				m.CreateError = ErrNotStarted
				return
			}
			f.createOne(ctx, createCtx, m)
			<-sem
			if ready != nil && m.Created() {
				ready(m)
			}
		})
	}
	wg.Wait()
}

func (f *Fleet) createOne(ctx, createCtx context.Context, m *Member) {
	f.Console.Progressf("[%s] creating %s...", m.Name, f.CreatingNote)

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
func (f *Fleet) ApplyAfter(ctx context.Context, after string) {
	if after == AfterKeep {
		return
	}
	sem := make(chan struct{}, max(f.Parallel, 1))
	var wg sync.WaitGroup
	for _, m := range f.Members {
		if !m.Created() || m.afterDone {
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
	if after == AfterKeep || !m.Created() || m.afterDone {
		return
	}
	f.applyAfter(ctx, m, after)
}

func (f *Fleet) applyAfter(ctx context.Context, m *Member, after string) {
	m.afterDone = true
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.afterTimeout(after))
	defer cancel()
	switch after {
	case AfterPause:
		updated, err := f.Pause(actx, m.Box)
		if err != nil {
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
		m.Status = StatePaused
		m.EndedAt = time.Now()
		f.Console.Progressf("[%s] paused ($0/hr)", m.Name)
	case AfterRm:
		if err := f.Remove(actx, m.Box, f.Console.ErrWriter()); err != nil {
			m.Status = StateRmFailed
			m.AfterError = err.Error()
			f.Console.Progressf("[%s] rm failed: %v", m.Name, err)
			return
		}
		m.Status = StateRemoved
		m.EndedAt = time.Now()
		f.Console.Progressf("[%s] removed", m.Name)
	}
}

// LeftoverNames returns the members that may still be running (and billing)
// after the run: those whose pause or rm failed, and those still running when
// the run was interrupted or (with ReportKept) kept on purpose.
func (f *Fleet) LeftoverNames(interrupted bool, after string) []string {
	var running []string
	for _, m := range f.Members {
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
	for _, m := range f.Members {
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
	for _, m := range f.Members {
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
