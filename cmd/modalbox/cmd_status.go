package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type boxStatusOutput struct {
	Box     *types.Box `json:"box"`
	SSHHost string     `json:"ssh_host"`
	// Ports lists the ports the box exposes. It is left out if there are none.
	Ports  []statusPortEntry `json:"ports,omitempty"`
	Events []*types.Event    `json:"events"`
}

func newStatusCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "status <name>",
		Short: "Show live status, metadata, and recent events for a devbox",
		Long: "Shows the live status of a devbox, how to connect to it, the ports it exposes with their tunnel URLs, and its recent events. " +
			"If Modal cannot be asked, it prints a warning and shows the local record.\n\n" +
			publicTunnelNote + " " + privateTunnelNote,
		Args: cobra.ExactArgs(1),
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

			var events []*types.Event
			var snaps []*types.Snapshot
			if st != nil {
				// Refresh live status from Modal if credentials are available.
				if _, credErr := core.ResolveCredentials(cfg); credErr == nil {
					if lc, lcErr := newLifecycleClient(cfg, st); lcErr == nil {
						defer lc.Close()
						liveStatus, refErr := lc.RefreshStatus(ctx, box)
						switch {
						case ctx.Err() != nil:
							return ctx.Err()
						case refErr != nil:
							printNotLive(cmd.ErrOrStderr(), "box "+strconv.Quote(box.Name), refErr)
						case liveStatus != "":
							if liveStatus != box.Status {
								lastActive := box.LastActiveAt
								if liveStatus == types.StatusRunning {
									lastActive = time.Now().UTC()
								}
								_ = st.UpdateBoxStatus(ctx, box, liveStatus, lastActive)
								box.Status = liveStatus
								box.LastActiveAt = lastActive
							}
							// A refresh can also record a new snapshot for the box.
							if latest, getErr := st.GetBox(ctx, box.Name); getErr == nil {
								box = latest
							}
						}
					}
				}
				events, _ = st.ListEvents(ctx, box.Name, 10)
				snaps, _ = st.ListSnapshots(ctx, box.Name)
			}

			now := time.Now().UTC()
			if err := renderBoxStatus(cmd.OutOrStdout(), box, events, cfg, asJSON, now); err != nil {
				return err
			}
			printSnapshotWarnings(cmd.ErrOrStderr(), []*types.Box{box}, snaps, now)
			printSandboxWarnings(cmd.ErrOrStderr(), box)
			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Output status as JSON")

	return cmd
}

// printNotLive says that the state shown of what is not what Modal says now.
func printNotLive(w io.Writer, what string, err error) {
	fmt.Fprintf(w, "Warning: the live check of %s failed: %v. The state shown is the local record, which can be out of date.\n", what, err)
}

func renderBoxStatus(w io.Writer, box *types.Box, events []*types.Event, _ *types.Config, asJSON bool, now time.Time) error {
	if events == nil {
		events = []*types.Event{}
	}
	ports := portEntries(box)

	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(boxStatusOutput{
			Box:     box,
			SSHHost: box.SSHHost(),
			Ports:   ports,
			Events:  events,
		})
	}

	gpu := formatGPUDetail(box)
	services := "-"
	if len(box.Services) > 0 {
		services = strings.Join(box.Services, ", ")
	}
	persistence := "persistent (sx)"
	if !box.IsPersistent() {
		persistence = "snapshot-on-pause"
		if box.SnapshotImageID != "" {
			persistence += " (" + box.SnapshotImageID + ")"
		}
	}

	fmt.Fprintf(w, "Box:          %s\n", box.Name)
	fmt.Fprintf(w, "Status:       %s\n", box.Status)
	fmt.Fprintf(w, "Sandbox ID:   %s\n", box.SandboxID)
	fmt.Fprintf(w, "Profile:      %s (runtime: %s)\n", box.Profile, box.Runtime)
	fmt.Fprintf(w, "Persistence:  %s\n", persistence)
	if !box.IsPersistent() && box.SnapshotImageID != "" {
		fmt.Fprintf(w, "Snapshot:     %s (expires: %s)\n", box.SnapshotImageID, types.FormatImageExpiry(box.SnapshotInfo))
	}
	fmt.Fprintf(w, "GPU:          %s\n", gpu)
	if box.Status == types.StatusRunning {
		fmt.Fprintf(w, "Est. Rate:    %s (list-price estimate, not billed)\n", types.FormatBurnEstimate(box, now))
	}
	fmt.Fprintf(w, "Idle Timeout: %s\n", formatDurationShort(box.IdleSecs))
	if box.SessionSecs > 0 {
		fmt.Fprintf(w, "Max Session:  %s\n", formatDurationShort(box.SessionSecs))
	}
	fmt.Fprintf(w, "Services:     %s\n", services)
	if len(box.Volumes) > 0 {
		fmt.Fprintf(w, "Volumes:      %s\n", formatVolumeMounts(box.Volumes))
	}
	if box.RepoURL != "" {
		fmt.Fprintf(w, "Repo:         %s\n", box.RepoURL)
	}
	if len(box.Tags) > 0 {
		fmt.Fprintf(w, "Tags:         %s\n", formatTagsDetail(box))
	}
	fmt.Fprintf(w, "SSH Host:     %s\n", box.SSHHost())
	fmt.Fprintf(w, "Connect:      modalbox ssh %s  (or: ssh %s)\n", box.Name, box.SSHHost())
	if box.TunnelURL != "" {
		fmt.Fprintf(w, "Tunnel URL:   %s\n", box.TunnelURL)
	}
	fmt.Fprintf(w, "Created:      %s\n", box.CreatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "Last Active:  %s (%s)\n", formatRelativeTime(box.LastActiveAt, now), box.LastActiveAt.UTC().Format(time.RFC3339))

	if len(ports) > 0 {
		fmt.Fprintf(w, "\nPorts:\n")
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "PORT\tTUNNEL URL\tTUNNEL ACCESS")
		for _, p := range ports {
			tunnel := p.TunnelURL
			if tunnel == "" {
				tunnel = "-"
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\n", p.Port, tunnel, p.TunnelAccess)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		for _, note := range portNotes(box) {
			fmt.Fprintln(w, note)
		}
	}

	if len(events) > 0 {
		fmt.Fprintf(w, "\nRecent Events:\n")
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "TIME\tEVENT\tDETAIL")
		for _, ev := range events {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", ev.CreatedAt.UTC().Format("2006-01-02 15:04:05Z"), ev.Event, ev.Detail)
		}
		return tw.Flush()
	}

	return nil
}
