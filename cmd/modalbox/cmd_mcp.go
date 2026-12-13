package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/mcp"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newMCPCmd() *cobra.Command {
	return &cobra.Command{
		Use:           "mcp",
		Short:         "Run the Modalbox stdio JSON-RPC 2.0 MCP server",
		Long:          "Exposes Modalbox box management and remote execution tools over stdio JSON-RPC 2.0 (Model Context Protocol). Stdout carries strictly JSON-RPC frames.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			cfg, err := types.LoadConfig()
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

			srv := mcp.NewServer(st, lifecycle, cfg)
			return srv.ServeStdio(ctx, os.Stdin, os.Stdout)
		},
	}
}
