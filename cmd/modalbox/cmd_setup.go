package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/mcp"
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
		allowDirs     []string
	)

	clients := setup.SupportedClients()
	clientNames := make([]string, 0, len(clients))
	for _, c := range clients {
		clientNames = append(clientNames, string(c))
	}

	cmd := &cobra.Command{
		Use:   "setup <" + strings.Join(clientNames, "|") + ">",
		Short: "Configure local AI and editor clients (MCP and SSH) for modalbox",
		Long: "Automatically installs or removes modalbox MCP server and OpenSSH configuration for Claude Desktop, Claude Code, Codex, Cursor, or all supported clients.\n\n" +
			"Batch runs a client starts through MCP can use local files (inputs, env files, recipe files, collected outputs) only in directories the server allows: those given with " +
			"--allow-dir, otherwise the directory the client starts the server in, and none if that is or contains your home directory, as with some desktop clients. " +
			"Running setup again without --allow-dir keeps the directories registered before; with it, they are replaced; --uninstall removes the whole registration. " +
			"An env block, other settings and arguments you added to the registration are kept. The exceptions are Claude Code (when `claude` is installed) and Codex (which uses `codex mcp add`): those CLIs cannot carry over an env block and " +
			"other settings, so setup warns before it replaces a registration that has them (--dry-run shows it without changing anything). When `codex` is not on PATH or --config is given for Codex, setup prints a TOML snippet instead of editing config.toml.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()

			client, err := setup.ParseClientName(args[0])
			if err != nil {
				return err
			}

			var dirs []string
			if len(allowDirs) > 0 {
				if uninstall {
					return errors.New("--allow-dir cannot be used with --uninstall")
				}
				// The server's own rule, so it accepts what is registered here.
				if dirs, err = mcp.ResolveAllowedDirs(allowDirs); err != nil {
					return err
				}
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
				AllowDirs:      dirs,
				Uninstall:      uninstall,
				DryRun:         dryRun,
				Warn: func(client setup.ClientName, text string) {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s: %s.\n", client, text)
				},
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
	cmd.Flags().StringArrayVar(&allowDirs, "allow-dir", nil, "Directory whose files MCP runs may use as inputs and where they may write outputs (repeatable; default: keep those registered before, if any)")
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
	if err := tw.Flush(); err != nil {
		return err
	}

	hint := false
	for _, r := range results {
		if r.Note != "" {
			fmt.Fprintf(w, "Note: %s: %s.\n", r.Client, r.Note)
		}
		if r.Snippet != "" {
			fmt.Fprintf(w, "\nSnippet for %s (%s):\n%s\n", r.Client, r.Target, r.Snippet)
		}
		hint = hint || r.Registered && len(r.AllowDirs) == 0
	}
	if hint {
		fmt.Fprintln(w, "Hint: MCP runs can use local files only in the directory the client starts modalbox in, and none if that is / or your home directory; add --allow-dir DIR to allow one.")
	}
	return nil
}
