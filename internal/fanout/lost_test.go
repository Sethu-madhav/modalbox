package fanout

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// An item whose sandbox was lost while its command ran costs no retry.
func TestQueueReleaseAfterStart(t *testing.T) {
	ctx := context.Background()
	q := NewQueue([]string{"a", "b"}, 0)
	q.Join("w0")
	it, _ := q.Next(ctx, "w0")
	q.Started(it)
	q.Release(it, Attempt{Sandbox: "w0", TerminationReason: "preempted"})
	q.Leave("w0")
	if !q.Pending() || it.Status != ItemPending {
		t.Fatalf("item = %+v", it)
	}
	q.Join("w0-r1")
	for _, want := range []string{"a", "b"} {
		got, ok := q.Next(ctx, "w0-r1")
		if !ok || got.Value != want {
			t.Fatalf("next = %+v, %v; want %s", got, ok, want)
		}
		q.Started(got)
		if !q.Finish(got, Attempt{Sandbox: "w0-r1"}, true) {
			t.Error("not final")
		}
	}
	if _, ok := q.Next(ctx, "w0-r1"); ok || q.Pending() {
		t.Error("the queue is not empty")
	}
	if counts := q.Close(); counts[ItemDone] != 2 || len(it.Attempts) != 2 || !it.Attempts[0].NotCounted {
		t.Errorf("counts = %v, item = %+v", counts, it)
	}

	q = NewQueue([]string{"a"}, 0)
	it, _ = q.Next(ctx, "w0")
	q.Started(it)
	q.Stop()
	q.Release(it, Attempt{})
	if q.Pending() {
		t.Error("a stopped queue has work for a replacement")
	}
	if q.Close(); it.Status != ItemInterrupted {
		t.Errorf("status = %s", it.Status)
	}
}

func TestFleetAddReplacement(t *testing.T) {
	lc := &fakeLC{delay: 10 * time.Millisecond}
	f, _ := newTestFleet(lc, 4, 2)
	f.Create(context.Background(), func(m *Member) {
		m.MarkLost(time.Now())
		f.ApplyAfterOne(context.Background(), m, AfterRm)
		r := NewMember(m.Index, m.Name+"-r1", types.CreateOpts{Name: m.Name + "-r1"})
		f.AddReplacement(context.Background(), r)
		if !r.Created() {
			t.Errorf("%s: %s", r.Name, r.CreateError)
		}
	})
	f.ApplyAfter(context.Background(), AfterRm)
	if len(f.Members) != 8 || len(lc.terminated) != 8 {
		t.Errorf("%d members, terminated %v", len(f.Members), lc.terminated)
	}
	if lc.maxInFlight > 2 {
		t.Errorf("%d creates at a time, want at most 2, replacements included", lc.maxInFlight)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	late := NewMember(0, "late", types.CreateOpts{Name: "late"})
	f.AddReplacement(ctx, late)
	if late.CreateError != ErrNotStarted || len(lc.created) != 8 {
		t.Errorf("created after an interrupt: %+v", late)
	}
}

func TestLostMemberIsNotKeptOrBilled(t *testing.T) {
	lc := &fakeLC{}
	f, log := newTestFleet(lc, 1, 1)
	f.Create(context.Background(), nil)
	m := f.Members[0]
	at := m.StartedAt.Add(time.Minute)
	m.MarkLost(at)
	f.Pause = func(context.Context, *types.Box) (*types.Box, error) { return nil, types.ErrSandboxStopped }
	m.Unsaved = NewUnsaved(m.Name, DefaultOutputDir)
	f.ApplyAfter(context.Background(), AfterKeep)
	if m.Status != StateRemoved || m.Unsaved != nil || m.LostOutput == nil || !m.EndedAt.Equal(at) || m.AfterError != "" {
		t.Errorf("member = %+v", m)
	}
	if p := m.LostOutput.LostProblem(m); !strings.Contains(p, "Modal has no snapshot") {
		t.Errorf("problem = %s", p)
	}

	// Any other error says nothing about the disk, so the record stays.
	f, log = newTestFleet(lc, 1, 1)
	f.Create(context.Background(), nil)
	m = f.Members[0]
	m.MarkLost(time.Now())
	f.Pause = func(context.Context, *types.Box) (*types.Box, error) { return nil, errors.New("modal is down") }
	m.Unsaved = NewUnsaved(m.Name, DefaultOutputDir)
	f.ApplyAfter(context.Background(), AfterRm)
	if m.Status != StatePauseFailed || m.Unsaved == nil || strings.Contains(m.Unsaved.Problem(m), "billed") {
		t.Errorf("status = %s, problem = %v\n%s", m.Status, m.Unsaved, log)
	}
}
