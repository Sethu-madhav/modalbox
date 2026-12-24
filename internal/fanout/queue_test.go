package fanout

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func nextWithin(t *testing.T, q *Queue, ctx context.Context, worker string, d time.Duration) (*Item, bool, bool) {
	t.Helper()
	type res struct {
		it *Item
		ok bool
	}
	ch := make(chan res, 1)
	go func() {
		it, ok := q.Next(ctx, worker)
		ch <- res{it, ok}
	}()
	select {
	case r := <-ch:
		return r.it, r.ok, true
	case <-time.After(d):
		return nil, false, false
	}
}

func TestQueueEveryItemOnceWithConcurrentWorkers(t *testing.T) {
	values := make([]string, 50)
	for i := range values {
		values[i] = fmt.Sprintf("v%d", i)
	}
	q := NewQueue(values, 0)
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for w := range 4 {
		name := fmt.Sprintf("w%d", w)
		q.Join(name)
		wg.Go(func() {
			defer q.Leave(name)
			for {
				it, ok := q.Next(context.Background(), name)
				if !ok {
					return
				}
				mu.Lock()
				seen[it.Value]++
				mu.Unlock()
				q.Finish(it, Attempt{Sandbox: name}, true)
			}
		})
	}
	wg.Wait()
	if len(seen) != len(values) {
		t.Fatalf("saw %d distinct items, want %d", len(seen), len(values))
	}
	for v, n := range seen {
		if n != 1 {
			t.Errorf("%s ran %d times", v, n)
		}
	}
	if counts := q.Close(); counts[ItemDone] != len(values) {
		t.Fatalf("counts = %v", counts)
	}
}

func TestQueueRetryPrefersAnotherWorker(t *testing.T) {
	ctx := context.Background()
	q := NewQueue([]string{"x"}, 1)
	q.Join("a")
	q.Join("b")

	it, ok := q.Next(ctx, "a")
	if !ok || it.Value != "x" {
		t.Fatalf("a should get x")
	}
	if final := q.Finish(it, Attempt{Sandbox: "a", Error: "boom"}, false); final {
		t.Fatalf("first failure with a retry left must not be final")
	}

	// a already tried x and b (live) has not: a must wait, not retry it itself.
	if _, _, returned := nextWithin(t, q, ctx, "a", 150*time.Millisecond); returned {
		t.Fatalf("a took (or gave up on) its own failed item while b could take it")
	}
	it2, ok, returned := nextWithin(t, q, ctx, "b", time.Second)
	if !returned || !ok || it2 != it {
		t.Fatalf("b should take the retry (returned=%v ok=%v)", returned, ok)
	}
	if final := q.Finish(it2, Attempt{Sandbox: "b"}, true); !final {
		t.Fatalf("success is final")
	}
	if it.Status != ItemDone || len(it.Attempts) != 2 || it.Attempts[0].Sandbox != "a" || it.Attempts[1].Sandbox != "b" {
		t.Fatalf("item = %+v", it)
	}
}

func TestQueueRetrySameWorkerWhenAlone(t *testing.T) {
	ctx := context.Background()
	q := NewQueue([]string{"x"}, 1)
	q.Join("a")
	q.Join("b")
	it, _ := q.Next(ctx, "a")
	q.Finish(it, Attempt{Sandbox: "a"}, false)
	q.Leave("b") // b's sandbox died: a is the only one left.
	it2, ok, returned := nextWithin(t, q, ctx, "a", time.Second)
	if !returned || !ok || it2 != it {
		t.Fatalf("a should retry x itself once no other worker is live")
	}
	if final := q.Finish(it2, Attempt{Sandbox: "a", Error: "boom again"}, false); !final {
		t.Fatalf("second failure with retries=1 must be final")
	}
	if it.Status != ItemFailed || len(it.Attempts) != 2 {
		t.Fatalf("item = %+v", it)
	}
	if _, ok := q.Next(ctx, "a"); ok {
		t.Fatalf("nothing left")
	}
}

func TestQueueIdleWorkerWaitsOnlyWhileARetryIsPossible(t *testing.T) {
	ctx := context.Background()

	// No retries: an idle worker leaves at once even while others are busy with
	// a command that has started.
	q := NewQueue([]string{"x"}, 0)
	q.Join("a")
	q.Join("b")
	x, ok := q.Next(ctx, "a")
	if !ok {
		t.Fatal("a should take x")
	}
	q.Started(x)
	if _, ok, returned := nextWithin(t, q, ctx, "b", time.Second); !returned || ok {
		t.Fatalf("b must exit when nothing can come back (returned=%v ok=%v)", returned, ok)
	}

	// With retries: b waits while a's item could still fail and come back,
	// then exits when it succeeds.
	q = NewQueue([]string{"y"}, 2)
	q.Join("a")
	q.Join("b")
	it, _ := q.Next(ctx, "a")
	q.Started(it)
	done := make(chan bool, 1)
	go func() {
		_, ok := q.Next(ctx, "b")
		done <- ok
	}()
	select {
	case <-done:
		t.Fatal("b must wait while a retry is possible")
	case <-time.After(100 * time.Millisecond):
	}
	q.Finish(it, Attempt{Sandbox: "a"}, true)
	select {
	case ok := <-done:
		if ok {
			t.Fatal("b should get nothing")
		}
	case <-time.After(time.Second):
		t.Fatal("b did not exit after the last item succeeded")
	}
}

func TestQueueIdleWorkerWaitsUntilCommandsHaveStarted(t *testing.T) {
	ctx := context.Background()
	for _, broken := range []bool{true, false} {
		q := NewQueue([]string{"x"}, 0)
		q.Join("a")
		q.Join("b")
		it, _ := q.Next(ctx, "a")
		type next struct {
			it *Item
			ok bool
		}
		got := make(chan next, 1)
		go func() {
			it, ok := q.Next(ctx, "b")
			got <- next{it, ok}
		}()
		select {
		case <-got:
			t.Fatal("b must wait: a's sandbox may turn out to be broken")
		case <-time.After(100 * time.Millisecond):
		}
		if broken {
			q.Release(it, Attempt{Sandbox: "a"})
			q.Leave("a")
		} else {
			q.Started(it)
		}
		select {
		case n := <-got:
			if n.ok != broken || broken && n.it != it {
				t.Errorf("broken=%v: b got %v, %v", broken, n.it, n.ok)
			}
		case <-time.After(time.Second):
			t.Fatalf("broken=%v: b is still waiting", broken)
		}
	}
}

func TestQueueReleaseDoesNotUseARetry(t *testing.T) {
	ctx := context.Background()
	q := NewQueue([]string{"x"}, 0)
	q.Join("a")
	q.Join("b")
	it, _ := q.Next(ctx, "a")
	q.Release(it, Attempt{Sandbox: "a", Error: "start command: sandbox gone"})
	q.Leave("a")
	it2, ok := q.Next(ctx, "b")
	if !ok || it2 != it {
		t.Fatal("released item should be handed to b")
	}
	q.Finish(it2, Attempt{Sandbox: "b"}, true)
	if it.Status != ItemDone || len(it.Attempts) != 2 || !it.Attempts[0].NotCounted || it.Attempts[1].NotCounted {
		t.Fatalf("item = %+v", it)
	}
}

func TestQueueStopAndCancelUnblockAndClose(t *testing.T) {
	q := NewQueue([]string{"x", "y", "z"}, 3)
	q.Join("a")
	q.Join("b")
	it, _ := q.Next(context.Background(), "a")
	q.Finish(it, Attempt{Sandbox: "a"}, false) // pending again, tried by a

	ctx, cancel := context.WithCancel(context.Background())
	// a takes y (untried), then x is left for b; make a wait on z after taking it.
	ya, _ := q.Next(ctx, "a")
	za, _ := q.Next(ctx, "a")
	_ = ya
	_ = za
	waiting := make(chan bool, 1)
	go func() {
		_, ok := q.Next(ctx, "a") // only x left, tried by a, b live: waits
		waiting <- ok
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case ok := <-waiting:
		if ok {
			t.Fatal("cancelled Next must return false")
		}
	case <-time.After(time.Second):
		t.Fatal("ctx cancel did not unblock Next")
	}

	q.Stop()
	if _, ok := q.Next(context.Background(), "b"); ok {
		t.Fatal("Next after Stop must return false")
	}
	q.Interrupt(ya, Attempt{Sandbox: "a", Error: ErrInterrupted})
	if final := q.Finish(za, Attempt{Sandbox: "a"}, false); !final {
		t.Fatal("no re-queue after Stop")
	}
	counts := q.Close()
	if counts[ItemInterrupted] != 2 || counts[ItemFailed] != 1 {
		t.Fatalf("counts = %v", counts)
	}
}

func TestQueueNotRunWhenAllWorkersGone(t *testing.T) {
	q := NewQueue([]string{"x", "y"}, 0)
	counts := q.Close()
	if counts[ItemNotRun] != 2 {
		t.Fatalf("counts = %v", counts)
	}
}

func TestContinueQueue(t *testing.T) {
	done := &Item{Index: 1, Value: "b", Status: ItemDone, Output: "/out/b"}
	q := ContinueQueue([]string{"a", "b", "c"}, 1, map[int]*Item{1: done})
	q.Join("w")
	var got []int
	for {
		it, ok, returned := nextWithin(t, q, context.Background(), "w", 5*time.Second)
		if !returned {
			t.Fatal("Next blocks although nothing is left")
		}
		if !ok {
			break
		}
		got = append(got, it.Index)
		q.Finish(it, Attempt{Sandbox: "w"}, true)
	}
	if fmt.Sprint(got) != "[0 2]" {
		t.Errorf("handed out %v", got)
	}
	if items := q.Items(); len(items) != 3 || items[1] != done || q.Snapshot(done).Output != "/out/b" {
		t.Errorf("items = %+v", items)
	}
	if counts := q.Close(); counts[ItemDone] != 3 || len(done.Attempts) != 0 {
		t.Errorf("counts = %v, done = %+v", counts, done)
	}
}
