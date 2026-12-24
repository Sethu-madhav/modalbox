package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// The work of `modalbox run` is in internal/batch; this file parses flags and
// prints the result.
type (
	runOptions = batch.Options
	runDeps    = batch.Deps
)

const runHelp = `Creates -n sandboxes in parallel, copies --input files in, runs the command after
'--' in each (as user dev, in --workdir), copies the outputs back to --collect DIR,
and removes each sandbox as soon as its work ends, whether that succeeded, failed
or timed out (--after rm, the default).

Dividing the work:
  Without items, the command runs once per sandbox. It splits the work itself, for
  example into frame ranges, by MODALBOX_RUN_INDEX (0 to N-1) and
  MODALBOX_RUN_COUNT. MODALBOX_RUN_NAME and MODALBOX_RUN_ID are set too.
  With --items FILE or --item X, the sandboxes take items from one queue. The
  command runs once per item, which is in MODALBOX_ITEM (its index in
  MODALBOX_ITEM_INDEX) and replaces every {} in the arguments.

Inputs:
  --input ./scene.blend goes to scene.blend in the directory MODALBOX_INPUT, which
  is /home/dev/inputs or the recipe's batch.input_dir. It exists without --input
  too, and cannot overlap --output.

Results:
  Write them to MODALBOX_OUTPUT (--output). modalbox empties that directory before
  work starts and before each item, so it cannot be on a Volume. Without --collect
  it is deleted with the sandbox. If it cannot be copied, the sandbox is paused
  ($0/hr) instead of removed and takes no more items, and the summary shows how to
  copy or discard the output.

Stopping early:
  Ctrl-C, closing the terminal, and ending the program that reads the output (as
  in '| head') all stop the commands and remove the sandboxes. Outputs already
  copied stay. If a command had finished but its output was not completely copied,
  its sandbox is paused as described above. Output of commands that were still
  running is lost, unless --after is pause or keep.
  Pausing can take many minutes. Press Ctrl-C again to see what is still going on,
  and once more to exit without waiting.
  Start the run with nohup if it is to go on after the terminal is closed.

If this machine crashes or goes offline:
  Modal ends gpu sandboxes, and any others that are not persistent, after
  --max-runtime. For persistent ones (IDs starting with sx-, profiles dev and lite)
  modalbox requests the same limit but cannot confirm that Modal applies it.
  'modalbox ls' shows sandboxes that were left behind and 'modalbox rm' removes them.

Recipes:
  --recipe NAME|PATH supplies the machine, image, Volumes, Secrets and env, and the
  command from its [batch] section if there is none after '--'. Its service is not
  started. The first run says what that costs, runs the recipe's setup in one extra
  sandbox and saves a snapshot, from which later runs on this machine start.
  Changing the image, setup, service, env, Volumes or Secrets prepares it again.
  The snapshot stays on Modal until 'modalbox snapshot rm'. 'modalbox recipe
  prepare' does only this step.

The summary has a cost estimate at list price, and the 'modalbox cost' command that
shows what Modal billed.

`

func newRunCmd() *cobra.Command {
	var opts runOptions
	var tagSpecs []string

	cmd := &cobra.Command{
		Use:   "run [flags] -- command [args...]",
		Short: "Create N short-lived sandboxes, run a command in each, collect outputs, and remove them",
		Long:  runHelp + recipe.PrecedenceHelp,
		Example: "  # Set a box up once, snapshot it, fan out from the snapshot\n" +
			"  modalbox snapshot ml --name render-base\n" +
			"  modalbox run --from render-base --gpu L4 -n 4 --collect ./renders -- \\\n" +
			"    sh -c 'blender -b scene.blend -o \"$MODALBOX_OUTPUT/f_####\" -s $((MODALBOX_RUN_INDEX*25+1)) -e $((MODALBOX_RUN_INDEX*25+25)) -a'\n\n" +
			"  # One shared queue of inputs over 3 GPU workers, each failure retried once on another worker\n" +
			"  modalbox run --from hunyuan-base --gpu A100,H100 -n 3 --items images.txt --retries 1 \\\n" +
			"    --input ./images:/home/dev/images --collect ./meshes -- python gen.py --image {} --out /home/dev/outputs\n\n" +
			"  # A recipe's own batch command, sharded over 4 GPUs; the first run prepares the recipe\n" +
			"  modalbox run --recipe blender -n 4 --input ./scene.blend --collect ./renders",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			dash := cmd.ArgsLenAtDash()
			switch {
			case dash < 0 && len(args) > 0:
				return fmt.Errorf("%w: put the command to run after `--` (modalbox run [flags] -- %s)", types.ErrInvalidConfig, strings.Join(args, " "))
			case dash > 0:
				return fmt.Errorf("%w: run takes no arguments before `--` (got %q); put the command after `--`", types.ErrInvalidConfig, args[:dash])
			case dash == 0:
				opts.Command = args
			}
			// Flags left alone must reach batch empty, so a recipe can fill them.
			if !cmd.Flags().Changed("output") {
				opts.OutputPath = ""
			}
			if !cmd.Flags().Changed("workdir") {
				opts.Workdir = ""
			}
			tags, err := core.ParseTagAssignments(tagSpecs)
			if err != nil {
				return err
			}
			opts.Tags = tags
			if err := opts.Normalize(); err != nil {
				return err
			}

			deps, closeDeps, err := openBatchDeps(cmd, "run")
			if err != nil {
				return err
			}
			deps.Live = &fanout.Live{}
			return finishOrQuit(ctx, deps.ErrOut, deps.Live, repeatedSignals, func() error {
				defer closeDeps()
				return runRun(ctx, deps, opts)
			})
		},
	}

	f := cmd.Flags()
	f.IntVarP(&opts.Count, "count", "n", 0, fmt.Sprintf("Number of sandboxes (1-%d; default 1, or min(items, %d) with items)", batch.MaxCount, batch.DefaultItemWorkers))
	f.StringVar(&opts.BaseName, "name", batch.DefaultBaseName, "Base name for sandboxes: <base>-<run id>-<index>")
	f.StringVar(&opts.Recipe, "recipe", "", "Workload recipe: a built-in name (see 'modalbox recipe ls') or a .toml path. Prepared once per machine, then reused as a snapshot")
	f.BoolVar(&opts.Rebuild, "rebuild", false, "With --recipe: run its setup again and replace the saved snapshot")
	f.BoolVar(&opts.SkipSetup, "skip-setup", false, "With --recipe: do not prepare; start from the recipe's image, --image or --from as it is")
	f.StringVar(&opts.From, "from", "", "Start every sandbox from a box (snapshotted once), a saved snapshot, or a Modal image ID (im-...)")
	f.StringVar(&opts.Image, "image", "", "Container image ref or Modal image ID (im-...) instead of the default image")
	f.StringVarP(&opts.Profile, "profile", "p", "", "Machine profile: dev, lite, or gpu (default dev, or gpu with --gpu)")
	f.StringVar(&opts.GPU, "gpu", "", types.GPUHelp+"; per sandbox, implies --profile gpu")
	f.StringVar(&opts.Idle, "idle", "", "Idle timeout (gpu profile: 5m-10m, default 10m). UNVERIFIED: whether a long-running command counts as activity "+
		"for Modal's idle timer has not been confirmed; if it does not, a gpu sandbox can be stopped mid-command after this long")
	f.StringArrayVar(&opts.Secrets, "secret", nil, "Modal named secret to attach (repeatable)")
	f.StringArrayVar(&opts.Volumes, "volume", nil, "Mount a Modal Volume as <name>:</abs/path> (repeatable); the place for large inputs such as model weights")
	f.StringVar(&opts.EnvFile, "env-file", "", "Path to a .env file whose variables are injected into every sandbox")
	f.StringSliceVar(&opts.Ports, "port", nil, "Expose extra encrypted preview port(s) (repeatable or comma-separated)")
	f.StringArrayVar(&tagSpecs, "tag", nil, tagFlagHelp+". modalbox_run=<run id> is always set")
	f.IntVar(&opts.Parallel, "parallel", batch.DefaultParallel, "Maximum concurrent sandbox creates")
	f.StringVar(&opts.ItemsFile, "items", "", "File with one work item per line (blank lines and # comments skipped); sandboxes pull items from one queue")
	f.StringArrayVar(&opts.Items, "item", nil, "A work item (repeatable; added after --items)")
	f.IntVar(&opts.Retries, "retries", 0, fmt.Sprintf("Re-queue a failed item up to K times, preferably onto another sandbox (0-%d; needs items)", batch.MaxRetries))
	f.StringArrayVar(&opts.Inputs, "input", nil, "Copy LOCAL[:REMOTE] (file or directory) into every sandbox before work starts (default REMOTE: "+batch.DefaultInputDir+"/<name>, or <name> in the recipe's batch.input_dir). "+
		"Sent as a tar stream over the exec channel, which is slow for big data: put large inputs on a Modal Volume (--volume) instead")
	f.StringVar(&opts.CollectDir, "collect", "", "Fetch --output from each sandbox (or after each item) into DIR/<run id>/<sandbox or item>/")
	f.StringVar(&opts.OutputPath, "output", fanout.DefaultOutputDir, "Output directory inside each sandbox (MODALBOX_OUTPUT), not on a Volume. modalbox owns it: it is emptied before work starts and before each item. With --recipe the default is its batch.output_dir")
	f.StringVar(&opts.Workdir, "workdir", core.WorkspaceDir, "Directory the command runs in. With --recipe the default is its batch.workdir")
	f.StringVar(&opts.After, "after", fanout.AfterRm, "What to do with each sandbox when its work is done, failed, or interrupted: rm, pause, or keep (rm pauses a sandbox that has the only copy of finished output)")
	f.DurationVar(&opts.Timeout, "timeout", 0, "Time limit per command run (per item with items) in whole seconds, e.g. 30m; default none")
	f.DurationVar(&opts.MaxRuntime, "max-runtime", batch.DefaultMaxRuntime, "Hard lifetime of each sandbox (1m-24h). Modal enforces it for gpu sandboxes even if this process dies; for persistent ones (dev, lite) it is only requested")
	f.BoolVar(&opts.JSON, "json", false, "Print the summary as JSON on stdout (live output and progress go to stderr)")
	return cmd
}

// refuseHubClient returns an error if this CLI has no Modal credentials of its
// own because it is configured to use a hub.
func refuseHubClient(cfg *types.Config, what string) error {
	if strings.TrimSpace(cfg.HubURL) == "" {
		return nil
	}
	return fmt.Errorf("%s needs local Modal credentials, but this CLI is configured as a secondary hub client (%s); run it on the hub host", what, cfg.HubURL)
}

// openBatchDeps opens local state and the Modal client for `run` and `recipe
// prepare`. close must be called when err is nil.
func openBatchDeps(cmd *cobra.Command, name string) (deps batch.Deps, closeAll func(), err error) {
	cfg, err := types.LoadConfig()
	if err != nil {
		return deps, nil, err
	}
	if err := refuseHubClient(cfg, "`modalbox "+name+"`"); err != nil {
		return deps, nil, err
	}
	st, err := openLocalStore()
	if err != nil {
		return deps, nil, err
	}
	pubKey, _, err := ensureOrReadPublicKey(cfg)
	if err != nil {
		_ = st.Close()
		return deps, nil, fmt.Errorf("resolve SSH public key: %w", err)
	}
	lifecycle, err := newLifecycleClient(cfg, st)
	if err != nil {
		_ = st.Close()
		return deps, nil, err
	}
	deps = newBatchDeps(cfg, st, lifecycle)
	deps.BaseOpts.SSHPubKey = pubKey
	deps.Out, deps.ErrOut = cmd.OutOrStdout(), cmd.ErrOrStderr()
	return deps, func() { lifecycle.Close(); _ = st.Close() }, nil
}

// newBatchDeps is what every way of starting a run has in common: `run`,
// `recipe prepare` and the MCP server. The caller sets BaseOpts.SSHPubKey and
// the writers. It must stay the only place that sets Workspace, or recipe
// snapshots prepared one way would not be found another way.
func newBatchDeps(cfg *types.Config, st types.Store, lifecycle types.LifecycleClient) batch.Deps {
	// A Modal token belongs to one workspace, so its public id tells
	// workspaces apart.
	workspace := ""
	if creds, err := core.ResolveCredentials(cfg); err == nil {
		workspace = creds.TokenID + "/" + creds.Environment
	}
	return batch.Deps{
		Store:     st,
		Lifecycle: lifecycle,
		BaseOpts: types.CreateOpts{
			AppName:          cfg.AppName,
			Image:            cfg.DefaultImage,
			InitScript:       image.InitScript,
			DockerLazyScript: image.DockerLazyScript,
		},
		Workspace: workspace,
		Pause: func(ctx context.Context, b *types.Box) (*types.Box, error) {
			_ = ssh.CloseControlMaster(ctx, b.SSHHost())
			return pauseLocalBox(ctx, b, st, lifecycle)
		},
		Remove: func(ctx context.Context, b *types.Box, errOut io.Writer) error {
			_ = ssh.CloseControlMaster(ctx, b.SSHHost())
			return removeLocalBox(ctx, b, st, lifecycle, false, errOut)
		},
	}
}

// runRun runs opts and prints the summary, also when the run had problems.
func runRun(ctx context.Context, deps runDeps, opts runOptions) error {
	res, err := batch.Run(ctx, deps, opts)
	if res == nil {
		return err
	}
	if opts.JSON {
		if jerr := printJSON(deps.Out, res); jerr != nil {
			return jerr
		}
	} else {
		renderRunSummary(deps.Out, res)
	}
	return err
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// renderCost prints the estimate and how to see the billed amount.
func renderCost(w io.Writer, est fanout.CostEstimate, command, note string) {
	if est.SandboxSeconds <= 0 {
		return
	}
	fmt.Fprintf(w, "\nCost estimate: %s\n", est)
	fmt.Fprintf(w, "Billed cost:   %s\n               (%s)\n", command, note)
}

func renderRunSummary(w io.Writer, res *batch.Result) {
	from := "the default image"
	if res.Image != "" {
		from = res.Image
	}
	fmt.Fprintf(w, "Run %s: %s from %s (after=%s)\n\n", res.RunID, fanout.Plural(res.Count, "sandbox", "sandboxes"), from, res.After)

	tw := newSummaryTable(w)
	if res.Mode == batch.ModeItems {
		fmt.Fprintln(tw, "NAME\tSANDBOX\tSTATUS\tITEMS")
		for _, s := range res.Sandboxes {
			items := "-"
			if s.Created() || s.ItemsDone+s.ItemsFailed > 0 {
				items = fmt.Sprintf("%d done, %d failed", s.ItemsDone, s.ItemsFailed)
				if s.PrepareError != "" {
					items = "prepare failed"
				} else if s.Retired != "" {
					items += " (stopped: sandbox unusable)"
				} else if s.Unsaved != nil {
					items += " (stopped: holds output that was not copied)"
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, dashIfEmpty(s.SandboxID), s.Status, items)
		}
		_ = tw.Flush()

		fmt.Fprintln(w)
		tw = newSummaryTable(w)
		fmt.Fprintln(tw, "#\tITEM\tSTATUS\tEXIT\tTRIES\tSANDBOX\tDURATION\tOUTPUT")
		for _, it := range res.Items {
			exit, sandbox, dur := "-", "-", "-"
			if a := it.LastAttempt(); a != nil {
				sandbox = a.Sandbox
				dur = fanout.FormatDuration(time.Duration(a.DurationMS) * time.Millisecond)
				switch {
				case a.ExitCode != nil:
					exit = fmt.Sprint(*a.ExitCode)
				case strings.HasPrefix(a.Error, "timed out"):
					exit = "timeout"
				case a.Error == fanout.ErrInterrupted:
					exit = "interrupted"
				case a.Error != "":
					exit = "error"
				}
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", it.Index, runTruncate(it.Value, 40), it.Status, exit, len(it.Attempts), sandbox, dur, runOutputColumn(it.Output, it.CollectNote, it.CollectError))
		}
		_ = tw.Flush()
	} else {
		fmt.Fprintln(tw, "NAME\tSANDBOX\tSTATUS\tEXIT\tDURATION\tOUTPUT")
		for _, s := range res.Sandboxes {
			dur := "-"
			if s.Ran {
				dur = fanout.FormatDuration(time.Duration(s.DurationMS) * time.Millisecond)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, dashIfEmpty(s.SandboxID), s.Status, runExitColumn(s), dur, runOutputColumn(s.Output, s.CollectNote, s.CollectError))
		}
		_ = tw.Flush()
	}
	if res.CollectDir != "" {
		fmt.Fprintf(w, "\nOutputs collected under %s\n", res.CollectDir)
	}
	heading := "\n" + fanout.UnsavedHeading + "\n"
	for _, s := range res.Sandboxes {
		if s.Unsaved != nil {
			fmt.Fprint(w, heading)
			heading = ""
			fanout.RenderUnsaved(w, s.Member, s.Unsaved)
		}
	}
	renderCost(w, res.Estimate, res.BilledCostCommand, res.BilledCostNote)
}

func runExitColumn(s *batch.Sandbox) string {
	switch {
	case s.ExitCode != nil:
		return fmt.Sprint(*s.ExitCode)
	case s.PrepareError != "":
		return "prepare failed"
	case s.CommandError == fanout.ErrInterrupted:
		return "interrupted"
	case strings.HasPrefix(s.CommandError, "timed out"):
		return "timeout"
	case s.CommandError != "":
		return "error"
	default:
		return "-"
	}
}

func runOutputColumn(output, note, errText string) string {
	switch {
	case errText != "":
		return "(collect failed)"
	case output != "":
		return output
	case note != "":
		return "(" + note + ")"
	default:
		return "-"
	}
}

func newSummaryTable(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
}

func runTruncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
