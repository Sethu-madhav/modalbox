package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type reapOptions struct {
	OlderThan time.Duration
	Yes       bool
	AllHosts  bool
	LocalHost string
	// InProgress is core.ReapOptions.InProgress.
	InProgress func(boxName string) bool
}

type reapResult struct {
	SandboxID string `json:"sandbox_id"`
	BoxName   string `json:"box_name,omitempty"`
	Error     string `json:"error,omitempty"`
	Skipped   string `json:"skipped,omitempty"`
}

type reapOutput struct {
	App        string        `json:"app"`
	Host       string        `json:"host"`
	OlderThan  string        `json:"older_than"`
	DryRun     bool          `json:"dry_run"`
	Plan       core.ReapPlan `json:"plan"`
	Terminated []reapResult  `json:"terminated"`
	Failed     []reapResult  `json:"failed"`
	Skipped    []reapResult  `json:"skipped"`
	Warnings   []string      `json:"warnings"`
	Notes      []string      `json:"notes"`
}

func newReapCmd() *cobra.Command {
	var (
		olderThan string
		yes       bool
		allHosts  bool
		asJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "reap",
		Short: "Find (and with --yes, terminate) running sandboxes no local box refers to",
		Long: `List live sandboxes in the modalbox app that carry modalbox's marker tag
but that no box in this machine's state refers to, with the reason each one
looks orphaned. Nothing is terminated unless you pass --yes.

A sandbox created by modalbox on another machine (with its own state) looks
orphaned from here too. Each sandbox is tagged with the host that created it,
so --yes only terminates sandboxes created on this host unless you also pass
--all-hosts. A box being created or woken right now has a sandbox before it has
a local record: sandboxes younger than --older-than (default 5m) are hidden, and
older ones are kept while a modalbox process on this machine is still at work on
the box. With --all-hosts, creates in progress on other machines cannot be seen;
an image build or a wait for a GPU can take longer than 5 minutes, so choose a
larger --older-than there.

Persistent (sx-) sandboxes cannot carry tags in Modal's Go SDK v0.12.0, so
they are never listed here.`,
		Example: `  modalbox reap
  modalbox reap --older-than 1h
  modalbox reap --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			d, err := time.ParseDuration(strings.TrimSpace(olderThan))
			if err != nil || d < 0 {
				return fmt.Errorf("%w: invalid --older-than %q (examples: 0, 10m, 2h)", types.ErrInvalidConfig, olderThan)
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.HubURL) != "" {
				return fmt.Errorf("cannot run `modalbox reap` on a secondary hub client (%s): run it on the hub host, whose state.db is the one to compare against", cfg.HubURL)
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			lc, err := newLifecycleClient(cfg, st)
			if err != nil {
				return err
			}
			defer lc.Close()

			app := cfg.AppName
			if app == "" {
				app = types.DefaultAppName
			}
			opts := reapOptions{OlderThan: d, Yes: yes, AllHosts: allHosts, LocalHost: core.LocalHostTag(), InProgress: lc.BoxInProgress}
			return runReap(ctx, lc, st, app, opts, time.Now().UTC(), asJSON, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}

	cmd.Flags().StringVar(&olderThan, "older-than", "5m", "Only consider sandboxes at least this old (0 for all)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Terminate the listed orphans marked terminable (default: list only)")
	cmd.Flags().BoolVar(&allHosts, "all-hosts", false, "With --yes, also terminate orphans created on other hosts")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return cmd
}

// runReap lists modalbox sandboxes, classifies them against local state and,
// with opts.Yes, terminates the terminable orphans.
func runReap(ctx context.Context, inv core.SandboxInventory, st types.Store, app string, opts reapOptions, now time.Time, asJSON bool, out, errOut io.Writer) error {
	listing, err := inv.ListManagedSandboxes(ctx)
	if err != nil {
		return err
	}
	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		return err
	}
	planOpts := core.ReapOptions{Now: now, OlderThan: opts.OlderThan, LocalHost: opts.LocalHost, AllHosts: opts.AllHosts, InProgress: opts.InProgress}
	plan := core.PlanReap(listing.Sandboxes, boxes, planOpts)

	result := reapOutput{
		App:        app,
		Host:       opts.LocalHost,
		OlderThan:  opts.OlderThan.String(),
		DryRun:     !opts.Yes,
		Plan:       plan,
		Terminated: []reapResult{},
		Failed:     []reapResult{},
		Skipped:    []reapResult{},
		Warnings:   append([]string{}, listing.Warnings...),
		Notes: []string{
			"Persistent (sx-) boxes cannot carry tags in Modal's Go SDK v0.12.0 and are not listed.",
		},
	}

	if n := rejectedTagsNote(boxes, "it is not listed here."); n != "" {
		result.Notes = append(result.Notes, n)
	}

	var errs []error
	if opts.Yes {
		for _, c := range plan.Orphans {
			if !c.Terminable {
				continue
			}
			// Look again right before terminating, in case a box started
			// referring to this sandbox since the listing. A create or wake
			// records its box before it ends, so local state comes second.
			if opts.InProgress != nil && opts.InProgress(c.BoxName) {
				result.Skipped = append(result.Skipped, reapResult{SandboxID: c.SandboxID, BoxName: c.BoxName, Skipped: core.ReapInProgressReason})
				continue
			}
			if owner, err := sandboxOwner(ctx, st, c.SandboxID); err != nil {
				errs = append(errs, err)
				result.Failed = append(result.Failed, reapResult{SandboxID: c.SandboxID, BoxName: c.BoxName, Error: err.Error()})
				continue
			} else if owner != "" {
				result.Skipped = append(result.Skipped, reapResult{SandboxID: c.SandboxID, BoxName: c.BoxName, Skipped: fmt.Sprintf("box %q now refers to it", owner)})
				continue
			}
			if err := inv.TerminateSandbox(ctx, c.SandboxID); err != nil {
				errs = append(errs, err)
				result.Failed = append(result.Failed, reapResult{SandboxID: c.SandboxID, BoxName: c.BoxName, Error: err.Error()})
				fmt.Fprintf(errOut, "Error terminating %s: %v\n", c.SandboxID, err)
				continue
			}
			result.Terminated = append(result.Terminated, reapResult{SandboxID: c.SandboxID, BoxName: c.BoxName})
		}
	}

	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			return err
		}
	} else {
		printReap(out, result)
	}
	return errors.Join(errs...)
}

func sandboxOwner(ctx context.Context, st types.Store, sandboxID string) (string, error) {
	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		return "", err
	}
	for _, b := range boxes {
		if b != nil && b.SandboxID == sandboxID {
			return b.Name, nil
		}
	}
	return "", nil
}

func formatReapAge(c core.ReapCandidate) string {
	if c.AgeSecs == nil {
		return "?"
	}
	return types.FormatShortUptime(time.Unix(0, 0), time.Unix(*c.AgeSecs, 0))
}

func formatReapHost(c core.ReapCandidate, local string) string {
	switch {
	case c.Host == "":
		return "?"
	case c.Host == local:
		return c.Host + " (this host)"
	default:
		return c.Host
	}
}

func printReap(out io.Writer, r reapOutput) {
	plan := r.Plan
	fmt.Fprintf(out, "Live modalbox sandboxes in app %q: %d (%d used by local boxes", r.App, plan.Listed, plan.Referenced)
	if plan.TooYoung > 0 {
		fmt.Fprintf(out, ", %d younger than %s not shown", plan.TooYoung, r.OlderThan)
	}
	fmt.Fprintln(out, ")")

	if len(plan.Orphans) == 0 {
		fmt.Fprintln(out, "No orphaned sandboxes found.")
	} else {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Not referred to by any local box:")
		fmt.Fprintln(out)
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "SANDBOX\tBOX\tAGE\tGPU\tHOST\tWITH --yes")
		for _, c := range plan.Orphans {
			action := "terminate"
			if !c.Terminable {
				action = "keep: " + c.NotTerminableReason
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", c.SandboxID, reapCell(c.BoxName), formatReapAge(c), reapCell(c.GPU), formatReapHost(c, r.Host), action)
		}
		_ = tw.Flush()
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Why:")
		for _, c := range plan.Orphans {
			fmt.Fprintf(out, "  %s: %s\n", c.SandboxID, c.Reason)
		}
	}

	if len(plan.Mismatches) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Running on Modal but recorded as not running here (never terminated by reap):")
		for _, c := range plan.Mismatches {
			fmt.Fprintf(out, "  %s (%s, gpu %s): %s\n", c.SandboxID, reapCell(c.BoxName), reapCell(c.GPU), c.Reason)
		}
	}

	terminable := 0
	for _, c := range plan.Orphans {
		if c.Terminable {
			terminable++
		}
	}
	fmt.Fprintln(out)
	if r.DryRun {
		if terminable > 0 {
			fmt.Fprintf(out, "Nothing was terminated. Run `modalbox reap --yes` to terminate the %d marked \"terminate\".\n", terminable)
		} else {
			fmt.Fprintln(out, "Nothing was terminated.")
		}
	} else {
		fmt.Fprintf(out, "Terminated %d sandbox(es)", len(r.Terminated))
		if len(r.Failed) > 0 {
			fmt.Fprintf(out, ", %d failed", len(r.Failed))
		}
		if len(r.Skipped) > 0 {
			fmt.Fprintf(out, ", %d skipped", len(r.Skipped))
		}
		fmt.Fprintln(out, ".")
		for _, s := range r.Skipped {
			fmt.Fprintf(out, "  skipped %s: %s\n", s.SandboxID, s.Skipped)
		}
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(out, "Warning: %s\n", w)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(out, "Note: %s\n", n)
	}
}

func reapCell(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
