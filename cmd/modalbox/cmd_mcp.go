package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/mcp"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newMCPCmd() *cobra.Command {
	var allowDirs []string
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the Modalbox stdio JSON-RPC 2.0 MCP server",
		Long: "Exposes Modalbox box management, remote execution and batch run tools over stdio JSON-RPC 2.0 (Model Context Protocol). Stdout carries strictly JSON-RPC frames.\n\n" +
			"If the client sends several calls at once, commands in up to 16 different boxes run at the same time. Calls for the same box, and those that create or change boxes, keep their order.\n\n" +
			"Runs started with the modalbox_run tool belong to this server. When the client disconnects, or on Ctrl-C, SIGTERM or SIGHUP (unless started with nohup), the server cancels them and removes " +
			"their sandboxes before it exits. A sandbox with finished output that was not completely copied is paused instead, which can take many minutes. " +
			"If the server is killed outright, Modal ends each sandbox after the run's max_runtime_secs (it pauses persistent sx- sandboxes, profiles dev and lite); `modalbox ls` shows what is left, " +
			"`modalbox rm` removes it, and `modalbox reap` finds sandboxes that were still being created. For work that must outlive the client, use `modalbox run`.\n\n" +
			"Runs may read local files (inputs, env files, recipe files) and write outputs only inside the --allow-dir directories. Without --allow-dir that is the directory the " +
			"server was started in, unless that is or contains your home directory, in which case runs cannot use local files.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			dirs, err := mcp.ResolveAllowedDirs(allowDirs)
			if err != nil {
				return err
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			var lifecycle types.LifecycleClient
			if _, credErr := core.ResolveCredentials(cfg); credErr == nil {
				mc, mcErr := newLifecycleClient(cfg, st)
				if mcErr != nil {
					return mcErr
				}
				defer mc.Close()
				lifecycle = mc
			} else if !errors.Is(credErr, types.ErrAuthRequired) {
				fmt.Fprintf(os.Stderr, "[modalbox mcp] warning: credential check failed: %v\n", credErr)
			}

			srv := mcp.NewServerWithOptions(st, lifecycle, cfg, mcp.WithRuns(mcp.RunsConfig{
				Deps:        newBatchDeps(cfg, st, lifecycle),
				AllowedDirs: dirs,
				Unavailable: refuseHubClient(cfg, "modalbox_run"),
				Log:         os.Stderr,
			}))

			// Only the server may write to the real stdout; anything else in
			// this process that prints ends up on stderr.
			stdout := os.Stdout
			os.Stdout = os.Stderr
			defer func() { os.Stdout = stdout }()
			return serveMCP(cmd.Context(), srv, os.Stdin, stdout)
		},
	}
	cmd.Flags().StringArrayVar(&allowDirs, "allow-dir", nil, "Directory whose files runs may use as inputs and where they may write outputs (repeatable; default: the working directory, see above)")
	return cmd
}

// serveMCP serves until the client disconnects or the process is told to
// stop. By default Go exits at once on two more signals, which would leave
// the sandboxes of active runs billing: SIGHUP, sent when a terminal closes,
// and SIGPIPE, raised by a write to stdout after the client has gone.
func serveMCP(ctx context.Context, srv *mcp.Server, in io.Reader, out io.Writer) error {
	// Under nohup the signal is ignored, and the server is to go on.
	if !signal.Ignored(syscall.SIGHUP) {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGHUP)
		defer stop()
	}
	// Notify, not Ignore: child processes such as ssh would inherit the latter.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	err := srv.ServeStdio(ctx, in, out)
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil // stopped as asked
	}
	return err
}
