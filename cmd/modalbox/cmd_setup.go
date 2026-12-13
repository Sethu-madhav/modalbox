package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/setup"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newSetupCmd() *cobra.Command {
	var (
		uninstall     bool
		dryRun        bool
		configPath    string
		sshConfigPath string
	)

	clients := setup.SupportedClients()
	clientNames := make([]string, 0, len(clients))
	for _, c := range clients {
		clientNames = append(clientNames, string(c))
	}

	cmd := &cobra.Command{
		Use:   "setup <" + strings.Join(clientNames, "|") + ">",
		Short: "Configure local AI and editor clients (MCP and SSH) for modalbox",
		Long:  "Automatically installs or removes modalbox MCP server and OpenSSH configuration for Claude Desktop, Claude Code, Codex, Cursor, or all supported clients.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()

			client, err := setup.ParseClientName(args[0])
			if err != nil {
				return err
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			binPath, err := resolveExecutablePath()
			if err != nil {
				return err
			}

			knownHostsPath, err := types.KnownHostsPath()
			if err != nil {
				return err
			}

			// Avoid writing a new SSH keypair to disk during --dry-run or --uninstall.
			var privPath string
			if _, existingPriv, keyErr := ssh.ReadPublicKey(cfg); keyErr == nil && strings.TrimSpace(existingPriv) != "" {
				privPath = existingPriv
			} else if !dryRun && !uninstall {
				if ensuredPriv, _, _, ensErr := ssh.EnsureSSHKeypair(cfg); ensErr == nil {
					privPath = ensuredPriv
				}
			} else {
				privPath = strings.TrimSpace(cfg.SSHKeyPath)
				if privPath == "" {
					privPath, _ = types.DefaultKeyPath()
				}
			}

			var controlPath string
			if stateDir := strings.TrimSpace(os.Getenv("MODALBOX_DIR")); stateDir != "" {
				controlPath = filepath.Join(stateDir, "cm-%C")
			}

			opts := setup.Options{
				BinaryPath:     binPath,
				ConfigPath:     strings.TrimSpace(configPath),
				SSHConfigPath:  strings.TrimSpace(sshConfigPath),
				IdentityFile:   privPath,
				KnownHostsPath: knownHostsPath,
				ControlPath:    controlPath,
				ForwardAgent:   cfg.ForwardAgent,
				Uninstall:      uninstall,
				DryRun:         dryRun,
			}

			results, runErr := setup.Run(ctx, client, opts)
			if len(results) > 0 {
				if renderErr := renderSetupResults(out, results); renderErr != nil && runErr == nil {
					return renderErr
				}
			}
			return runErr
		},
	}

	cmd.Flags().BoolVar(&uninstall, "uninstall", false, "Remove modalbox configuration from the target client(s)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview planned changes without modifying files or running commands")
	cmd.Flags().StringVar(&configPath, "config", "", "Override path to client config file (single client only)")
	cmd.Flags().StringVar(&sshConfigPath, "ssh-config", "", "Override path to SSH config file (default ~/.ssh/config)")

	return cmd
}

func renderSetupResults(w io.Writer, results []setup.Result) error {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "CLIENT\tSTATUS\tTARGET\tDETAIL")
	for _, r := range results {
		target := r.Target
		if target == "" {
			target = "-"
		}
		detail := r.Detail
		if detail == "" {
			detail = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Client, r.Status, target, detail)
	}
	return tw.Flush()
}
