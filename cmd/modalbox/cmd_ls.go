package main

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"modalbox/internal/proxy"
	"modalbox/internal/types"
)

func newLsCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List all devboxes",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			var boxes []*types.Box
			if hub := newHubClient(cfg); hub != nil {
				boxes, err = hub.ListBoxes(ctx)
				if err != nil {
					return err
				}
			} else {
				st, err := openLocalStore()
				if err != nil {
					return err
				}
				defer st.Close()
				boxes, err = st.ListBoxes(ctx)
				if err != nil {
					return err
				}
			}

			return renderBoxList(cmd.OutOrStdout(), boxes, cfg, asJSON, time.Now().UTC())
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Output boxes as JSON")

	return cmd
}

func renderBoxList(w io.Writer, boxes []*types.Box, cfg *types.Config, asJSON bool, now time.Time) error {
	if boxes == nil {
		boxes = []*types.Box{}
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(boxes)
	}
	if len(boxes) == 0 {
		fmt.Fprintln(w, "No boxes found. Create one with: modalbox up <name>")
		return nil
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tPROFILE\tGPU\tSTATUS\tSSH HOST\tPROXY URL\tLAST ACTIVE")
	for _, b := range boxes {
		gpu := b.GPU
		if gpu == "" {
			gpu = "-"
		}
		fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			b.Name,
			b.Profile,
			gpu,
			b.Status,
			b.SSHHost(),
			proxy.BoxProxyURL(b.Name, cfg),
			formatRelativeTime(b.LastActiveAt, now),
		)
	}
	return tw.Flush()
}
