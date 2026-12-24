package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/proxy"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const lsRefreshConcurrency = 5

func newLsCmd() *cobra.Command {
	var (
		asJSON  bool
		refresh bool
	)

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
			var snaps []*types.Snapshot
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

				if refresh && len(boxes) > 0 {
					if _, credErr := core.ResolveCredentials(cfg); credErr == nil {
						if lc, lcErr := newLifecycleClient(cfg, st); lcErr == nil {
							defer lc.Close()
							refreshBoxesStatus(ctx, boxes, st, lc, time.Now().UTC())
							// A refresh can also record a new snapshot for a box.
							if boxes, err = st.ListBoxes(ctx); err != nil {
								return err
							}
						} else {
							fmt.Fprintf(cmd.ErrOrStderr(), "Warning: --refresh skipped (Modal client init failed: %v)\n", lcErr)
						}
					} else {
						fmt.Fprintf(cmd.ErrOrStderr(), "Warning: --refresh skipped (Modal credentials not found)\n")
					}
				}
				if snaps, err = st.ListSnapshots(ctx, ""); err != nil {
					return err
				}
			}

			now := time.Now().UTC()
			if err := renderBoxList(cmd.OutOrStdout(), boxes, cfg, asJSON, now); err != nil {
				return err
			}
			printSnapshotWarnings(cmd.ErrOrStderr(), boxes, snaps, now)
			printSandboxWarnings(cmd.ErrOrStderr(), boxes...)
			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Output boxes as JSON")
	cmd.Flags().BoolVar(&refresh, "refresh", false, "Refresh live box status from Modal before displaying")

	return cmd
}

func refreshBoxesStatus(ctx context.Context, boxes []*types.Box, st types.Store, lc types.LifecycleClient, now time.Time) {
	if len(boxes) == 0 || lc == nil {
		return
	}

	statuses := make([]types.BoxStatus, len(boxes))
	sem := make(chan struct{}, lsRefreshConcurrency)
	var wg sync.WaitGroup

	for i, b := range boxes {
		if b == nil {
			continue
		}
		wg.Add(1)
		go func(idx int, boxCopy types.Box) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			liveStatus, err := lc.RefreshStatus(ctx, &boxCopy)
			if err == nil && liveStatus != "" {
				statuses[idx] = liveStatus
			}
		}(i, *b)
	}
	wg.Wait()

	for i, liveStatus := range statuses {
		b := boxes[i]
		if b == nil || liveStatus == "" || liveStatus == b.Status {
			continue
		}
		lastActive := b.LastActiveAt
		if liveStatus == types.StatusRunning {
			lastActive = now
		}
		if st != nil {
			// If the box changed meanwhile, its record is newer than liveStatus.
			if errors.Is(st.UpdateBoxStatus(ctx, b, liveStatus, lastActive), types.ErrBoxConflict) {
				if latest, err := st.GetBox(ctx, b.Name); err == nil {
					*b = *latest
					continue
				}
			}
		}
		b.Status = liveStatus
		b.LastActiveAt = lastActive
	}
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

	showTags := anyBoxHasTags(boxes)
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	header := "NAME\tPROFILE\tGPU\tSTATUS\tEST. RATE\tSSH HOST\tPROXY URL\tLAST ACTIVE"
	if showTags {
		header += "\tTAGS"
	}
	fmt.Fprintln(tw, header)
	for _, b := range boxes {
		fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s",
			b.Name,
			b.Profile,
			formatGPUCell(b),
			b.Status,
			types.FormatBurnEstimate(b, now),
			b.SSHHost(),
			proxy.BoxProxyURL(b.Name, cfg),
			formatRelativeTime(b.LastActiveAt, now),
		)
		if showTags {
			fmt.Fprintf(tw, "\t%s", formatTagsCell(b))
		}
		fmt.Fprintln(tw)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if runningCount, totalRate := types.TotalActiveHourlyRate(boxes); runningCount > 0 {
		if upper := types.CountUpperBoundEstimates(boxes); upper > 0 {
			fmt.Fprintf(w, "\nActive spend: %d running box(es), est. up to ~$%.2f/hr (%d with a GPU preference list where the billed type is not certain; priced at the most expensive possible choice). Run 'modalbox pause --all' for $0/hr idle.\n", runningCount, totalRate, upper)
		} else {
			fmt.Fprintf(w, "\nActive spend: %d running box(es), est. ~$%.2f/hr (run 'modalbox pause --all' for $0/hr idle)\n", runningCount, totalRate)
		}
		fmt.Fprintln(w, "Estimates use "+types.PriceTableDate+" list prices, not billing, and leave out CPU/memory used above the profile floor; see 'modalbox cost' for what Modal billed.")
	}
	return nil
}
