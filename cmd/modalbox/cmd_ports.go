package main

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/proxy"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type portEntry struct {
	Port      int    `json:"port"`
	Role      string `json:"role"`
	ProxyURL  string `json:"proxy_url"`
	TunnelURL string `json:"tunnel_url,omitempty"`
}

func newPortsCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "ports <name>",
		Short: "Show exposed ports and preview URLs for a devbox",
		Long:  "Lists every exposed encrypted port on a devbox along with its role (primary t3/ssh vs preview), local/Tailscale reverse proxy URL, and direct Modal tunnel URL.",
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

			return renderPortsTable(cmd.OutOrStdout(), box, cfg, asJSON)
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Output ports as JSON")

	return cmd
}

func buildPortEntries(box *types.Box, cfg *types.Config) []portEntry {
	if box == nil {
		return []portEntry{}
	}
	primary := box.EncryptedPort
	if primary <= 0 {
		primary = types.DefaultEncryptedPort
	}

	ports := box.AllPorts()
	entries := make([]portEntry, 0, len(ports))
	for _, p := range ports {
		role := "preview"
		if p == primary {
			role = "primary (t3/ssh)"
		}
		entries = append(entries, portEntry{
			Port:      p,
			Role:      role,
			ProxyURL:  proxy.BoxPortProxyURL(box.Name, p, cfg),
			TunnelURL: box.TunnelURLForPort(p),
		})
	}
	return entries
}

func renderPortsTable(w io.Writer, box *types.Box, cfg *types.Config, asJSON bool) error {
	entries := buildPortEntries(box, cfg)

	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(entries)
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PORT\tROLE\tPROXY URL\tTUNNEL URL")
	for _, e := range entries {
		tunnel := e.TunnelURL
		if tunnel == "" {
			tunnel = "-"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", e.Port, e.Role, e.ProxyURL, tunnel)
	}
	return tw.Flush()
}
