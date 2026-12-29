package core

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ParallelCalls is how many sandboxes modalbox reads or terminates at once when
// it goes through a list of them. Modal's rate limits are unknown.
const ParallelCalls = 8

// throttlePause is how long InParallel waits after Modal refused a call because
// of its rate, before it goes on with one call at a time.
var throttlePause = time.Second

// InParallel calls do for 0 to n-1, at most width at a time, starting them in
// order, and returns when all have ended. Every index gets its call, also after
// others failed or ctx ended, so do has to look at ctx itself.
//
// The SDK repeats a call that failed with ResourceExhausted only if the server
// says when to. So that calling in parallel does not make calls fail that would
// succeed one after the other, the first such error ends the parallel part: do
// is called again for those that got it, and for the first time for the rest,
// one at a time. An error of do is not used for anything else.
func InParallel(ctx context.Context, n, width int, do func(i int) error) {
	if width <= 1 || n <= 1 {
		for i := range n {
			_ = do(i)
		}
		return
	}
	var (
		wg        sync.WaitGroup
		next      atomic.Int64
		throttled atomic.Bool
		refused   = make([]bool, n)
	)
	for range min(width, n) {
		wg.Go(func() {
			for !throttled.Load() {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				if err := do(i); status.Code(err) == codes.ResourceExhausted {
					refused[i] = true
					throttled.Store(true)
				}
			}
		})
	}
	wg.Wait()
	if !throttled.Load() {
		return
	}

	select {
	case <-ctx.Done():
	case <-time.After(throttlePause):
	}
	started := int(next.Load())
	for i := range n {
		if i >= started || refused[i] {
			_ = do(i)
		}
	}
}
