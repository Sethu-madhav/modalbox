package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newInitCmd() *cobra.Command {
	var (
		hubURL        string
		hubToken      string
		sshConfigPath string
		forwardAgent  bool
	)

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize local modalbox state, SSH keypair, and ~/.ssh/config",
		Long:  "Creates ~/.modalbox, initializes state.db and config.toml, generates an SSH keypair if needed, checks Modal/hub connectivity, and writes the managed modalbox block into ~/.ssh/config.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()

			stateDir, err := types.EnsureStateDir()
			if err != nil {
				return err
			}

			dbPath, err := types.StateDBPath()
			if err != nil {
				return err
			}
			st, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			_ = st.Close()

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("hub") {
				cfg.HubURL = strings.TrimSpace(hubURL)
			}
			if cmd.Flags().Changed("hub-token") {
				cfg.HubToken = strings.TrimSpace(hubToken)
			}
			if cmd.Flags().Changed("forward-agent") {
				cfg.ForwardAgent = forwardAgent
			}

			privPath, _, keyCreated, err := ssh.EnsureSSHKeypair(cfg)
			if err != nil {
				return fmt.Errorf("ensure SSH keypair: %w", err)
			}
			if strings.TrimSpace(cfg.SSHKeyPath) == "" {
				cfg.SSHKeyPath = privPath
			}

			if err := types.SaveConfig(cfg); err != nil {
				return err
			}

			if strings.TrimSpace(sshConfigPath) == "" {
				sshConfigPath, err = defaultSSHConfigPath()
				if err != nil {
					return err
				}
			}

			binPath, err := resolveExecutablePath()
			if err != nil {
				return err
			}
			knownHostsPath, err := types.KnownHostsPath()
			if err != nil {
				return err
			}

			blockOpts := ssh.ConfigBlockOptions{
				BinaryPath:     binPath,
				IdentityFile:   privPath,
				KnownHostsPath: knownHostsPath,
				ForwardAgent:   cfg.ForwardAgent,
			}
			if strings.TrimSpace(os.Getenv("MODALBOX_DIR")) != "" {
				blockOpts.ControlPath = filepath.Join(stateDir, "cm-%C")
			}

			if err := ssh.UpdateSSHConfig(sshConfigPath, blockOpts); err != nil {
				return fmt.Errorf("update SSH config %s: %w", sshConfigPath, err)
			}

			configPath, _ := types.ConfigPath()

			fmt.Fprintf(out, "Modalbox initialized:\n")
			fmt.Fprintf(out, "  [OK] State dir:   %s\n", stateDir)
			fmt.Fprintf(out, "  [OK] Database:    %s\n", dbPath)
			fmt.Fprintf(out, "  [OK] Config:      %s\n", configPath)
			if keyCreated {
				fmt.Fprintf(out, "  [OK] SSH key:     %s (created)\n", privPath)
			} else {
				fmt.Fprintf(out, "  [OK] SSH key:     %s (existing)\n", privPath)
			}
			fmt.Fprintf(out, "  [OK] SSH config:  %s (managed block updated -> %s)\n", sshConfigPath, binPath)
			if cfg.ForwardAgent {
				fmt.Fprintf(out, "  [OK] Agent fwd:   enabled (ForwardAgent yes)\n")
			}

			if strings.TrimSpace(cfg.HubURL) != "" {
				hub := core.NewHubClient(cfg.HubURL, cfg.HubToken)
				hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				err := hub.Health(hctx)
				cancel()
				if err != nil {
					fmt.Fprintf(out, "  [WARN] Hub:       %s (configured, unreachable right now: %v)\n", cfg.HubURL, err)
				} else {
					fmt.Fprintf(out, "  [OK] Hub:         %s (reachable)\n", cfg.HubURL)
				}
			} else {
				creds, err := core.ResolveCredentials(cfg)
				if err != nil {
					fmt.Fprintf(out, "  [WARN] Modal auth: not found — run `modal token set` or set MODAL_TOKEN_ID and MODAL_TOKEN_SECRET\n")
				} else {
					fmt.Fprintf(out, "  [OK] Modal auth:  configured (source: %s)\n", creds.Source)
				}
			}

			fmt.Fprintf(out, "\nNext steps:\n")
			if strings.TrimSpace(cfg.HubURL) != "" {
				fmt.Fprintf(out, "  modalbox ls\n")
				fmt.Fprintf(out, "  modalbox ssh <name>\n")
			} else {
				fmt.Fprintf(out, "  modalbox up dev1 --profile dev\n")
				fmt.Fprintf(out, "  modalbox ssh dev1\n")
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&hubURL, "hub", "", "Remote modalbox serve hub URL (e.g. https://hub.example.com or http://192.168.1.10:4321)")
	cmd.Flags().StringVar(&hubToken, "hub-token", "", "Bearer token for authenticating against the hub API")
	cmd.Flags().StringVar(&sshConfigPath, "ssh-config", "", "Path to SSH config file (default ~/.ssh/config)")
	cmd.Flags().BoolVar(&forwardAgent, "forward-agent", false, "Enable OpenSSH ForwardAgent yes in the managed modalbox SSH config block")

	return cmd
}
