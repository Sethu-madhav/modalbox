//go:build !windows

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// The Ctrl-C that ended the context must not count as a repeated one.
func TestRepeatedSignalsLeavesOutTheFirst(t *testing.T) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt) // as in main
	defer stop()
	press := func() {
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
	}
	press()
	<-ctx.Done()
	signals, stopRepeated := repeatedSignals()
	defer stopRepeated()
	select {
	case <-signals:
		t.Fatal("the first Ctrl-C was reported again")
	case <-time.After(200 * time.Millisecond):
	}
	press()
	select {
	case <-signals:
	case <-time.After(5 * time.Second):
		t.Fatal("the second Ctrl-C was not reported")
	}
}
