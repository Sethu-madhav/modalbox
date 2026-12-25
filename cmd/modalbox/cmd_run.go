package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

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

If a sandbox ends early:
  When Modal takes one away (preemption, a platform error, a host short of memory),
  another is created in its place, at most twice, and named <name>-r1 or -r2. It gets
  the inputs again and repeats the interrupted item, without using a retry, or the
  whole command with the same MODALBOX_RUN_INDEX. It is billed too, and has a full
  --max-runtime of its own.
  An item that runs out of memory counts as failed; the others go on in a new sandbox.
  A sandbox that hits --max-runtime, a spend limit or its idle timeout is not
  replaced, and neither is a persistent one (sx-), for which Modal gives no reason.
  The summary says why each sandbox ended.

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
  --max-runtime. It pauses persistent ones (IDs starting with sx-, profiles dev and
  lite) instead, which stops the command and the billing.
  'modalbox ls' shows sandboxes that were left behind and 'modalbox rm' removes them.

Recipes:
  --recipe NAME|PATH supplies the machine, image, Volumes, Secrets and env, and the
  command from its [batch] section if there is none after '--'. Its service is not
  started and its ports are not opened; use --port for those you need. The first
  run says what that costs, runs the recipe's setup in one extra sandbox and saves a
  snapshot, from which later runs on this machine start.
  Changing the image, setup, env, Volumes or Secrets prepares it again.
  The snapshot stays on Modal until 'modalbox snapshot rm'. 'modalbox recipe
  prepare' does only this step.

The summary has a cost estimate at list price, and the 'modalbox cost' command that
shows what Modal billed.

History:
  modalbox keeps a record of every run and saves the output of its commands in
  ~/.modalbox/runs/<run id>, readable only by you. 'modalbox run ls' lists the runs
  and 'modalbox run show RUN-ID' shows one, with --logs its output. The record has the
  command, the items and the path of --env-file, but not the variables in that file.
  Nothing is deleted automatically.

Resuming:
  --resume RUN-ID starts a new run that does what an earlier one did not finish,
  whether that failed, was interrupted or was killed. Settings, items and inputs come
  from the earlier run, and so does the snapshot it started from. Only the flags
  listed at --resume can be changed. Local files are read again as they are now.
  With items, it runs those that did not succeed or whose output was not completely
  copied or is not in the --collect directory any more. Each keeps its
  MODALBOX_ITEM_INDEX, and its new output replaces what a failed attempt left.
  Without items, it starts only the sandboxes that did not succeed, with their
  MODALBOX_RUN_INDEX and the same MODALBOX_RUN_COUNT. This is not possible if modalbox
  was killed, because then nothing tells how the sandboxes ended.
  New output goes to the directory of the earlier run. If nothing is left to do, no
  sandbox is created. Resume the newest run of such a series, which has all results.

`

// resumeFlags can be given together with --resume. Everything else about the run
// is as it was.
var resumeFlags = []string{"resume", "count", "parallel", "retries", "gpu", "after", "timeout", "max-runtime", "idle", "json", "name"}

// checkResumeFlags refuses what --resume takes from the earlier run, and resets
// the defaults of the other flags, which would hide its values.
func checkResumeFlags(cmd *cobra.Command, args []string, opts *runOptions) error {
	if opts.Resume = strings.TrimSpace(opts.Resume); opts.Resume == "" {
		return fmt.Errorf("%w: --resume needs a run id (see `modalbox run ls`)", types.ErrInvalidConfig)
	}
	var refused []string
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if !slices.Contains(resumeFlags, f.Name) {
			refused = append(refused, "--"+f.Name)
		}
	})
	if len(refused) > 0 {
		return fmt.Errorf("%w: cannot combine --resume with %s: run %s is continued as it was started, except for --%s",
			types.ErrInvalidConfig, strings.Join(refused, ", "), opts.Resume, strings.Join(resumeFlags[1:], ", --"))
	}
	if len(args) > 0 || cmd.ArgsLenAtDash() >= 0 {
		return fmt.Errorf("%w: cannot combine --resume with a command: run %s is continued with its own", types.ErrInvalidConfig, opts.Resume)
	}
	set := cmd.Flags().Changed
	if !set("name") {
		opts.BaseName = ""
	}
	if !set("parallel") {
		opts.Parallel = 0
	}
	if !set("after") {
		opts.After = ""
	}
	if !set("max-runtime") {
		opts.MaxRuntime = 0
	}
	opts.NoRetries, opts.NoTimeout = set("retries"), set("timeout")
	return nil
}

// openRunDeps is replaced by tests.
var openRunDeps = openBatchDeps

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
			"  modalbox run --recipe blender -n 4 --input ./scene.blend --collect ./renders\n\n" +
			"  # Do what an earlier run did not finish, this time on another GPU\n" +
			"  modalbox run --resume k3x9qa --gpu A100",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			resume := cmd.Flags().Changed("resume")
			dash := cmd.ArgsLenAtDash()
			switch {
			case resume:
				if err := checkResumeFlags(cmd, args, &opts); err != nil {
					return err
				}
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
			if !resume { // that needs the history first
				if err := opts.Normalize(); err != nil {
					return err
				}
			}

			deps, closeDeps, err := openRunDeps(cmd, "run")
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
	f.StringVar(&opts.Resume, "resume", "", "Do what this earlier run (see 'modalbox run ls') did not finish, with its settings. Can be combined only with --"+strings.Join(resumeFlags[1:], ", --"))
	f.IntVarP(&opts.Count, "count", "n", 0, fmt.Sprintf("Number of sandboxes (1-%d; default 1, or min(items, %d) with items)", batch.MaxCount, batch.DefaultItemWorkers))
	f.StringVar(&opts.BaseName, "name", batch.DefaultBaseName, "Base name for sandboxes: <base>-<run id>-<index>")
	f.StringVar(&opts.Recipe, "recipe", "", "Workload recipe: a built-in name (see 'modalbox recipe ls') or a .toml path. Prepared once per machine, then reused as a snapshot")
	f.BoolVar(&opts.Rebuild, "rebuild", false, "With --recipe: run its setup again and replace the saved snapshot")
	f.BoolVar(&opts.SkipSetup, "skip-setup", false, "With --recipe: do not prepare; start from the recipe's image, --image or --from as it is")
	f.StringVar(&opts.From, "from", "", "Start every sandbox from a box (snapshotted once), a saved snapshot, or a Modal image ID (im-...)")
	f.StringVar(&opts.Image, "image", "", "Container image ref or Modal image ID (im-...) instead of the default image")
	f.StringVarP(&opts.Profile, "profile", "p", "", "Machine profile: dev, lite, or gpu (default dev, or gpu with --gpu)")
	f.StringVar(&opts.GPU, "gpu", "", types.GPUHelp+"; per sandbox, implies --profile gpu")
	f.StringVar(&opts.Idle, "idle", "", "Idle timeout (gpu profile: 5m-10m, default 10m). A sandbox is not idle while your command runs, "+
		"but what the command leaves in the background does not count")
	f.StringArrayVar(&opts.Secrets, "secret", nil, "Modal named secret to attach (repeatable)")
	f.StringArrayVar(&opts.Volumes, "volume", nil, "Mount a Modal Volume as <name>:</abs/path> (repeatable); the place for large inputs such as model weights")
	f.StringVar(&opts.EnvFile, "env-file", "", "Path to a .env file whose variables are injected into every sandbox")
	f.StringSliceVar(&opts.Ports, "port", nil, "Expose port(s) of each sandbox (repeatable or comma-separated). "+publicPortHelp)
	f.StringArrayVar(&tagSpecs, "tag", nil, tagFlagHelp+". modalbox_run=<run id> is always set")
	f.IntVar(&opts.Parallel, "parallel", batch.DefaultParallel, "Maximum concurrent sandbox creates")
	f.StringVar(&opts.ItemsFile, "items", "", "File with one work item per line (blank lines and # comments skipped); sandboxes pull items from one queue")
	f.StringArrayVar(&opts.Items, "item", nil, "A work item (repeatable; added after --items)")
	f.IntVar(&opts.Retries, "retries", 0, fmt.Sprintf("Re-queue a failed item up to K times, preferably onto another sandbox (0-%d; needs items). Losing the sandbox to Modal does not count", batch.MaxRetries))
	f.StringArrayVar(&opts.Inputs, "input", nil, "Copy LOCAL[:REMOTE] (file or directory) into every sandbox before work starts (default REMOTE: "+batch.DefaultInputDir+"/<name>, or <name> in the recipe's batch.input_dir). "+
		"Sent as a tar stream over the exec channel, compressed if the image has gzip. That is slow for big data: put large inputs on a Modal Volume (--volume) instead")
	f.StringVar(&opts.CollectDir, "collect", "", "Fetch --output from each sandbox (or after each item) into DIR/<run id>/<sandbox or item>/")
	f.StringVar(&opts.OutputPath, "output", fanout.DefaultOutputDir, "Output directory inside each sandbox (MODALBOX_OUTPUT), not on a Volume. modalbox owns it: it is emptied before work starts and before each item. With --recipe the default is its batch.output_dir")
	f.StringVar(&opts.Workdir, "workdir", core.WorkspaceDir, "Directory the command runs in. With --recipe the default is its batch.workdir")
	f.StringVar(&opts.After, "after", fanout.AfterRm, "What to do with each sandbox when its work is done, failed, or interrupted: rm, pause, or keep (rm pauses a sandbox that has the only copy of finished output)")
	f.DurationVar(&opts.Timeout, "timeout", 0, "Time limit per command run (per item with items) in whole seconds, e.g. 30m; default none")
	f.DurationVar(&opts.MaxRuntime, "max-runtime", batch.DefaultMaxRuntime, "Hard lifetime of each sandbox (1m-24h); one that replaces a lost sandbox starts anew. Modal enforces it even if this process dies; persistent sandboxes (dev, lite) are then paused, not removed")
	f.BoolVar(&opts.JSON, "json", false, "Print the summary as JSON on stdout (live output and progress go to stderr)")
	cmd.AddCommand(newRunLsCmd(), newRunShowCmd())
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

// openBatchDeps opens local state and the Modal client for `run`, `fork` and
// `recipe prepare`. close must be called when err is nil.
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

// newBatchDeps is what every way of starting a run has in common: `run`, `fork`,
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
	runsDir, err := types.RunsDir()
	if err != nil {
		runsDir = "" // no home directory: runs are not logged
	}
	lockDir, err := core.LockDir()
	if err != nil {
		lockDir = ""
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
		RunsDir:   runsDir,
		LockDir:   lockDir,
		BeforeTeardown: func(ctx context.Context, b *types.Box) {
			_ = ssh.CloseControlMaster(ctx, b.SSHHost())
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

// replacements counts the sandboxes that this run created in place of lost ones.
func replacements(res *batch.Result) int {
	n := 0
	for _, s := range res.Sandboxes {
		if s.Replaces != "" && s.FromRun == "" {
			n++
		}
	}
	return n
}

func renderRunSummary(w io.Writer, res *batch.Result) {
	one, many := "sandbox", "sandboxes"
	if res.Mode == batch.ModeItems {
		one, many = "item", "items"
	}
	if res.RunID == "" { // --resume without anything left to do
		fmt.Fprintf(w, "Nothing was run: run %s is already complete (%s).\n", res.ParentRunID, fanout.Plural(res.Skipped, one, many))
		if res.CollectDir != "" {
			fmt.Fprintf(w, "Its outputs are under %s\n", res.CollectDir)
		}
		return
	}
	from := "the default image"
	if res.Image != "" {
		from = res.Image
	}
	replaced := ""
	if n := replacements(res); n > 0 {
		replaced = fmt.Sprintf(" and %s for lost ones", fanout.Plural(n, "replacement", "replacements"))
	}
	fmt.Fprintf(w, "Run %s: %s%s from %s (after=%s)\n", res.RunID, fanout.Plural(res.Count, "sandbox", "sandboxes"), replaced, from, res.After)
	if res.ParentRunID != "" {
		fmt.Fprintf(w, "Continues run %s: %s already complete and not run again\n", res.ParentRunID, fanout.Plural(res.Skipped, one, many))
	}
	fmt.Fprintln(w)
	renderRunSandboxes(w, res)
	if res.Mode == batch.ModeItems {
		fmt.Fprintln(w)
		renderRunItems(w, res.Items)
	}
	if res.CollectDir != "" {
		fmt.Fprintf(w, "\nOutputs collected under %s\n", res.CollectDir)
	}
	if res.LogDir != "" {
		fmt.Fprintf(w, "\nLogs saved in %s (`modalbox run show %s --logs`)\n", res.LogDir, res.RunID)
	}
	renderUnsavedOutputs(w, res)
	renderCost(w, res.Estimate, res.BilledCostCommand, res.BilledCostNote)
}

func renderRunSandboxes(w io.Writer, res *batch.Result) {
	tw := newSummaryTable(w)
	if res.Mode == batch.ModeItems {
		fmt.Fprintln(tw, "NAME\tSANDBOX\tSTATUS\tITEMS")
		for _, s := range res.Sandboxes {
			items := "-"
			if s.CreateError == "" && s.SandboxID != "" {
				items = fmt.Sprintf("%d done, %d failed", s.ItemsDone, s.ItemsFailed)
				if s.TerminationReason != "" {
					items += " (" + runTermination(s) + ")"
				} else if s.PrepareError != "" {
					items = "prepare failed"
				} else if s.Retired != "" {
					items += " (stopped: sandbox unusable)"
				} else if s.Unsaved != nil {
					items += " (stopped: holds output that was not copied)"
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, dashIfEmpty(s.SandboxID), s.Status, items)
		}
	} else {
		fmt.Fprintln(tw, "NAME\tSANDBOX\tSTATUS\tEXIT\tDURATION\tOUTPUT")
		for _, s := range res.Sandboxes {
			dur := "-"
			if s.Ran {
				dur = fanout.FormatDuration(time.Duration(s.DurationMS) * time.Millisecond)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, dashIfEmpty(s.SandboxID), s.Status, runExitColumn(s), dur, runOutputColumn(s.Output, s.CollectNote, s.CollectError))
		}
	}
	_ = tw.Flush()
}

func renderRunItems(w io.Writer, items []*fanout.Item) {
	tw := newSummaryTable(w)
	fmt.Fprintln(tw, "#\tITEM\tSTATUS\tEXIT\tTRIES\tSANDBOX\tDURATION\tOUTPUT")
	for _, it := range items {
		exit, sandbox, dur := "-", "-", "-"
		if a := it.LastAttempt(); a != nil {
			sandbox = a.Sandbox
			dur = fanout.FormatDuration(time.Duration(a.DurationMS) * time.Millisecond)
			switch {
			case a.TerminationReason != "":
				exit = describeTermination(a.TerminationReason)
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
}

// renderUnsavedOutputs lists the output that is only in the run's sandboxes.
func renderUnsavedOutputs(w io.Writer, res *batch.Result) {
	heading := "\n" + fanout.UnsavedHeading + "\n"
	for _, s := range res.Sandboxes {
		if s.Unsaved != nil {
			fmt.Fprint(w, heading)
			heading = ""
			fanout.RenderUnsaved(w, s.Member, s.Unsaved)
		}
	}
}

func describeTermination(reason string) string {
	return types.TerminationReason(reason).Describe()
}

// runTermination says why Modal ended the sandbox and what took its place.
func runTermination(s *batch.Sandbox) string {
	text := describeTermination(s.TerminationReason)
	if s.ReplacedBy != "" {
		text += "; replaced by " + s.ReplacedBy
	}
	return text
}

func runExitColumn(s *batch.Sandbox) string {
	switch {
	case s.TerminationReason != "" && s.ExitCode != nil && s.CommandError == "":
		// The command was over; only its output was not copied.
		return fmt.Sprintf("%d (then %s)", *s.ExitCode, runTermination(s))
	case s.TerminationReason != "":
		return runTermination(s)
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
