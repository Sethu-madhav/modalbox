package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

// sandboxOwners are the commands that have to end or record sandboxes they
// started before they exit. mcp does the same for itself, see serveMCP.
var sandboxOwners = []string{"run", "fork", "recipe prepare", "up", "wake", "bench"}

// stopOwnersOnHangup makes the sandboxOwners below root react to a closed
// terminal, or to the end of the command their output is piped to, as they do to
// Ctrl-C. By default both end a Go program at once, which would leave its
// sandboxes billing. Other commands, such as ssh, keep the default.
func stopOwnersOnHangup(root *cobra.Command) {
	for _, path := range sandboxOwners {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil || cmd.CommandPath() != root.Name()+" "+path {
			panic("no such command: " + path)
		}
		run := cmd.RunE
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			ctx, stop := context.WithCancel(cmd.Context())
			defer stop()
			// Under nohup the signal is ignored, and the command is to go on.
			if !signal.Ignored(syscall.SIGHUP) {
				var stopHangup context.CancelFunc
				ctx, stopHangup = signal.NotifyContext(ctx, syscall.SIGHUP)
				defer stopHangup()
			}
			// While SIGPIPE is caught, writing to a closed pipe only fails. The
			// signal itself says nothing: a lost network connection raises it
			// too. Notify, not Ignore: child processes would inherit the latter.
			pipe := make(chan os.Signal, 1)
			signal.Notify(pipe, syscall.SIGPIPE)
			defer signal.Stop(pipe)

			cmd.SetContext(ctx)
			cmd.SetOut(&pipeWriter{cmd.OutOrStdout(), stop})
			cmd.SetErr(&pipeWriter{cmd.ErrOrStderr(), stop})
			return run(cmd, args)
		}
	}
}

// pipeWriter calls closed when nobody reads w any more.
type pipeWriter struct {
	w      io.Writer
	closed func()
}

func (p *pipeWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if errors.Is(err, syscall.EPIPE) {
		p.closed()
	}
	return n, err
}
