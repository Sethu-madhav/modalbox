package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// quitDelay is how long after listing what is left another Ctrl-C is ignored, so
// that pressing it several times in a row does not leave sandboxes behind.
const quitDelay = time.Second

// repeatedSignals returns the interrupts that arrive from now on. The one that
// has ended a command's context is not among them.
func repeatedSignals() (signals <-chan os.Signal, stop func()) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	return c, func() { signal.Stop(c) }
}

// finishOrQuit runs work, which after the end of ctx still has to stop, remove or
// pause sandboxes. Saving a disk can take many minutes, so the user can ask what
// is going on with another Ctrl-C, and leave with one more. In that case it
// returns while work is still running, and the process is expected to exit.
func finishOrQuit(ctx context.Context, errOut io.Writer, live *fanout.Live, repeated func() (<-chan os.Signal, func()), work func() error) error {
	done := make(chan error, 1)
	go func() { done <- work() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	signals, stop := repeated()
	defer stop()
	var listed time.Time
	for {
		select {
		case err := <-done:
			return err
		case <-signals:
		}
		switch {
		case listed.IsZero():
			left := live.Status()
			if left == "" {
				left = "  no sandbox; only the summary is missing\n"
			}
			fmt.Fprintf(errOut, "Still working, so that nothing is left billing or lost:\n%sThis can take many minutes if a disk has to be saved. Press Ctrl-C again to exit now and leave them as they are.\n", left)
			listed = time.Now()
		case time.Since(listed) >= quitDelay:
			if left := live.Abandoned(); left != "" {
				fmt.Fprintf(errOut, "Exiting without waiting. These sandboxes may still be running and billed:\n%s", left)
			}
			return &types.ExitError{Code: 130}
		}
	}
}
