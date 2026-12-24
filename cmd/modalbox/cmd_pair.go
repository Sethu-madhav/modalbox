package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/proxy"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newPairCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pair <name>",
		Short: "Print copy-paste connection snippets for desktop clients and CLIs",
		Long:  "Displays ready-to-paste setup snippets for Claude Desktop (SSH + SFTP), Codex Desktop, T3 Code (HTTPS/WSS), Cursor / VS Code Remote-SSH, and Claude Code / Codex CLI.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			box, st, err := fetchBox(ctx, cfg, name)
			if err != nil {
				return err
			}
			if st != nil {
				defer st.Close()
			}

			fmt.Fprint(cmd.OutOrStdout(), formatPairOutput(box, cfg))
			return nil
		},
	}
}

func formatPairOutput(box *types.Box, cfg *types.Config) string {
	host := box.SSHHost()
	proxyURL := proxy.BoxProxyURL(box.Name, cfg)
	wsURL := httpToWSURL(proxyURL)

	var b strings.Builder

	fmt.Fprintf(&b, "Pairing instructions for box %q (%s, %s)\n", box.Name, box.Profile, box.Runtime)
	b.WriteString(strings.Repeat("=", 64) + "\n\n")

	// 1. Claude Desktop (Code tab — SSH + SFTP)
	b.WriteString("1. Claude Desktop (Code tab — SSH + SFTP)\n")
	b.WriteString("   ---------------------------------------\n")
	fmt.Fprintf(&b, "   Host:      %s\n", host)
	fmt.Fprintf(&b, "   User:      %s\n", types.DefaultSSHUser)
	b.WriteString("   Workspace: /home/dev/workspace\n")
	b.WriteString("   SFTP:      Enabled automatically via OpenSSH internal-sftp\n")
	b.WriteString("   Note:      Ensure `modalbox init` has added the modalbox block to ~/.ssh/config.\n\n")

	// 2. Codex Desktop (~/.ssh/config -> codex app-server)
	b.WriteString("2. Codex Desktop (~/.ssh/config -> codex app-server)\n")
	b.WriteString("   --------------------------------------------------\n")
	fmt.Fprintf(&b, "   SSH Host:  %s\n", host)
	b.WriteString("   ~/.ssh/config entry (covered automatically by `Host modalbox-*`):\n")
	fmt.Fprintf(&b, "     Host %s\n", host)
	fmt.Fprintf(&b, "       User %s\n", types.DefaultSSHUser)
	fmt.Fprintf(&b, "   App-server command:\n")
	fmt.Fprintf(&b, "     ssh %s -- codex app-server\n\n", host)

	// 3. T3 Code (HTTPS / WSS)
	b.WriteString("3. T3 Code (HTTPS / WSS)\n")
	b.WriteString("   ----------------------\n")
	fmt.Fprintf(&b, "   Proxy HTTPS URL:  %s\n", proxyURL)
	fmt.Fprintf(&b, "   Proxy WSS URL:    %s\n", wsURL)
	if box.AuthToken != "" {
		fmt.Fprintf(&b, "   Bearer Token:     %s\n", box.AuthToken)
	} else if cfg != nil && strings.TrimSpace(cfg.HubURL) != "" {
		// The hub API leaves the box's token out of its answers.
		fmt.Fprintf(&b, "   Bearer Token:     not sent by the hub; run `modalbox pair %s` on the hub's machine to see it\n", box.Name)
	}
	if box.TunnelURL != "" {
		fmt.Fprintf(&b, "   Direct Tunnel:    %s\n", box.TunnelURL)
	}
	if !box.HasService("t3") {
		fmt.Fprintf(&b, "   Note:             t3 service was not enabled at creation (recreate with `modalbox up %s --t3`).\n", box.Name)
	}
	if box.AuthToken != "" && box.TunnelURL != "" {
		fmt.Fprintf(&b, "   Direct check:     curl -H \"Authorization: Bearer %s\" %s/_modalbox/health\n", box.AuthToken, strings.TrimRight(box.TunnelURL, "/"))
	}
	if len(box.ExtraPorts) > 0 {
		b.WriteString("   Preview Ports:\n")
		for _, p := range box.ExtraPorts {
			line := fmt.Sprintf("     :%d -> %s", p, proxy.BoxPortProxyURL(box.Name, p, cfg))
			if direct := box.TunnelURLForPort(p); direct != "" {
				line += fmt.Sprintf(" (tunnel: %s)", direct)
			}
			b.WriteString(line + "\n")
		}
		fmt.Fprintf(&b, "   Inspect all:      modalbox ports %s\n", box.Name)
	}
	b.WriteString("\n")

	// 4. Cursor / VS Code Remote-SSH
	b.WriteString("4. Cursor / VS Code Remote-SSH\n")
	b.WriteString("   ----------------------------\n")
	fmt.Fprintf(&b, "   Cursor:  cursor --remote ssh-remote+%s /home/dev/workspace\n", host)
	fmt.Fprintf(&b, "   VS Code: code --remote ssh-remote+%s /home/dev/workspace\n\n", host)

	// 5. Claude Code / Codex CLI
	b.WriteString("5. Claude Code / Codex CLI\n")
	b.WriteString("   ------------------------\n")
	fmt.Fprintf(&b, "   Claude Code: modalbox ssh %s -- claude\n", box.Name)
	fmt.Fprintf(&b, "   Codex CLI:   modalbox ssh %s -- codex\n", box.Name)
	b.WriteString("\nTip: Auto-configure clients with `modalbox setup claude-desktop` or `modalbox setup claude-code` (or `modalbox setup all`).\n")

	return b.String()
}

func httpToWSURL(raw string) string {
	switch {
	case strings.HasPrefix(raw, "https://"):
		return "wss://" + strings.TrimPrefix(raw, "https://")
	case strings.HasPrefix(raw, "http://"):
		return "ws://" + strings.TrimPrefix(raw, "http://")
	default:
		return raw
	}
}
