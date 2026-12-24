package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// The work of `modalbox fork` is in internal/batch; this file parses flags and
// prints the result.
type (
	forkOptions = batch.ForkOptions
	forkDeps    = batch.Deps
	forkResult  = batch.ForkResult
	forkClone   = batch.ForkClone
)

func newForkCmd() *cobra.Command {
	var opts forkOptions
	var tagSpecs []string

	cmd := &cobra.Command{
		Use:   "fork <box> [-n N] [--name BASE] [--parallel P] [--collect DIR] [--after pause|keep|rm] [--timeout DUR] [--tag K=V] [--json] [-- command args...]",
		Short: "Snapshot a box once and fan out N clones, optionally running a command in each",
		Long: "Takes one filesystem snapshot of <box>, creates N clones from it in parallel (named <base>-f1, <base>-f2, ...), " +
			"optionally runs the same command in every clone as soon as it is ready (as user dev, in the cloned repo directory), " +
			"collects what each clone changed as a git patch with --collect, and then pauses (default with a command), keeps, " +
			"or removes each clone as soon as its work ends.\n\n" +
			"Ctrl-C and closing the terminal stop the commands and pause or remove the clones as --after says. A clone whose command had " +
			"finished, but whose changes were not completely copied to --collect, is paused even with --after rm, and the summary shows " +
			"how to copy or discard them. Pausing can take many minutes: press Ctrl-C again to see what is still going on, and once more to exit " +
			"without waiting. Start the fork with nohup if it is to go on after the terminal is closed.\n\n" +
			"Clones inherit the ports of <box>, and each clone's ports get public tunnel URLs of their own (see `modalbox up --help`).\n\n" +
			"Every clone is tagged modalbox_run=<run id> and inherits the source box's own tags. The summary has a list-price cost " +
			"estimate and the `modalbox cost` command that shows what Modal billed for the clones (persistent sx- sandboxes cannot " +
			"carry tags and are missing there).",
		Example: "  modalbox fork dev1 -n 5 --collect ./forks -- claude -p \"fix the flaky test in pkg/queue\"\n" +
			"  modalbox fork dev1 -n 3 --name exp            # 3 running clones exp-f1..exp-f3, like 3x `up --from dev1`",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			positional, command := args, []string(nil)
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				positional, command = args[:dash], args[dash:]
			}
			if len(positional) != 1 {
				return fmt.Errorf("%w: fork takes exactly one source box (got %d arguments before `--`); put the command to run after `--`", types.ErrInvalidConfig, len(positional))
			}
			opts.Source = positional[0]
			opts.Command = command
			tags, err := core.ParseTagAssignments(tagSpecs)
			if err != nil {
				return err
			}
			opts.Tags = tags
			if err := opts.Normalize(); err != nil {
				return err
			}

			deps, closeDeps, err := openBatchDeps(cmd, "fork")
			if err != nil {
				return err
			}
			deps.Live = &fanout.Live{}
			return finishOrQuit(ctx, deps.ErrOut, deps.Live, repeatedSignals, func() error {
				defer closeDeps()
				return runFork(ctx, deps, opts)
			})
		},
	}

	cmd.Flags().IntVarP(&opts.Count, "count", "n", batch.ForkDefaultCount, fmt.Sprintf("Number of clones to create (1-%d)", batch.ForkMaxCount))
	cmd.Flags().StringVar(&opts.BaseName, "name", "", "Base name for clones (<base>-f<i>; defaults to the source box name)")
	cmd.Flags().IntVar(&opts.Parallel, "parallel", batch.ForkDefaultParallel, "Maximum concurrent clone creates")
	cmd.Flags().StringVar(&opts.CollectDir, "collect", "", "Write each clone's changes as DIR/<run id>/<clone>.patch (requires a command)")
	cmd.Flags().StringVar(&opts.After, "after", "", "What to do with clones afterwards: pause, keep, or rm (default: pause with a command, keep without). A clone whose changes cannot be copied to --collect, also because it has no git repository, is paused instead of removed")
	cmd.Flags().DurationVar(&opts.Timeout, "timeout", 0, "Per-clone time limit for the command, in whole seconds (e.g. 30m; default: none)")
	cmd.Flags().StringArrayVar(&tagSpecs, "tag", nil, tagFlagHelp+". Overrides an inherited tag with the same key")
	cmd.Flags().BoolVar(&opts.JSON, "json", false, "Print the summary as JSON on stdout (live output and progress go to stderr)")

	return cmd
}

// runFork runs opts and prints the summary, also when the fork had problems.
func runFork(ctx context.Context, deps forkDeps, opts forkOptions) error {
	res, err := batch.Fork(ctx, deps, opts)
	if res == nil {
		return err
	}
	if opts.JSON {
		if jerr := printJSON(deps.Out, res); jerr != nil {
			return jerr
		}
	} else {
		renderForkSummary(deps.Out, res)
	}
	return err
}

func renderForkSummary(w io.Writer, res *forkResult) {
	fmt.Fprintf(w, "Forked %q from snapshot %s (after=%s)\n\n", res.Source, res.SnapshotImageID, res.After)
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSANDBOX\tSTATUS\tEXIT\tDURATION\tPATCH")
	for _, c := range res.Clones {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			c.Name, dashIfEmpty(c.SandboxID), c.Status, forkExitColumn(c, len(res.Command) > 0), forkDurationColumn(c), forkPatchColumn(c))
	}
	_ = tw.Flush()
	defer renderCost(w, res.Estimate, res.BilledCostCommand, res.BilledCostNote)

	if res.CollectDir == "" {
		return
	}
	fmt.Fprintf(w, "\nChanges collected in %s:\n", res.CollectDir)
	for _, c := range res.Clones {
		switch {
		case c.Patch != "":
			fmt.Fprintf(w, "  %s  %s\n", filepath.Base(c.Patch), c.PatchStat)
		case c.CollectError != "":
			fmt.Fprintf(w, "  %s  collect failed: %s\n", c.Name, c.CollectError)
		case c.CollectNote != "":
			fmt.Fprintf(w, "  %s  %s\n", c.Name, c.CollectNote)
		}
	}
	heading := "\n" + fanout.UnsavedHeading + "\n"
	for _, c := range res.Clones {
		if c.Unsaved != nil {
			fmt.Fprint(w, heading)
			heading = ""
			fanout.RenderUnsaved(w, c.Member, c.Unsaved)
		}
	}
}

func forkExitColumn(c *forkClone, hasCommand bool) string {
	switch {
	case !hasCommand:
		return "-"
	case c.ExitCode != nil:
		return strconv.Itoa(*c.ExitCode)
	case c.CommandError == fanout.ErrInterrupted:
		return "interrupted"
	case strings.HasPrefix(c.CommandError, "timed out"):
		return "timeout"
	case c.CommandError != "":
		return "error"
	default:
		return "-"
	}
}

func forkDurationColumn(c *forkClone) string {
	if !c.Ran {
		return "-"
	}
	return fanout.FormatDuration(time.Duration(c.DurationMS) * time.Millisecond)
}

func forkPatchColumn(c *forkClone) string {
	switch {
	case c.Patch != "":
		return c.Patch
	case c.CollectError != "":
		return "(collect failed)"
	case c.CollectNote != "":
		return "(" + c.CollectNote + ")"
	default:
		return "-"
	}
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
