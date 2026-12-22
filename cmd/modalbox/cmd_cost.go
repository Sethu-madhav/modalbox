package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const defaultCostWindow = 24 * time.Hour

// costOptions is what `modalbox cost` asks Modal for.
type costOptions struct {
	Window  time.Duration
	GroupBy string // tag key to group by; "" for one group
	ByBox   bool   // GroupBy is core.TagBox and labels are box names
	Filter  map[string]string
}

// costEstimate is the list-price estimate for one running local box.
type costEstimate struct {
	Name       string `json:"name"`
	Profile    string `json:"profile"`
	GPU        string `json:"gpu,omitempty"`
	GPUGranted string `json:"gpu_granted,omitempty"`
	// GPUPricedAs is the entry of GPU the rate is for; Modal can grant better
	// hardware at the same price.
	GPUPricedAs    string  `json:"gpu_priced_as,omitempty"`
	RateUSDPerHour float64 `json:"rate_usd_per_hour"`
	UpperBound     bool    `json:"upper_bound"`
}

type costEstimates struct {
	Note                string         `json:"note"`
	Boxes               []costEstimate `json:"boxes"`
	TotalRateUSDPerHour float64        `json:"total_rate_usd_per_hour"`
}

type costOutput struct {
	Billed    *core.CostReport `json:"billed"`
	Estimates costEstimates    `json:"estimates"`
	Notes     []string         `json:"notes"`
}

const estimateNote = "List-price estimates for boxes running now, not amounts billed by Modal. They count the GPU and the CPU/memory the profile reserves; usage above that (all CPU/memory for gpu boxes) is billed on top."

func newCostCmd() *cobra.Command {
	var (
		since   string
		by      string
		filters []string
		asJSON  bool
	)

	cmd := &cobra.Command{
		Use:   "cost [--by tag KEY]",
		Short: "Show what Modal billed for modalbox sandboxes, per box or per tag",
		Long: `Show what Modal billed for sandboxes in the modalbox app over a recent window,
using Modal's own sandbox stats (App.Sandboxes.Stats), grouped by box (the
default) or by any tag key. Boxes that are running now are also listed with a
list-price estimate, which is labelled as an estimate and never added to the
billed total.

Persistent (sx-) boxes cannot carry tags, so their cost appears in the
"(untagged)" group rather than under their names.`,
		Example: `  modalbox cost
  modalbox cost --since 72h
  modalbox cost --by tag team
  modalbox cost --filter modalbox_box=train --json`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			opts, err := parseCostFlags(since, by, args, filters)
			if err != nil {
				return err
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if _, credErr := core.ResolveCredentials(cfg); credErr != nil {
				if strings.TrimSpace(cfg.HubURL) != "" {
					return fmt.Errorf("`modalbox cost` needs Modal credentials; run it on the hub host (%s): %w", cfg.HubURL, credErr)
				}
				return credErr
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()
			boxes, err := st.ListBoxes(ctx)
			if err != nil {
				return err
			}

			lc, err := newLifecycleClient(cfg, st)
			if err != nil {
				return err
			}
			defer lc.Close()

			return runCost(ctx, lc, boxes, opts, time.Now().UTC(), asJSON, cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVar(&since, "since", "24h", "How far back to report (Go duration, at most 168h; the start is rounded down to the hour)")
	cmd.Flags().StringVar(&by, "by", "box", "Group by \"box\" or \"tag\" (with the tag key as an argument, or as tag:KEY)")
	cmd.Flags().StringArrayVar(&filters, "filter", nil, "Only count sandboxes with this tag (KEY=VALUE, repeatable)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return cmd
}

func parseCostFlags(since, by string, args []string, filters []string) (costOptions, error) {
	var opts costOptions
	window := defaultCostWindow
	if strings.TrimSpace(since) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(since))
		if err != nil {
			return opts, fmt.Errorf("%w: invalid --since %q: %v (examples: 6h, 24h, 168h)", types.ErrInvalidConfig, since, err)
		}
		window = d
	}
	if window <= 0 || window > core.MaxCostWindow {
		return opts, fmt.Errorf("%w: --since must be between 1s and 168h (Modal keeps at most 7 days per query), got %s", types.ErrInvalidConfig, since)
	}
	opts.Window = window

	by = strings.TrimSpace(by)
	var key string
	switch {
	case by == "" || strings.EqualFold(by, "box"):
		if len(args) > 0 {
			return opts, fmt.Errorf("%w: unexpected argument %q (a tag key only goes with --by tag)", types.ErrInvalidConfig, args[0])
		}
		opts.GroupBy = core.TagBox
		opts.ByBox = true
	case strings.EqualFold(by, "tag"):
		if len(args) == 0 {
			return opts, fmt.Errorf("%w: --by tag needs a tag key, e.g. `modalbox cost --by tag team`", types.ErrInvalidConfig)
		}
		key = args[0]
	case strings.HasPrefix(strings.ToLower(by), "tag:"), strings.HasPrefix(strings.ToLower(by), "tag="):
		if len(args) > 0 {
			return opts, fmt.Errorf("%w: unexpected argument %q", types.ErrInvalidConfig, args[0])
		}
		key = by[4:]
	default:
		return opts, fmt.Errorf("%w: --by must be \"box\" or \"tag KEY\" (got %q)", types.ErrInvalidConfig, by)
	}
	if !opts.ByBox {
		key = strings.TrimSpace(key)
		if key == "" {
			return opts, fmt.Errorf("%w: empty tag key for --by tag", types.ErrInvalidConfig)
		}
		opts.GroupBy = key
		opts.ByBox = key == core.TagBox
	}

	filter, err := core.ParseTagAssignments(filters)
	if err != nil {
		return opts, err
	}
	opts.Filter = filter
	return opts, nil
}

// runCost queries Modal for billed cost and prints it with live estimates.
func runCost(ctx context.Context, reporter core.CostReporter, boxes []*types.Box, opts costOptions, now time.Time, asJSON bool, out io.Writer) error {
	since, err := core.CostWindowStart(opts.Window, now)
	if err != nil {
		return err
	}
	q := core.CostQuery{Since: since, Filter: opts.Filter}
	if opts.GroupBy != "" {
		q.GroupBy = []string{opts.GroupBy}
	}
	report, err := reporter.SandboxCost(ctx, q)
	if err != nil {
		return err
	}

	estimates := buildCostEstimates(boxes)
	notes := costNotes(report, opts)
	if len(opts.Filter) > 0 {
		notes = append(notes, "--filter matches tags on Modal, so it leaves out persistent (sx-) boxes, which cannot carry any.")
	}
	if n := rejectedTagsNote(boxes, "its cost is in \"(untagged)\", and no --filter includes it."); n != "" {
		notes = append(notes, n)
	}

	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(costOutput{Billed: report, Estimates: estimates, Notes: notes})
	}

	printBilledCost(out, report, opts, boxes)
	printCostEstimates(out, estimates, boxes, now)
	if len(notes) > 0 {
		fmt.Fprintln(out)
		for _, n := range notes {
			fmt.Fprintf(out, "Note: %s\n", n)
		}
	}
	return nil
}

func buildCostEstimates(boxes []*types.Box) costEstimates {
	est := costEstimates{Note: estimateNote, Boxes: []costEstimate{}}
	for _, b := range boxes {
		if b == nil || b.Status != types.StatusRunning {
			continue
		}
		rate := types.EstimateHourlyRate(b)
		pricedAs, _ := types.BilledGPU(b)
		est.Boxes = append(est.Boxes, costEstimate{
			Name:           b.Name,
			Profile:        string(b.Profile),
			GPU:            b.GPU,
			GPUGranted:     b.GPUGranted,
			GPUPricedAs:    pricedAs,
			RateUSDPerHour: rate,
			UpperBound:     types.EstimateIsUpperBound(b),
		})
		est.TotalRateUSDPerHour += rate
	}
	return est
}

func costNotes(report *core.CostReport, opts costOptions) []string {
	var notes []string
	if report != nil && !report.AppFound {
		notes = append(notes, fmt.Sprintf("Modal app %q does not exist in this environment yet, so nothing has been billed to it.", report.App))
	}
	if opts.ByBox {
		notes = append(notes, "\"(untagged)\" is every sandbox in the app without a box tag: persistent (sx-) boxes, which Modal's Go SDK v0.12.0 cannot tag, and sandboxes created by modalbox versions before tagging.")
	}
	notes = append(notes, "Billed amounts are Modal's sandbox stats for whole UTC hours from the start shown; how soon the most recent usage appears there is not documented, so the last hour may be incomplete.")
	return notes
}

// costGroupLabel names a cost group by its GroupBy tag value.
func costGroupLabel(g core.CostGroup, key string) string {
	if key == "" {
		return "(all sandboxes)"
	}
	v, ok := g.Tags[key]
	if !ok || v == nil {
		return "(untagged)"
	}
	if *v == "" {
		return `""`
	}
	return *v
}

func formatCostByResource(m map[string]string) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+" "+core.FormatUSD(m[k]))
	}
	return strings.Join(parts, ", ")
}

// printBilledCost prints a CostReport as a table. A later `fork` step can
// call it with a --filter on its run tag to print the cost of one run.
func printBilledCost(out io.Writer, report *core.CostReport, opts costOptions, boxes []*types.Box) {
	scope := "grouped by " + opts.GroupBy
	switch {
	case opts.ByBox:
		scope = "per box"
	case opts.GroupBy == "":
		scope = "for the whole app"
	}
	fmt.Fprintf(out, "Billed by Modal for app %q since %s (%s):\n", report.App, report.Since.UTC().Format("2006-01-02 15:04 UTC"), scope)
	if len(report.Filter) > 0 {
		fmt.Fprintf(out, "Only sandboxes tagged %s\n", core.FormatTags(report.Filter))
	}
	fmt.Fprintln(out)
	if len(report.Groups) == 0 {
		fmt.Fprintln(out, "  Nothing billed in this window.")
		fmt.Fprintln(out)
		return
	}

	local := make(map[string]bool, len(boxes))
	for _, b := range boxes {
		if b != nil {
			local[b.Name] = true
		}
	}
	keyHeader := strings.ToUpper(opts.GroupBy)
	if opts.ByBox {
		keyHeader = "BOX"
	} else if opts.GroupBy == "" {
		keyHeader = "GROUP"
	}

	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "%s\tBILLED\tBY RESOURCE\n", keyHeader)
	for _, g := range report.Groups {
		label := costGroupLabel(g, opts.GroupBy)
		if opts.ByBox && label != "(untagged)" && !local[label] {
			label += " (not in local state)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", label, core.FormatUSD(g.Cost), formatCostByResource(g.CostByResource))
	}
	fmt.Fprintf(tw, "TOTAL\t%s\t\n", core.FormatUSD(report.Total))
	_ = tw.Flush()
	fmt.Fprintln(out)
}

func printCostEstimates(out io.Writer, est costEstimates, boxes []*types.Box, now time.Time) {
	if len(est.Boxes) == 0 {
		fmt.Fprintln(out, "No boxes are running now (estimated burn: $0/hr).")
		return
	}
	byName := make(map[string]*types.Box, len(boxes))
	for _, b := range boxes {
		if b != nil {
			byName[b.Name] = b
		}
	}
	fmt.Fprintln(out, "Running now (estimate from list prices, not billed):")
	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "BOX\tPROFILE\tGPU\tEST. RATE")
	upper := 0
	for _, e := range est.Boxes {
		b := byName[e.Name]
		if e.UpperBound {
			upper++
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Name, e.Profile, formatGPUCell(b), types.FormatBurnEstimate(b, now))
	}
	_ = tw.Flush()
	if upper > 0 {
		fmt.Fprintf(out, "Est. total: up to ~$%.2f/hr (%d box(es) asked for a GPU preference list and which type Modal bills is not certain, so they are priced at the most expensive possible choice).\n", est.TotalRateUSDPerHour, upper)
	} else {
		fmt.Fprintf(out, "Est. total: ~$%.2f/hr\n", est.TotalRateUSDPerHour)
	}
	fmt.Fprintf(out, "List prices as of %s; CPU/memory used above what the profile reserves is billed on top (gpu boxes reserve none).\n", types.PriceTableDate)
}
