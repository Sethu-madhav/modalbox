//go:build !windows

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	hangupHelperEnv  = "MODALBOX_TEST_HANGUP_REMOVED_FILE"
	hangupCommandEnv = "MODALBOX_TEST_HANGUP_COMMAND"
)

// TestHangupHelperProcess is not a test: TestHangup runs it as a process of its
// own, which does what main does with a fake Modal behind the command.
func TestHangupHelperProcess(t *testing.T) {
	removedFile := os.Getenv(hangupHelperEnv)
	if removedFile == "" {
		t.Skip("helper of another test")
	}
	h := newRunHarness(t)
	h.remove = func(_ context.Context, b *types.Box, errOut io.Writer) error {
		for range 100 {
			fmt.Fprintln(errOut, "removing") // to a terminal that may be gone
		}
		f, err := os.OpenFile(removedFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = fmt.Fprintln(f, b.Name)
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // as in main
	defer stop()
	root := newRootCmd()
	name := os.Getenv(hangupCommandEnv)
	cmd, _, err := root.Find([]string{name})
	if err != nil {
		t.Fatal(err)
	}
	cmd.Args = nil
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		deps := h.deps()
		deps.Out, deps.ErrOut = cmd.OutOrStdout(), cmd.ErrOrStderr()
		return runRun(cmd.Context(), deps, runOptions{Count: 2, Command: []string{"sh", "-c", "while :; do echo working; sleep 0.1; done"}, Timeout: 20 * time.Second})
	}
	stopOwnersOnHangup(root)
	root.SetArgs([]string{name})
	if err := root.ExecuteContext(ctx); err != nil {
		t.Logf("%s: %v", name, err)
	}
}

func TestHangup(t *testing.T) {
	hangup := func(p *os.Process, _, _ io.Closer) error { return p.Signal(syscall.SIGHUP) }
	for name, tc := range map[string]struct {
		command string
		nohup   bool
		end     func(p *os.Process, stdout, stderr io.Closer) error
		want    int // sandboxes removed
	}{
		"SIGHUP": {command: "run", end: hangup, want: 2},
		"terminal gone": {command: "run", want: 2, end: func(p *os.Process, stdout, stderr io.Closer) error {
			_, _ = stdout.Close(), stderr.Close()
			return p.Signal(syscall.SIGHUP)
		}},
		"stdout closed": {command: "run", want: 2, end: func(_ *os.Process, stdout, _ io.Closer) error { return stdout.Close() }},
		"nohup": {command: "run", nohup: true, want: 0, end: func(p *os.Process, _, _ io.Closer) error {
			_ = p.Signal(syscall.SIGHUP)
			time.Sleep(500 * time.Millisecond)
			return p.Kill()
		}},
		"interactive command": {command: "ssh", end: hangup, want: 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			removed := filepath.Join(t.TempDir(), "removed")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			args := []string{os.Args[0], "-test.run=^TestHangupHelperProcess$"}
			if tc.nohup {
				args = append([]string{"/bin/sh", "-c", `trap "" HUP; exec "$@"`, "sh"}, args...)
			}
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Env = append(os.Environ(), hangupHelperEnv+"="+removed, hangupCommandEnv+"="+tc.command)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for lines := bufio.NewScanner(stdout); len(seen) < 2 && lines.Scan(); {
				if name, _, ok := strings.Cut(lines.Text(), " working"); ok {
					seen[name] = true
				}
			}
			if len(seen) != 2 {
				t.Error("the sandboxes did not start")
			}
			if err := tc.end(cmd.Process, stdout, stderr); err != nil {
				t.Error(err)
			}
			go io.Copy(io.Discard, stdout)
			go io.Copy(io.Discard, stderr)
			state, _ := cmd.Process.Wait() // unlike cmd.Wait, leaves the pipes alone
			if ctx.Err() != nil {
				t.Fatal("the command did not end")
			}
			data, err := os.ReadFile(removed)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if n := strings.Count(string(data), "run-abc123-"); n != tc.want {
				t.Errorf("%d of 2 sandboxes removed, want %d", n, tc.want)
			}
			ws := state.Sys().(syscall.WaitStatus)
			if tc.command == "ssh" && (!ws.Signaled() || ws.Signal() != syscall.SIGHUP) {
				t.Errorf("ssh ended with %v, want it killed by the signal", state)
			}
			if tc.nohup && ws.Signal() != syscall.SIGKILL {
				t.Errorf("ended with %v, want it to go on until killed", state)
			}
		})
	}
}
