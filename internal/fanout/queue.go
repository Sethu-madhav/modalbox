package fanout

import (
	"context"
	"slices"
	"sync"
)

// Item states.
const (
	ItemPending     = "pending"
	ItemRunning     = "running"
	ItemDone        = "done"
	ItemFailed      = "failed"
	ItemNotRun      = "not run"
	ItemInterrupted = "interrupted"
)

// Attempt is one run of an item on one worker.
type Attempt struct {
	Sandbox    string `json:"sandbox"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	// TerminationReason is why the sandbox ended, if that is what ended the
	// attempt (see types.TerminationReason).
	TerminationReason string `json:"termination_reason,omitempty"`
	// NotCounted marks an attempt that failed because of the worker's sandbox and
	// not the item: the command never started, or Modal took the sandbox away. It
	// does not use up a retry.
	NotCounted bool `json:"not_counted,omitempty"`
}

// Item is one unit of work in a Queue. Only the queue's methods change it, for
// the worker that holds the item: from Next until Release, Interrupt or a Finish
// that is not final, and after a final one for good. That worker may read it.
// Others use Snapshot until the queue is drained.
type Item struct {
	Index    int       `json:"index"`
	Value    string    `json:"item"`
	Status   string    `json:"status"`
	Attempts []Attempt `json:"attempts,omitempty"`
	// Output is where the item's collected output was written, if any.
	Output       string `json:"output,omitempty"`
	CollectNote  string `json:"collect_note,omitempty"`
	CollectError string `json:"collect_error,omitempty"`

	failures int
	tried    map[string]bool
}

// LastAttempt returns the item's most recent attempt, or nil.
func (it *Item) LastAttempt() *Attempt {
	if len(it.Attempts) == 0 {
		return nil
	}
	return &it.Attempts[len(it.Attempts)-1]
}

// Queue hands items to workers. A failed item is re-queued up to retries
// times, preferably onto a worker that has not tried it yet: a worker never
// takes an item it already tried while another live worker that has not
// tried it could still take it.
type Queue struct {
	mu       sync.Mutex
	cond     *sync.Cond
	items    []*Item
	pending  []*Item
	inFlight map[*Item]bool // true once the item's command has started
	live     map[string]bool
	waiting  []string // workers waiting in Next, the longest waiting first
	retries  int
	stopped  bool
}

// NewQueue returns a queue of values; each may be retried up to retries times
// after a failure.
func NewQueue(values []string, retries int) *Queue {
	return ContinueQueue(values, retries, nil)
}

// ContinueQueue is NewQueue for values of which some are finished already. done
// has those by index. No worker gets them, but Items and Close include them.
func ContinueQueue(values []string, retries int, done map[int]*Item) *Queue {
	q := &Queue{
		inFlight: map[*Item]bool{},
		live:     map[string]bool{},
		retries:  max(retries, 0),
	}
	q.cond = sync.NewCond(&q.mu)
	for i, v := range values {
		if it := done[i]; it != nil {
			q.items = append(q.items, it)
			continue
		}
		it := &Item{Index: i, Value: v, Status: ItemPending, tried: map[string]bool{}}
		q.items = append(q.items, it)
		q.pending = append(q.pending, it)
	}
	return q
}

// Items returns every item in input order.
func (q *Queue) Items() []*Item { return q.items }

// Join registers a live worker.
func (q *Queue) Join(worker string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.live[worker] = true
	q.cond.Broadcast()
}

// Leave unregisters a worker (finished or broken), so others stop waiting for
// it to take items they already tried.
func (q *Queue) Leave(worker string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.live, worker)
	q.cond.Broadcast()
}

// Stop makes every Next call return false; items not finished are marked
// interrupted by Close.
func (q *Queue) Stop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stopped = true
	q.cond.Broadcast()
}

// Next blocks until worker can take an item, and returns it, or returns false
// when there is nothing left for this worker: the queue is stopped or ctx is
// done, or nothing is pending and enough other workers wait for the items in
// flight that could still come back (see dismissSpare).
func (q *Queue) Next(ctx context.Context, worker string) (*Item, bool) {
	stop := context.AfterFunc(ctx, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.cond.Broadcast()
	})
	defer stop()

	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting = append(q.waiting, worker)
	defer func() { q.dismiss(worker) }()
	for {
		if q.stopped || ctx.Err() != nil {
			return nil, false
		}
		if it := q.pick(worker); it != nil {
			it.Status = ItemRunning
			it.tried[worker] = true
			q.inFlight[it] = false
			return it, true
		}
		if len(q.pending) == 0 {
			q.dismissSpare()
		}
		if !slices.Contains(q.waiting, worker) {
			return nil, false
		}
		q.cond.Wait()
	}
}

// pick removes and returns the first pending item worker should take now.
func (q *Queue) pick(worker string) *Item {
	idx := -1
	for i, it := range q.pending {
		if !it.tried[worker] {
			idx = i
			break
		}
	}
	if idx < 0 {
		for i, it := range q.pending {
			if !q.otherCouldTake(it, worker) {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		return nil
	}
	it := q.pending[idx]
	q.pending = append(q.pending[:idx], q.pending[idx+1:]...)
	return it
}

func (q *Queue) otherCouldTake(it *Item, worker string) bool {
	for w := range q.live {
		if w != worker && !it.tried[w] {
			return true
		}
	}
	return false
}

// dismissSpare ends the wait of workers that are not needed any more, because a
// waiting worker's sandbox is billed. An item in flight can come back by failing with
// retries left. For each time that this can still happen, one worker is kept that has
// not tried the item, as far as there are any, so that every retry finds the worker
// it would have found if all had stayed. Those that have waited longest go first:
// theirs are the sandboxes that Modal stops first for being idle.
//
// Nobody is dismissed before every command has started, because until then a broken
// sandbox can release its item. That costs little: commands start within seconds, or
// a sandbox that cannot start one is given up. A started item can be released too, if
// Modal takes its sandbox away. Nobody waits for that, because it would keep idle
// sandboxes billed until the last command ends; the lost sandbox is replaced.
func (q *Queue) dismissSpare() {
	var back []*Item
	need := 0
	for it, started := range q.inFlight {
		if !started {
			return
		}
		if n := q.retries - it.failures; n > 0 {
			back = append(back, it)
			need += n
		}
	}
	for _, w := range slices.Clone(q.waiting) {
		if q.isSpare(w, back, need) {
			q.dismiss(w)
			q.cond.Broadcast()
		}
	}
}

// isSpare reports whether, without worker, each item in back still has need workers
// waiting that are as good for it: that have not tried it, unless worker has too.
func (q *Queue) isSpare(worker string, back []*Item, need int) bool {
	for _, it := range back {
		n := 0
		for _, w := range q.waiting {
			if w != worker && (!it.tried[w] || it.tried[worker]) {
				n++
			}
		}
		if n < need {
			return false
		}
	}
	return true
}

func (q *Queue) dismiss(worker string) {
	q.waiting = slices.DeleteFunc(q.waiting, func(w string) bool { return w == worker })
}

// Started tells the queue that the command of an item taken with Next is
// running, so that nobody waits for the item to be released any more (it still can be).
func (q *Queue) Started(it *Item) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.inFlight[it]; ok {
		q.inFlight[it] = true
		q.cond.Broadcast()
	}
}

// Finish records a started attempt of an item taken with Next. A failed item
// with retries left goes back to the front of the queue; the result reports
// whether this was the item's final attempt.
func (q *Queue) Finish(it *Item, a Attempt, ok bool) (final bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.inFlight, it)
	it.Attempts = append(it.Attempts, a)
	defer q.cond.Broadcast()
	if ok {
		it.Status = ItemDone
		return true
	}
	it.failures++
	if it.failures <= q.retries && !q.stopped {
		it.Status = ItemPending
		q.pending = append([]*Item{it}, q.pending...)
		return false
	}
	it.Status = ItemFailed
	return true
}

// Collected records what became of the output of an item after its final attempt.
func (q *Queue) Collected(it *Item, output, note, errText string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	it.Output, it.CollectNote, it.CollectError = output, note, errText
}

// Snapshot returns a copy of it as it is now, whoever holds it.
func (q *Queue) Snapshot(it *Item) Item {
	q.mu.Lock()
	defer q.mu.Unlock()
	return Item{
		Index: it.Index, Value: it.Value, Status: it.Status, Attempts: slices.Clone(it.Attempts),
		Output: it.Output, CollectNote: it.CollectNote, CollectError: it.CollectError,
	}
}

// Pending reports whether an item is waiting for a worker.
func (q *Queue) Pending() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending) > 0 && !q.stopped
}

// Release returns an item to the front of the queue without using up a retry,
// for an attempt that never started because the worker's sandbox failed, or that
// was cut short because Modal took the sandbox away. The attempt is recorded with
// NotCounted set. The caller must not take items on that sandbox again, or the
// item could be tried for ever.
func (q *Queue) Release(it *Item, a Attempt) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.inFlight, it)
	a.NotCounted = true
	it.Attempts = append(it.Attempts, a)
	it.Status = ItemPending
	q.pending = append([]*Item{it}, q.pending...)
	q.cond.Broadcast()
}

// Interrupt records that a held item was stopped by Ctrl-C.
func (q *Queue) Interrupt(it *Item, a Attempt) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.inFlight, it)
	it.Attempts = append(it.Attempts, a)
	it.Status = ItemInterrupted
	q.cond.Broadcast()
}

// Close marks every item still pending as not run (or interrupted, after
// Stop) and returns the counts per final state.
func (q *Queue) Close() map[string]int {
	q.mu.Lock()
	defer q.mu.Unlock()
	counts := map[string]int{}
	for _, it := range q.items {
		if it.Status == ItemPending || it.Status == ItemRunning {
			if q.stopped {
				it.Status = ItemInterrupted
			} else {
				it.Status = ItemNotRun
			}
		}
		counts[it.Status]++
	}
	q.pending = nil
	return counts
}
