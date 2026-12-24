package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// openRunHistory opens the local state for a command that only reads the run
// history. It needs no Modal credentials.
func openRunHistory(what string) (*store.SQLiteStore, error) {
	cfg, err := types.LoadConfig()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.HubURL) != "" {
		return nil, fmt.Errorf("cannot run `modalbox %s` against secondary hub client (%s): the run history is stored on the hub host", what, cfg.HubURL)
	}
	return openLocalStore()
}

func newRunLsCmd() *cobra.Command {
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List past and present runs, newest first",
		Long: `Lists the runs started on this machine, also those that an MCP client started,
from local state. It doesn't contact Modal.

A run stays "running" if modalbox was killed before it could save the end.
'modalbox ls' shows whether any of its sandboxes are left.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 0 {
				return fmt.Errorf("%w: --limit must not be negative (0 lists all runs)", types.ErrInvalidConfig)
			}
			st, err := openRunHistory("run ls")
			if err != nil {
				return err
			}
			defer st.Close()
			runs, err := st.ListRuns(cmd.Context(), limit)
			if err != nil {
				return err
			}
			for _, r := range runs {
				if r.FinishedAt.IsZero() && r.ItemsTotal > 0 {
					items, err := st.ListRunItems(cmd.Context(), r.ID)
					if err != nil {
						return err
					}
					batch.CountItems(r, items)
				}
			}
			return renderRunList(cmd.OutOrStdout(), runs, asJSON, time.Now())
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 20, "Show at most this many runs (0 for all)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output runs as JSON")
	return cmd
}

func renderRunList(w io.Writer, runs []*types.RunRecord, asJSON bool, now time.Time) error {
	if asJSON {
		if runs == nil {
			runs = []*types.RunRecord{}
		}
		return printJSON(w, runs)
	}
	if len(runs) == 0 {
		fmt.Fprintln(w, "No runs found. Start one with: modalbox run [flags] -- <command>")
		return nil
	}
	tw := newSummaryTable(w)
	fmt.Fprintln(tw, "RUN ID\tSTATUS\tMODE\tITEMS\tPROFILE\tEST COST\tSTARTED\tDURATION\tCOMMAND")
	for _, r := range runs {
		profile, cost, dur := r.Profile, "-", "-"
		if r.GPU != "" {
			profile += " (" + r.GPU + ")"
		}
		if !r.FinishedAt.IsZero() {
			cost = "~" + fanout.FormatUSD(r.EstUSD)
			dur = fanout.FormatDuration(r.FinishedAt.Sub(r.StartedAt))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Status, r.Mode, runItemsColumn(r), dashIfEmpty(profile), cost,
			formatRelativeTime(r.StartedAt, now), dur, runTruncate(oneLine(r.Command), 60))
	}
	return tw.Flush()
}

func runItemsColumn(r *types.RunRecord) string {
	if r.Mode != batch.ModeItems {
		return "-"
	}
	s := fmt.Sprintf("%d/%d done", r.ItemsDone, r.ItemsTotal)
	if r.ItemsFailed > 0 {
		s += fmt.Sprintf(" (%d failed)", r.ItemsFailed)
	}
	return s
}

func oneLine(argv []string) string {
	return strings.Join(strings.Fields(strings.Join(argv, " ")), " ")
}

func newRunShowCmd() *cobra.Command {
	var logs, asJSON bool
	var item int
	var sandbox string
	cmd := &cobra.Command{
		Use:   "show <run-id>",
		Short: "Show a run from the history, or its saved logs",
		Long: `Shows what a run was asked to do and how each sandbox and item ended, from local
state. It doesn't contact Modal: the sandboxes are shown as the run left them.

The output of the commands is saved too, per sandbox, or per item in a run with
items. --logs prints everything, --sandbox and --item one of them. A sandbox that
replaced a lost one is listed after it and has a log of its own.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			st, err := openRunHistory("run show")
			if err != nil {
				return err
			}
			defer st.Close()
			run, err := st.GetRun(ctx, strings.TrimSpace(args[0]))
			if errors.Is(err, types.ErrRunNotFound) {
				return fmt.Errorf("%w (see `modalbox run ls`)", err)
			}
			if err != nil {
				return err
			}
			items, err := st.ListRunItems(ctx, run.ID)
			if err != nil {
				return err
			}
			if run.FinishedAt.IsZero() {
				batch.CountItems(run, items)
			}
			switch {
			case cmd.Flags().Changed("item"):
				return printItemLog(out, run, items, item)
			case cmd.Flags().Changed("sandbox"):
				return printSandboxLog(out, run, sandbox)
			case logs:
				return printRunLogs(out, run, items)
			case asJSON:
				return printRunJSON(out, run, items)
			}
			return renderRun(ctx, out, st, run, items)
		},
	}
	cmd.Flags().BoolVar(&logs, "logs", false, "Print the saved logs: the progress lines, then the output of every command")
	cmd.Flags().IntVar(&item, "item", 0, "Print the saved output of the item with this index, all attempts")
	cmd.Flags().StringVar(&sandbox, "sandbox", "", "Print the saved output of the command in this sandbox (runs without items)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the record, the run's summary and its items as JSON")
	cmd.MarkFlagsMutuallyExclusive("logs", "item", "sandbox", "json")
	return cmd
}

// copyLog prints the file rel of the run's log directory.
func copyLog(w io.Writer, run *types.RunRecord, rel string) error {
	f, err := os.Open(filepath.Join(run.LogDir, filepath.FromSlash(rel)))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// logError explains why copyLog failed. missing is what to say if there is no
// such file, although the run's other logs are there.
func logError(err error, run *types.RunRecord, missing string) error {
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, serr := os.Stat(run.LogDir); errors.Is(serr, os.ErrNotExist) {
		return fmt.Errorf("the logs of run %s are not in %s any more", run.ID, run.LogDir)
	}
	return errors.New(missing)
}

func requireLogs(run *types.RunRecord) error {
	if run.LogDir == "" {
		return fmt.Errorf("no logs of run %s were saved", run.ID)
	}
	return nil
}

func printItemLog(w io.Writer, run *types.RunRecord, items []*types.RunItemRecord, index int) error {
	if run.Mode != batch.ModeItems {
		return fmt.Errorf("%w: run %s has no items; use --sandbox with one of %s", types.ErrInvalidConfig, run.ID, strings.Join(batch.SandboxNames(run), ", "))
	}
	if index < 0 || index >= run.ItemsTotal {
		return fmt.Errorf("%w: run %s has no item %d; its items are 0 to %d", types.ErrInvalidConfig, run.ID, index, run.ItemsTotal-1)
	}
	if err := requireLogs(run); err != nil {
		return err
	}
	missing := fmt.Sprintf("item #%d of run %s has no saved output", index, run.ID)
	for _, it := range items {
		if it.Index != index {
			continue
		}
		if it.LogFile == "" {
			return fmt.Errorf("%s (status: %s)", missing, it.Status)
		}
		if err := copyLog(w, run, it.LogFile); err != nil {
			return logError(err, run, missing)
		}
		return nil
	}
	return errors.New(missing)
}

func printSandboxLog(w io.Writer, run *types.RunRecord, name string) error {
	if run.Mode == batch.ModeItems {
		return fmt.Errorf("%w: the output of run %s is saved per item; use --item N", types.ErrInvalidConfig, run.ID)
	}
	if names := batch.SandboxNames(run); !slices.Contains(names, name) {
		return fmt.Errorf("%w: run %s has no sandbox %q; it has %s", types.ErrInvalidConfig, run.ID, name, strings.Join(names, ", "))
	}
	if err := requireLogs(run); err != nil {
		return err
	}
	if err := copyLog(w, run, batch.SandboxLogFile(name)); err != nil {
		return logError(err, run, fmt.Sprintf("sandbox %s of run %s has no saved output: its command was not started", name, run.ID))
	}
	return nil
}

// printRunLogs prints every log of the run, each below a heading.
func printRunLogs(w io.Writer, run *types.RunRecord, items []*types.RunItemRecord) error {
	if err := requireLogs(run); err != nil {
		return err
	}
	files := []string{batch.RunLogFile}
	if run.Mode == batch.ModeItems {
		for _, it := range items {
			if it.LogFile != "" {
				files = append(files, it.LogFile)
			}
		}
	} else {
		for _, name := range batch.SandboxNames(run) {
			files = append(files, batch.SandboxLogFile(name))
		}
	}
	for i, rel := range files {
		if _, err := os.Stat(filepath.Join(run.LogDir, filepath.FromSlash(rel))); err != nil {
			if i > 0 && errors.Is(err, os.ErrNotExist) {
				continue // the command was not started
			}
			return logError(err, run, fmt.Sprintf("%s of run %s is missing in %s", rel, run.ID, run.LogDir))
		}
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "==> %s <==\n", rel)
		if err := copyLog(w, run, rel); err != nil {
			return err
		}
	}
	return nil
}

func rawJSON(text string) json.RawMessage {
	if text == "" {
		return nil
	}
	return json.RawMessage(text)
}

func printRunJSON(w io.Writer, run *types.RunRecord, items []*types.RunItemRecord) error {
	type itemView struct {
		*types.RunItemRecord
		Attempts json.RawMessage `json:"attempts"`
	}
	views := make([]itemView, 0, len(items))
	for _, it := range items {
		views = append(views, itemView{it, rawJSON(it.AttemptsJSON)})
	}
	return printJSON(w, struct {
		Run *types.RunRecord `json:"run"`
		// Result is what `run --json` prints; it is null until the run is over.
		Result json.RawMessage `json:"result"`
		Items  []itemView      `json:"items"`
	}{run, rawJSON(run.ResultJSON), views})
}

func renderRun(ctx context.Context, w io.Writer, st types.Store, run *types.RunRecord, records []*types.RunItemRecord) error {
	var res *batch.Result
	if run.ResultJSON != "" {
		if err := json.Unmarshal([]byte(run.ResultJSON), &res); err != nil {
			return fmt.Errorf("decode the result of run %s: %w", run.ID, err)
		}
		for _, s := range res.Sandboxes {
			if s.Output != "" && !filepath.IsAbs(s.Output) && run.Spec != nil {
				s.Output = filepath.Join(run.Spec.LocalDir, s.Output)
			}
		}
	}
	items := make([]*fanout.Item, 0, len(records))
	for _, rec := range records {
		it := &fanout.Item{Index: rec.Index, Value: rec.Value, Status: rec.Status, Output: rec.Output, CollectNote: rec.CollectNote, CollectError: rec.CollectError}
		if err := json.Unmarshal([]byte(rec.AttemptsJSON), &it.Attempts); err != nil {
			return fmt.Errorf("decode the attempts of item #%d of run %s: %w", rec.Index, run.ID, err)
		}
		items = append(items, it)
	}

	renderRunMetadata(w, run)
	fmt.Fprintln(w)
	if res != nil {
		renderRunSandboxes(w, res)
	} else {
		renderUnfinishedSandboxes(ctx, w, st, run)
	}
	if len(items) > 0 {
		fmt.Fprintln(w)
		renderRunItems(w, items)
	}

	problems := run.Problems
	if res == nil {
		for _, it := range items {
			if it.CollectError != "" {
				problems = append(problems, fmt.Sprintf("item #%d: collect failed (%s)", it.Index, it.CollectError))
			}
		}
	}
	if len(problems) > 0 {
		fmt.Fprintln(w, "\nProblems:")
		for _, p := range problems {
			fmt.Fprintf(w, "  %s\n", p)
		}
	}
	if res != nil {
		renderUnsavedOutputs(w, res)
		renderCost(w, res.Estimate, res.BilledCostCommand, res.BilledCostNote)
	} else {
		fmt.Fprintf(w, "\nBilled cost:   %s\n", fanout.BilledCostCommand(fanout.TagRun, run.ID))
	}
	return nil
}

func renderRunMetadata(w io.Writer, run *types.RunRecord) {
	tw := newSummaryTable(w)
	row := func(key, value string) {
		if value != "" {
			fmt.Fprintf(tw, "%s:\t%s\n", key, value)
		}
	}
	status := string(run.Status)
	if run.FinishedAt.IsZero() {
		status += " (modalbox is still working on it, or was ended before it could save the end)"
	}
	row("Run", run.ID)
	row("Status", status)
	row("Mode", run.Mode)
	if run.Mode == batch.ModeItems {
		row("Items", runItemsColumn(run))
	}
	row("Continues run", run.ParentRunID)
	row("Command", runTruncate(oneLine(run.Command), 200))
	row("Recipe", run.Recipe)
	row("From", run.From)
	row("Image", firstNonEmpty(run.Image, "the default image, or the recipe's"))
	row("Profile", run.Profile)
	row("GPU", run.GPU)
	const layout = "2006-01-02 15:04:05 MST"
	row("Started", run.StartedAt.Local().Format(layout))
	if !run.FinishedAt.IsZero() {
		row("Finished", fmt.Sprintf("%s (after %s)", run.FinishedAt.Local().Format(layout), fanout.FormatDuration(run.FinishedAt.Sub(run.StartedAt))))
	}
	row("Collected in", run.CollectDir)
	row("Logs", run.LogDir)
	_ = tw.Flush()
}

// renderUnfinishedSandboxes shows which sandboxes of a run without a result are on
// record as boxes. If modalbox was killed, they are what it left behind.
func renderUnfinishedSandboxes(ctx context.Context, w io.Writer, st types.Store, run *types.RunRecord) {
	tw := newSummaryTable(w)
	fmt.Fprintln(tw, "NAME\tSANDBOX\tSTATUS")
	known := batch.SandboxNames(run)
	for _, name := range batch.PossibleSandboxNames(run) {
		id, status := "-", "no box (not created yet, or removed)"
		switch box, err := st.GetBox(ctx, name); {
		case errors.Is(err, types.ErrBoxNotFound) && !slices.Contains(known, name):
			continue // a replacement that was not needed, as far as we know
		case err == nil:
			id, status = box.SandboxID, string(box.Status)
		case !errors.Is(err, types.ErrBoxNotFound):
			status = "unknown: " + err.Error()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", name, dashIfEmpty(id), status)
	}
	_ = tw.Flush()
}
