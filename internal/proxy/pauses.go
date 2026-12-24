package proxy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// closeControlMaster is a variable so that tests leave the user's SSH sessions
// alone.
var closeControlMaster = ssh.CloseControlMaster

// pauseTracker keeps the hub from exiting in the middle of a pause, which goes on
// when the client that asked for it disconnects. The zero value is ready to use.
type pauseTracker struct {
	mu       sync.Mutex
	stopping bool
	active   map[*activePause]struct{}
	failed   []error // pauses that failed after stop
}

type activePause struct {
	box    string
	cancel context.CancelFunc
	ended  chan struct{}
}

// start returns a context for pausing the named box, which ends after
// types.PauseTimeout or with stop, but not with ctx. The caller must call done
// with the result. ok is false after stop.
func (t *pauseTracker) start(ctx context.Context, box string) (pauseCtx context.Context, done func(error), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopping {
		return nil, nil, false
	}
	pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.PauseTimeout)
	p := &activePause{box: box, cancel: cancel, ended: make(chan struct{})}
	if t.active == nil {
		t.active = make(map[*activePause]struct{})
	}
	t.active[p] = struct{}{}
	return pauseCtx, func(err error) {
		cancel()
		t.mu.Lock()
		defer t.mu.Unlock()
		delete(t.active, p)
		if t.stopping && err != nil {
			t.failed = append(t.failed, fmt.Errorf("box %q was not paused before the hub stopped, so it may still be running: %w", box, err))
		}
		close(p.ended)
	}, true
}

// stop refuses new pauses and cancels the ones under way. One that still waits
// for its snapshot then fails and leaves the box running. One that has its
// snapshot goes on to end the sandbox and save the box.
func (t *pauseTracker) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopping = true
	for p := range t.active {
		p.cancel()
	}
}

// wait returns once the pauses under way at stop have ended, or after timeout.
// The error names the boxes that may still be running.
func (t *pauseTracker) wait(timeout time.Duration) error {
	t.mu.Lock()
	var ended []chan struct{}
	for p := range t.active {
		ended = append(ended, p.ended)
	}
	t.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for _, ch := range ended {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	errs := slices.Clone(t.failed)
	if len(t.active) > 0 {
		var names []string
		for p := range t.active {
			names = append(names, p.box)
		}
		slices.Sort(names)
		errs = append(errs, fmt.Errorf("the hub stopped before these boxes were paused, so they may still be running: %s", strings.Join(names, ", ")))
	}
	return errors.Join(errs...)
}
