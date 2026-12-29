package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// until waits for cond, and returns an error if that takes too long.
func until(ctx context.Context, cond func() bool) error {
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return errors.New("waited in vain")
		}
	}
	return nil
}

// over is how many sandboxes were paused or terminated.
func (f *lostFake) over() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.paused) + len(f.terminated)
}

// While one long item can still be tried again, only as many idle sandboxes stay as it
// has retries left. The retry goes to one of them.
func TestRunIdleSandboxesLeaveBeforeTheLastItemEnds(t *testing.T) {
	const count = 6
	for _, after := range []string{fanout.AfterRm, fanout.AfterPause} {
		for retries := 1; retries <= 2; retries++ {
			t.Run(fmt.Sprintf("%s/%d", after, retries), func(t *testing.T) {
				f := newLostFake()
				tries := 0
				f.command = func(ctx context.Context, _ string, env map[string]string) (int, error) {
					if env["MODALBOX_ITEM"] != "long" {
						return 0, nil
					}
					tries++ // never two at a time
					if err := until(ctx, func() bool { return f.over() >= count-1-retries+tries-1 }); err != nil {
						t.Errorf("try %d: %d sandboxes have left: %v", tries, f.over(), err)
						return -1, err
					}
					if tries <= retries {
						return 1, nil
					}
					return 0, nil
				}
				dir := t.TempDir()
				res, err, _ := runLost(t, f, Options{Count: count, Items: []string{"long", "a", "b", "c", "d", "e"}, Retries: retries, After: after, CollectDir: dir})
				if err != nil || !res.OK {
					t.Fatalf("err = %v", err)
				}
				tried := map[string]bool{}
				for _, a := range res.Items[0].Attempts {
					tried[a.Sandbox] = true
				}
				if len(res.Items[0].Attempts) != 1+retries || len(tried) != 1+retries {
					t.Errorf("attempts = %+v, want each in another sandbox", res.Items[0].Attempts)
				}
				want := fanout.StateRemoved
				if after == fanout.AfterPause {
					want = fanout.StatePaused
				}
				var seconds float64
				for _, s := range res.Sandboxes {
					if s.Status != want || s.EndedAt.IsZero() || s.Unsaved != nil {
						t.Errorf("%s: %s, ended at %v", s.Name, s.Status, s.EndedAt)
					}
					seconds += s.EndedAt.Sub(s.StartedAt).Seconds()
				}
				if d := res.Estimate.SandboxSeconds - seconds; d < -1e-6 || d > 1e-6 || len(res.Sandboxes) != count {
					t.Errorf("estimate is for %v s of %d sandboxes, want %v s", res.Estimate.SandboxSeconds, len(res.Sandboxes), seconds)
				}
			})
		}
	}
}

func TestRunAfterKeepLeavesIdleSandboxesRunning(t *testing.T) {
	f := newLostFake()
	f.command = func(_ context.Context, _ string, env map[string]string) (int, error) {
		if env["MODALBOX_ITEM"] == "bad" {
			return 1, nil
		}
		return 0, nil
	}
	deps, st := historyDeps(t, &runFake{})
	deps.Lifecycle = f
	res, err := Run(context.Background(), deps, Options{Count: 4, Items: []string{"bad", "a", "b", "c"}, Retries: 1, After: fanout.AfterKeep, Command: []string{"work"}})
	if err == nil || len(res.Problems) != 1 || len(res.Items[0].Attempts) != 2 {
		t.Fatalf("err = %v, item = %+v", err, res.Items[0])
	}
	if f.over() != 0 || res.Estimate.StillRunning != 4 {
		t.Errorf("%d sandboxes were ended, %d count as running, want none and 4", f.over(), res.Estimate.StillRunning)
	}
	for _, s := range res.Sandboxes {
		if s.Status != fanout.StateRunning {
			t.Errorf("%s is %s", s.Name, s.Status)
		}
	}
	rec, items := mustGetRun(t, st)
	if rec.ItemsDone != 3 || rec.ItemsFailed != 1 || len(items) != 4 || items[0].Status != fanout.ItemFailed {
		t.Errorf("record = %+v", rec)
	}
}

// The only sandbox that still waits is lost, and then the item fails, or its sandbox is
// lost too. The item has to end up in a sandbox that works, unless both have ended for
// a reason that forbids a replacement.
func TestRunItemComesBackAfterTheWaitingSandboxWasLost(t *testing.T) {
	for name, tc := range map[string]struct {
		waiter types.TerminationReason
		worker types.TerminationReason // "" if the command just fails
		notice bool                    // the run finds out about the waiter during the wait
		want   string                  // the item's status
	}{
		"preempted":           {types.TerminationPreempted, "", false, "done"},
		"preempted, noticed":  {types.TerminationPreempted, "", true, "done"},
		"idle, noticed":       {types.TerminationIdleTimeout, "", true, "done"},
		"unknown":             {types.TerminationUnknown, "", false, "done"},
		"both preempted":      {types.TerminationPreempted, types.TerminationPreempted, true, "done"},
		"idle, then OOM":      {types.TerminationIdleTimeout, types.TerminationMemoryLimit, true, "done"},
		"idle, then limit":    {types.TerminationIdleTimeout, types.TerminationTimeout, true, "not run"},
		"preempted and limit": {types.TerminationPreempted, types.TerminationTimeout, true, "done"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLostFake()
			first := true
			f.command = func(ctx context.Context, box string, env map[string]string) (int, error) {
				if env["MODALBOX_ITEM"] != "long" || !first {
					return 0, nil
				}
				first = false
				if err := until(ctx, func() bool { return f.over() == 2 }); err != nil {
					t.Error(err)
				}
				for _, waiter := range f.created() {
					f.mu.Lock()
					gone := waiter == box || slices.Contains(f.terminated, waiter)
					f.mu.Unlock()
					if !gone {
						f.end(waiter, tc.waiter)
					}
				}
				if tc.notice {
					time.Sleep(10 * time.Millisecond) // many times the interval below; harmless if not enough
				}
				if tc.worker != "" {
					return f.lose(box, tc.worker)
				}
				return 1, nil
			}
			st := forkStore(t)
			var log bytes.Buffer
			deps := lostDeps(st, f, &log)
			if tc.notice {
				deps.WatchInterval = time.Millisecond
			}
			res, err := Run(context.Background(), deps, Options{Count: 4, Items: []string{"long", "a", "b", "c"}, Retries: 1, Command: []string{"work"}})
			requireTornDown(t, f, st, res)
			long := res.Items[0]
			// A sandbox that was not replaced is a problem, whatever became of the item.
			if long.Status != tc.want {
				t.Errorf("err = %v, item = %+v\n%s", err, long, &log)
			}
			if tc.want != "done" && (err == nil || !strings.Contains(err.Error(), `item #0 "long"`)) {
				t.Errorf("err = %v, want the item named", err)
			}
		})
	}
}

func TestRunInterruptedWhileASandboxWaits(t *testing.T) {
	f := newLostFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.command = func(ctx context.Context, _ string, env map[string]string) (int, error) {
		if env["MODALBOX_ITEM"] != "long" {
			return 0, nil
		}
		if err := until(ctx, func() bool { return f.over() == 2 }); err != nil {
			t.Error(err)
		}
		cancel()
		<-ctx.Done()
		return -1, ctx.Err()
	}
	st := forkStore(t)
	res, err := Run(ctx, lostDeps(st, f, io.Discard), Options{Count: 4, Items: []string{"long", "a", "b", "c"}, Retries: 1, Command: []string{"work"}})
	if err == nil || !res.Interrupted || res.Items[0].Status != fanout.ItemInterrupted {
		t.Errorf("err = %v, item = %+v", err, res.Items[0])
	}
	requireTornDown(t, f, st, res)
	js, err := json.Marshal(res)
	if err != nil || strings.Count(string(js), `"status":"removed"`) != 4 || strings.Count(string(js), `"status":"done"`) != 3 {
		t.Errorf("JSON = %s, %v", js, err)
	}
}

func TestRunWhereEveryItemFails(t *testing.T) {
	f := newLostFake()
	f.command = func(context.Context, string, map[string]string) (int, error) { return 1, nil }
	items := make([]string, 40)
	for i := range items {
		items[i] = fmt.Sprint(i)
	}
	res, err, _ := runLost(t, f, Options{Count: 8, Items: items, Retries: 2})
	if err == nil {
		t.Fatal("no error")
	}
	for _, it := range res.Items {
		tried := map[string]bool{}
		for _, a := range it.Attempts {
			tried[a.Sandbox] = true
		}
		if it.Status != fanout.ItemFailed || len(it.Attempts) != 3 || len(tried) != 3 {
			t.Errorf("item = %+v", it)
		}
	}
}
