package fanout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// fakeLC is a minimal types.LifecycleClient: Create sleeps (honouring ctx),
// Pause/Terminate record names.
type fakeLC struct {
	mu          sync.Mutex
	delay       time.Duration
	createErr   map[string]error
	inFlight    int
	maxInFlight int
	created     []string
	paused      []string
	terminated  []string
}

func (f *fakeLC) Create(ctx context.Context, opts types.CreateOpts) (*types.Box, error) {
	f.mu.Lock()
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := f.createErr[opts.Name]; err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.created = append(f.created, opts.Name)
	f.mu.Unlock()
	return &types.Box{Name: opts.Name, SandboxID: "sb-" + opts.Name, Status: types.StatusRunning}, nil
}

func (f *fakeLC) Pause(_ context.Context, b *types.Box) (*types.Box, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = append(f.paused, b.Name)
	cp := *b
	cp.Status = types.StatusPaused
	return &cp, nil
}

func (f *fakeLC) Terminate(_ context.Context, b *types.Box) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated = append(f.terminated, b.Name)
	return nil
}

func (f *fakeLC) EnsureRunning(_ context.Context, b *types.Box) (*types.Box, error) { return b, nil }
func (f *fakeLC) Snapshot(context.Context, *types.Box) (string, error)              { return "im-x", nil }
func (f *fakeLC) ExecStream(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeLC) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	return types.StatusRunning, nil
}
func (f *fakeLC) TunnelURL(context.Context, *types.Box) (string, error) { return "", nil }
func (f *fakeLC) CheckAuth(context.Context) error                       { return nil }

func newTestFleet(lc *fakeLC, n, parallel int) (*Fleet, *bytes.Buffer) {
	var errOut bytes.Buffer
	var mu sync.Mutex
	var persisted []string
	members := make([]*Member, n)
	for i := range members {
		name := fmt.Sprintf("m%d", i)
		members[i] = NewMember(i, name, types.CreateOpts{Name: name})
	}
	f := &Fleet{
		Deps: Deps{
			Lifecycle: lc,
			Persist: func(_ context.Context, box *types.Box, _ string, _ io.Writer) error {
				mu.Lock()
				defer mu.Unlock()
				persisted = append(persisted, box.Name)
				return nil
			},
			Pause: func(ctx context.Context, b *types.Box) (*types.Box, error) { return lc.Pause(ctx, b) },
			Remove: func(ctx context.Context, b *types.Box, _ io.Writer) error {
				return lc.Terminate(ctx, b)
			},
		},
		Console:      NewConsole(io.Discard, &errOut, false),
		Members:      members,
		Parallel:     parallel,
		Noun:         "Sandboxes",
		CreatingNote: "from the default image",
	}
	return f, &errOut
}

func sorted(in []string) string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return strings.Join(out, ",")
}

func TestFleetCreateLimitAndReadyStartsEarly(t *testing.T) {
	lc := &fakeLC{delay: 40 * time.Millisecond}
	f, _ := newTestFleet(lc, 6, 2)

	var mu sync.Mutex
	var readyAt []time.Time
	var readyNames []string
	start := time.Now()
	f.Create(context.Background(), func(m *Member) {
		mu.Lock()
		readyAt = append(readyAt, time.Now())
		readyNames = append(readyNames, m.Name)
		mu.Unlock()
		time.Sleep(10 * time.Millisecond) // work does not hold a create slot
	})
	total := time.Since(start)

	if lc.maxInFlight > 2 || lc.maxInFlight < 2 {
		t.Fatalf("max concurrent creates = %d, want 2", lc.maxInFlight)
	}
	if sorted(readyNames) != "m0,m1,m2,m3,m4,m5" {
		t.Fatalf("ready called for %v", readyNames)
	}
	sort.Slice(readyAt, func(i, j int) bool { return readyAt[i].Before(readyAt[j]) })
	if first := readyAt[0].Sub(start); first > total/2 {
		t.Errorf("first ready after %s of %s: work should start before the last create", first, total)
	}
	for _, m := range f.Members {
		if !m.Created() || m.Status != StateRunning || m.SandboxID != "sb-"+m.Name {
			t.Errorf("member %+v", m)
		}
	}
}

func TestFleetInterruptGraceFinishesInFlightCreates(t *testing.T) {
	lc := &fakeLC{delay: 200 * time.Millisecond}
	f, errOut := newTestFleet(lc, 4, 2)
	f.InterruptGrace = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	var readyCalls atomic.Int32
	f.Create(ctx, func(*Member) { readyCalls.Add(1) })

	created := 0
	for _, m := range f.Members {
		switch {
		case m.Created():
			created++
		case m.CreateError != ErrNotStarted:
			t.Errorf("%s: create error %q, want not started", m.Name, m.CreateError)
		}
		if m.InterruptedEarly {
			t.Errorf("%s must not be reported as possibly orphaned", m.Name)
		}
	}
	if created != 2 || readyCalls.Load() != 2 {
		t.Fatalf("created = %d ready = %d, want the 2 in-flight creates to finish", created, readyCalls.Load())
	}
	f.ApplyAfter(ctx, AfterRm)
	if sorted(lc.terminated) != sorted(lc.created) {
		t.Fatalf("terminated %v, created %v", lc.terminated, lc.created)
	}
	f.ReportLeftovers(true, AfterRm)
	if strings.Contains(errOut.String(), "may still be running") || strings.Contains(errOut.String(), "mid-flight") {
		t.Fatalf("nothing should be left over:\n%s", errOut.String())
	}
}

func TestFleetWithoutGraceCancelsInFlightCreates(t *testing.T) {
	lc := &fakeLC{delay: 2 * time.Second}
	f, errOut := newTestFleet(lc, 2, 2)
	f.OrphanHint = " HINT"
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	f.Create(ctx, nil)
	for _, m := range f.Members {
		if m.Created() || !m.InterruptedEarly || m.Status != StateCreateFail {
			t.Errorf("member %+v", m)
		}
	}
	f.ReportLeftovers(true, AfterRm)
	if !strings.Contains(errOut.String(), "Creates interrupted mid-flight for m0, m1") || !strings.Contains(errOut.String(), "HINT") {
		t.Fatalf("orphan report missing:\n%s", errOut.String())
	}
}

func TestFleetAfterOneThenAllAndLeftovers(t *testing.T) {
	lc := &fakeLC{createErr: map[string]error{"m2": errors.New("quota")}}
	f, errOut := newTestFleet(lc, 3, 3)
	f.Create(context.Background(), func(m *Member) {
		if m.Name == "m0" {
			f.ApplyAfterOne(context.Background(), m, AfterPause)
		}
	})
	f.ApplyAfter(context.Background(), AfterPause)
	if sorted(lc.paused) != "m0,m1" {
		t.Fatalf("paused = %v, want each created member paused exactly once", lc.paused)
	}
	if f.Members[2].Status != StateCreateFail || f.Members[2].CreateError != "quota" {
		t.Fatalf("m2 = %+v", f.Members[2])
	}

	lc = &fakeLC{}
	f, errOut = newTestFleet(lc, 2, 2)
	f.ReportKept = true
	f.Create(context.Background(), nil)
	f.ApplyAfter(context.Background(), AfterKeep)
	if got := f.LeftoverNames(false, AfterKeep); strings.Join(got, ",") != "m0,m1" {
		t.Fatalf("kept leftovers = %v", got)
	}
	f.ReportLeftovers(false, AfterKeep)
	if !strings.Contains(errOut.String(), "modalbox rm --force m0") || !strings.Contains(errOut.String(), "modalbox rm --force m1") {
		t.Fatalf("missing cleanup commands:\n%s", errOut.String())
	}
}

func TestFleetReportsASandboxItCouldNotTerminate(t *testing.T) {
	f, errOut := newTestFleet(&fakeLC{}, 2, 1)
	f.Persist = func(_ context.Context, box *types.Box, _ string, _ io.Writer) error {
		if box.Name == "m0" {
			return types.LeftRunningError(box.SandboxID, errors.New("unavailable"))
		}
		return errors.New("disk full")
	}
	f.Create(context.Background(), nil)
	if m := f.Members[0]; !m.LeftRunning || !m.EndedAt.IsZero() {
		t.Errorf("m0 = %+v, want it counted as still running", m)
	}
	if m := f.Members[1]; m.LeftRunning || m.EndedAt.IsZero() {
		t.Errorf("m1 = %+v, want it counted as ended", m)
	}
	errOut.Reset()
	f.ReportLeftovers(false, AfterRm)
	if got := errOut.String(); !strings.Contains(got, "sb-m0") || strings.Contains(got, "m1") {
		t.Errorf("leftover report:\n%s", got)
	}
}

func TestFleetGivesEachPauseTimeForItsSnapshot(t *testing.T) {
	f, _ := newTestFleet(&fakeLC{}, 3, 1)
	var left []time.Duration
	remaining := func(ctx context.Context) time.Duration {
		d, _ := ctx.Deadline()
		return time.Until(d)
	}
	f.Pause = func(ctx context.Context, b *types.Box) (*types.Box, error) {
		left = append(left, remaining(ctx))
		time.Sleep(200 * time.Millisecond)
		return b, nil
	}
	f.AfterTimeout = DefaultAfterTimeout // what fork passes
	f.Create(context.Background(), nil)
	f.ApplyAfter(context.Background(), AfterPause)
	for i, d := range left {
		// Waiting for the others must not use up a sandbox's time.
		if d <= types.SnapshotTimeout || d < types.PauseTimeout-150*time.Millisecond {
			t.Errorf("pause %d has %s", i, d)
		}
	}
	if len(left) != 3 {
		t.Errorf("%d pauses", len(left))
	}

	f, _ = newTestFleet(&fakeLC{}, 1, 1)
	f.Remove = func(ctx context.Context, _ *types.Box, _ io.Writer) error {
		if d := remaining(ctx); d > DefaultAfterTimeout {
			t.Errorf("rm has %s", d)
		}
		return nil
	}
	f.Create(context.Background(), nil)
	f.ApplyAfterOne(context.Background(), f.Members[0], AfterRm)
}
