//go:build unix

package bench

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// busyProxy writes a ProxyCommand script that stands in for a `modalbox
// ssh-proxy` in the middle of a wake: it never speaks SSH, records its process
// group, and records being asked to stop. It gives up by itself after a minute
// so a failing test cannot leave it running.
func busyProxy(t *testing.T, dir string) (script, pgidFile, stoppedFile string) {
	t.Helper()
	pgidFile = filepath.Join(dir, "pgid")
	stoppedFile = filepath.Join(dir, "stopped")
	script = filepath.Join(dir, "fake-modalbox")
	body := fmt.Sprintf(`#!/bin/sh
trap 'echo stopped > '%[2]s'; exit 143' TERM
ps -o pgid= -p $$ > '%[1]s.tmp' && mv '%[1]s.tmp' '%[1]s'
i=0
while [ $i -lt 60 ]; do
	sleep 1
	i=$((i+1))
done
`, pgidFile, stoppedFile)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, pgidFile, stoppedFile
}

func waitForFile(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Stopping a connect must stop the ProxyCommand that the real ssh client
// started, not only ssh: an orphaned ssh-proxy would carry on waking the box.
func TestConnectCancelStopsProxyCommand(t *testing.T) {
	requireOpenSSH(t)
	script, pgidFile, stoppedFile := busyProxy(t, t.TempDir())
	d, err := NewOpenSSHDriver(OpenSSHOptions{BinaryPath: script})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan bool, 1)
	go func() {
		started <- waitForFile(pgidFile, 20*time.Second)
		cancel()
	}()

	_, _, err = d.Connect(ctx, "modalbox-b")
	if !<-started {
		t.Fatalf("ssh never started the ProxyCommand (Connect err: %v)", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Connect err = %v, want context.Canceled", err)
	}
	if !waitForFile(stoppedFile, 10*time.Second) {
		t.Fatal("the ProxyCommand was not asked to stop when the connect was cancelled")
	}

	// The child runs in its own process group, so a terminal Ctrl-C aimed at
	// the benchmark's group does not reach it.
	raw, err := os.ReadFile(pgidFile)
	if err != nil {
		t.Fatal(err)
	}
	pgid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("ProxyCommand process group %q: %v", raw, err)
	}
	if pgid == syscall.Getpgrp() {
		t.Errorf("ProxyCommand shares the test's process group %d", pgid)
	}
}
