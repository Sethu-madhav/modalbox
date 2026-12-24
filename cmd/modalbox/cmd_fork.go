package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// forkMaxCount caps clones per fork: every clone is a separately billed sandbox.
	forkMaxCount        = 16
	forkDefaultCount    = 2
	forkDefaultParallel = 4

	// forkAfterTimeout bounds the --after phase. It runs on a context detached
	// from Ctrl-C so an interrupted fork still parks or removes its clones.
	forkAfterTimeout = fanout.DefaultAfterTimeout
)

// --after actions.
const (
	forkAfterPause = fanout.AfterPause
	forkAfterKeep  = fanout.AfterKeep
	forkAfterRm    = fanout.AfterRm
)

func newForkCmd() *cobra.Command {
	var opts forkOptions
	var tagSpecs []string

	cmd := &cobra.Command{
		Use:   "fork <box> [-n N] [--name BASE] [--parallel P] [--collect DIR] [--after pause|keep|rm] [--timeout DUR] [--tag K=V] [--json] [-- command args...]",
		Short: "Snapshot a box once and fan out N clones, optionally running a command in each",
		Long: "Takes one filesystem snapshot of <box>, creates N clones from it in parallel (named <base>-f1, <base>-f2, ...), " +
			"optionally runs the same command in every clone at the same time (as user dev, in the cloned repo directory), " +
			"collects what each clone changed as a git patch with --collect, and then pauses (default with a command), keeps, " +
			"or removes the clones.\n\n" +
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
			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()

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
			if err := opts.normalize(); err != nil {
				return err
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.HubURL) != "" {
				return fmt.Errorf("`modalbox fork` needs local Modal credentials, but this CLI is configured as a secondary hub client (%s); run fork on the hub host", cfg.HubURL)
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}

			pubKey, _, err := ensureOrReadPublicKey(cfg)
			if err != nil {
				_ = st.Close()
				return fmt.Errorf("resolve SSH public key: %w", err)
			}

			lifecycle, err := newLifecycleClient(cfg, st)
			if err != nil {
				_ = st.Close()
				return err
			}

			deps := forkDeps{
				Store:     st,
				Lifecycle: lifecycle,
				BaseOpts: types.CreateOpts{
					AppName:          cfg.AppName,
					SSHPubKey:        pubKey,
					InitScript:       image.InitScript,
					DockerLazyScript: image.DockerLazyScript,
				},
				Out:    out,
				ErrOut: errOut,
				Pause: func(ctx context.Context, b *types.Box) (*types.Box, error) {
					_ = ssh.CloseControlMaster(ctx, b.SSHHost())
					return pauseLocalBox(ctx, b, st, lifecycle)
				},
				Remove: func(ctx context.Context, b *types.Box, errOut io.Writer) error {
					_ = ssh.CloseControlMaster(ctx, b.SSHHost())
					return removeLocalBox(ctx, b, st, lifecycle, false, errOut)
				},
				Live: &fanout.Live{},
			}
			return finishOrQuit(ctx, errOut, deps.Live, repeatedSignals, func() error {
				defer st.Close()
				defer lifecycle.Close()
				return runFork(ctx, deps, opts)
			})
		},
	}

	cmd.Flags().IntVarP(&opts.Count, "count", "n", forkDefaultCount, fmt.Sprintf("Number of clones to create (1-%d)", forkMaxCount))
	cmd.Flags().StringVar(&opts.BaseName, "name", "", "Base name for clones (<base>-f<i>; defaults to the source box name)")
	cmd.Flags().IntVar(&opts.Parallel, "parallel", forkDefaultParallel, "Maximum concurrent clone creates")
	cmd.Flags().StringVar(&opts.CollectDir, "collect", "", "Write each clone's changes as DIR/<clone>.patch (requires a command)")
	cmd.Flags().StringVar(&opts.After, "after", "", "What to do with clones afterwards: pause, keep, or rm (default: pause with a command, keep without). A clone whose changes cannot be copied to --collect is paused instead of removed")
	cmd.Flags().DurationVar(&opts.Timeout, "timeout", 0, "Per-clone time limit for the command, in whole seconds (e.g. 30m; default: none)")
	cmd.Flags().StringArrayVar(&tagSpecs, "tag", nil, tagFlagHelp+". Overrides an inherited tag with the same key")
	cmd.Flags().BoolVar(&opts.JSON, "json", false, "Print the summary as JSON on stdout (live output and progress go to stderr)")

	return cmd
}

// forkOptions are the user-facing knobs of `modalbox fork`.
type forkOptions struct {
	Source     string
	Count      int
	BaseName   string
	Parallel   int
	CollectDir string
	After      string // "" selects the default for the mode.
	Timeout    time.Duration
	JSON       bool
	Command    []string
	// Tags are added to the source box's tags on every clone.
	Tags map[string]string
}

func (o *forkOptions) normalize() error {
	if o.Count < 1 {
		return fmt.Errorf("%w: --count must be at least 1 (got %d)", types.ErrInvalidConfig, o.Count)
	}
	if o.Count > forkMaxCount {
		return fmt.Errorf("%w: --count %d exceeds the maximum of %d clones per fork; every clone is a separately billed Modal sandbox", types.ErrInvalidConfig, o.Count, forkMaxCount)
	}
	if o.Parallel < 1 {
		return fmt.Errorf("%w: --parallel must be at least 1 (got %d)", types.ErrInvalidConfig, o.Parallel)
	}
	if err := fanout.CheckTimeout(o.Timeout); err != nil {
		return err
	}
	for k := range o.Tags {
		if strings.EqualFold(strings.TrimSpace(k), fanout.TagRun) {
			return fmt.Errorf("%w: tag %q is set by modalbox itself", types.ErrInvalidConfig, k)
		}
	}
	hasCommand := len(o.Command) > 0
	if strings.TrimSpace(o.CollectDir) != "" && !hasCommand {
		return fmt.Errorf("%w: --collect requires a command after `--` (there is nothing to collect from a plain fork)", types.ErrInvalidConfig)
	}
	if o.Timeout > 0 && !hasCommand {
		return fmt.Errorf("%w: --timeout requires a command after `--`", types.ErrInvalidConfig)
	}
	o.CollectDir = strings.TrimSpace(o.CollectDir)
	o.After = strings.ToLower(strings.TrimSpace(o.After))
	switch o.After {
	case "":
		if hasCommand {
			o.After = forkAfterPause
		} else {
			o.After = forkAfterKeep
		}
	case forkAfterPause, forkAfterKeep, forkAfterRm:
	default:
		return fmt.Errorf("%w: --after must be pause, keep, or rm (got %q)", types.ErrInvalidConfig, o.After)
	}
	return nil
}

// forkDeps are the collaborators runFork needs; tests substitute fakes.
type forkDeps struct {
	Store     types.Store
	Lifecycle types.LifecycleClient
	// BaseOpts supplies the non-inherited CreateOpts fields (AppName,
	// SSHPubKey, init scripts) shared by every clone.
	BaseOpts types.CreateOpts
	Out      io.Writer
	ErrOut   io.Writer
	// Pause parks a clone at $0 (default: pauseLocalBox).
	Pause func(ctx context.Context, box *types.Box) (*types.Box, error)
	// Remove terminates a clone and deletes it from the store (default: removeLocalBox).
	Remove       func(ctx context.Context, box *types.Box, errOut io.Writer) error
	AfterTimeout time.Duration
	// NewRunID generates the run id clones are tagged with (default
	// fanout.NewRunID).
	NewRunID func() (string, error)
	// CollectBackoff is the wait before a failed collect is tried again
	// (default fanout.TransferBackoff).
	CollectBackoff time.Duration
	// Live, if not nil, is kept up to date with what the clones are doing.
	Live *fanout.Live
}

func (d *forkDeps) fillDefaults() {
	if d.Out == nil {
		d.Out = io.Discard
	}
	if d.ErrOut == nil {
		d.ErrOut = io.Discard
	}
	if d.Pause == nil {
		d.Pause = func(ctx context.Context, b *types.Box) (*types.Box, error) {
			return pauseLocalBox(ctx, b, d.Store, d.Lifecycle)
		}
	}
	if d.Remove == nil {
		d.Remove = func(ctx context.Context, b *types.Box, errOut io.Writer) error {
			return removeLocalBox(ctx, b, d.Store, d.Lifecycle, false, errOut)
		}
	}
	if d.NewRunID == nil {
		d.NewRunID = fanout.NewRunID
	}
	if d.AfterTimeout <= 0 {
		d.AfterTimeout = forkAfterTimeout
	}
}

// forkClone tracks one clone through create, command, collect, and --after.
// Create and --after state lives in the embedded fanout.Member.
type forkClone struct {
	*fanout.Member

	Workdir      string
	BaseCommit   string
	ExitCode     *int
	CommandError string
	DurationMS   int64
	Patch        string
	PatchStat    string
	CollectNote  string
	CollectError string

	ran bool
}

// MarshalJSON keeps the clone's JSON fields in the order fork has always
// printed them.
func (c *forkClone) MarshalJSON() ([]byte, error) {
	now := time.Now()
	return json.Marshal(struct {
		Index        int     `json:"index"`
		Name         string  `json:"name"`
		SandboxID    string  `json:"sandbox_id,omitempty"`
		Status       string  `json:"status"`
		CreateError  string  `json:"create_error,omitempty"`
		Workdir      string  `json:"workdir,omitempty"`
		BaseCommit   string  `json:"base_commit,omitempty"`
		ExitCode     *int    `json:"exit_code,omitempty"`
		CommandError string  `json:"command_error,omitempty"`
		DurationMS   int64   `json:"duration_ms,omitempty"`
		Patch        string  `json:"patch,omitempty"`
		PatchStat    string  `json:"patch_stat,omitempty"`
		CollectNote  string  `json:"collect_note,omitempty"`
		CollectError string  `json:"collect_error,omitempty"`
		AfterError   string  `json:"after_error,omitempty"`
		RunningSecs  float64 `json:"running_secs"`
		EstUSD       float64 `json:"est_usd"`

		Unsaved *fanout.Unsaved `json:"unsaved_output,omitempty"`
	}{
		c.Index, c.Name, c.SandboxID, c.Status, c.CreateError, c.Workdir, c.BaseCommit, c.ExitCode,
		c.CommandError, c.DurationMS, c.Patch, c.PatchStat, c.CollectNote, c.CollectError, c.AfterError,
		c.RunningTime(now).Seconds(), c.EstimatedUSD(now),
		c.Unsaved,
	})
}

// forkResult is the summary rendered as a table or JSON.
type forkResult struct {
	RunID             string              `json:"run_id"`
	Source            string              `json:"source"`
	SnapshotImageID   string              `json:"snapshot_image_id"`
	Command           []string            `json:"command,omitempty"`
	After             string              `json:"after"`
	CollectDir        string              `json:"collect_dir,omitempty"`
	Tags              map[string]string   `json:"tags"`
	EstHourlyUSD      float64             `json:"est_hourly_usd"`
	Estimate          fanout.CostEstimate `json:"cost_estimate"`
	BilledCostCommand string              `json:"billed_cost_command"`
	BilledCostNote    string              `json:"billed_cost_note"`
	Interrupted       bool                `json:"interrupted"`
	OK                bool                `json:"ok"`
	Clones            []*forkClone        `json:"clones"`
}

// runFork snapshots opts.Source once, creates opts.Count clones from that
// snapshot, optionally runs opts.Command in all of them, applies --after, and
// renders the summary. It returns a non-nil error unless every create
// succeeded and every command exited 0 (and collection / --after worked).
func runFork(ctx context.Context, deps forkDeps, opts forkOptions) error {
	if err := opts.normalize(); err != nil {
		return err
	}
	deps.fillDefaults()
	st, lc := deps.Store, deps.Lifecycle

	srcName := types.NormalizeBoxName(opts.Source)
	if err := types.ValidateBoxName(srcName); err != nil {
		return err
	}
	src, err := st.GetBox(ctx, srcName)
	if err != nil {
		return fmt.Errorf("source box %q: %w", srcName, err)
	}

	base := src.Name
	if strings.TrimSpace(opts.BaseName) != "" {
		base = types.NormalizeBoxName(opts.BaseName)
		if err := types.ValidateBoxName(base); err != nil {
			return fmt.Errorf("--name: %w", err)
		}
	}
	slots, err := allocateForkNames(ctx, st, base, opts.Count)
	if err != nil {
		return err
	}

	runID, err := deps.NewRunID()
	if err != nil {
		return fmt.Errorf("generate run id: %w", err)
	}
	tags := forkTags(src.Tags, opts.Tags, runID)

	clones := make([]*forkClone, 0, len(slots))
	members := make([]*fanout.Member, 0, len(slots))
	var hourly float64
	for _, slot := range slots {
		create := forkCreateOpts(src, deps.BaseOpts, slot.name)
		create.Tags = tags
		resolved, _, err := core.ResolveCreateOpts(create)
		if err != nil {
			return fmt.Errorf("clone %q: %w", slot.name, err)
		}
		hourly += types.EstimateHourlyRate(&types.Box{Status: types.StatusRunning, Profile: resolved.Profile, GPU: resolved.GPU})
		m := fanout.NewMember(slot.index, slot.name, resolved)
		members = append(members, m)
		clones = append(clones, &forkClone{Member: m})
	}

	console := fanout.NewConsole(deps.Out, deps.ErrOut, opts.JSON)

	names := make([]string, len(clones))
	for i, c := range clones {
		names[i] = c.Name
	}
	mode := "no command"
	if len(opts.Command) > 0 {
		mode = "command: " + strings.Join(opts.Command, " ")
	}
	console.Progressf("Plan: fork %q into %d clone(s) [%s] profile=%s parallel=%d after=%s run=%s (%s); est. ~$%.2f/hr combined while running",
		src.Name, len(clones), strings.Join(names, ", "), clones[0].Opts.Profile, opts.Parallel, opts.After, runID, mode, hourly)
	for _, n := range types.GPUNotes(clones[0].Opts.GPU) {
		console.Progressf("Note: %s.", n)
	}

	imageID, err := forkSourceImage(ctx, st, lc, src, len(clones), console)
	if err != nil {
		return err
	}
	for _, m := range members {
		m.Opts.Image = imageID
	}

	res := &forkResult{
		RunID:             runID,
		Tags:              tags,
		BilledCostCommand: fanout.BilledCostCommand(fanout.TagRun, runID),
		Source:            src.Name,
		SnapshotImageID:   imageID,
		Command:           opts.Command,
		After:             opts.After,
		CollectDir:        opts.CollectDir,
		EstHourlyUSD:      hourly,
		Clones:            clones,
	}

	fleet := &fanout.Fleet{
		Deps: fanout.Deps{
			Store:     st,
			Lifecycle: lc,
			Persist: func(ctx context.Context, box *types.Box, detail string, errOut io.Writer) error {
				return boxops.PersistCreated(ctx, st, lc, box, detail, errOut)
			},
			Pause:        deps.Pause,
			Remove:       deps.Remove,
			AfterTimeout: deps.AfterTimeout,
			Live:         deps.Live,
		},
		Console:      console,
		Members:      members,
		Parallel:     opts.Parallel,
		Noun:         "Clones",
		CreatingNote: "from snapshot " + imageID,
		CreateDetail: func(_ *fanout.Member, box *types.Box) string {
			detail := fmt.Sprintf("forked from %s (snapshot %s) profile=%s runtime=%s sandbox=%s", src.Name, imageID, box.Profile, box.Runtime, box.SandboxID)
			if box.GPU != "" {
				detail += " gpu=" + box.GPU
			}
			return detail
		},
	}
	fleet.Create(ctx, nil)

	if len(opts.Command) > 0 && ctx.Err() == nil {
		runForkCommands(ctx, deps, src, clones, opts, console)
	}
	res.Interrupted = ctx.Err() != nil
	if res.Interrupted {
		keepNote := ""
		if opts.CollectDir != "" && opts.After == forkAfterRm {
			keepNote = " A clone whose command had finished, but whose changes were not copied, is paused instead."
		}
		console.Progressf("Interrupted: stopping and applying --after=%s to created clones...%s", opts.After, keepNote)
	}

	fleet.ApplyAfter(ctx, opts.After)

	problems := forkProblems(res)
	res.OK = len(problems) == 0
	res.Estimate = fanout.EstimateCost(members, time.Now())
	res.BilledCostNote = fanout.BilledCostNote(members)
	fleet.ReportLeftovers(res.Interrupted, opts.After)
	for _, c := range clones {
		if c.Unsaved != nil && c.Status != fanout.StatePaused {
			console.Progressf("[%s] Before removing it, copy its changes: %s", c.Name, c.Unsaved.CopyCommand)
		}
	}

	if opts.JSON {
		if err := printJSON(deps.Out, res); err != nil {
			return err
		}
	} else {
		renderForkSummary(deps.Out, res)
	}

	if len(problems) > 0 {
		return fmt.Errorf("fork finished with %d problem(s): %s", len(problems), strings.Join(problems, "; "))
	}
	return nil
}

// forkTags are the tags of every clone: the source box's own, overridden by
// given, and this fork's run id instead of the one that created the source.
func forkTags(source, given map[string]string, runID string) map[string]string {
	tags := make(map[string]string, len(source)+len(given)+1)
	for _, m := range []map[string]string{source, given} {
		for k, v := range m {
			tags[strings.TrimSpace(k)] = v
		}
	}
	tags[fanout.TagRun] = runID
	return tags
}

type forkSlot struct {
	index int
	name  string
}

// allocateForkNames returns the first n free <base>-f<i> names (i from 1),
// skipping names that already exist in the store. Every name must be a valid
// box name; nothing is created if one is not.
func allocateForkNames(ctx context.Context, st types.Store, base string, n int) ([]forkSlot, error) {
	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list boxes: %w", err)
	}
	existing := make(map[string]struct{}, len(boxes))
	for _, b := range boxes {
		if b != nil {
			existing[b.Name] = struct{}{}
		}
	}
	slots := make([]forkSlot, 0, n)
	for i := 1; len(slots) < n; i++ {
		name := fmt.Sprintf("%s-f%d", base, i)
		if _, taken := existing[name]; taken {
			continue
		}
		if err := types.ValidateBoxName(name); err != nil {
			return nil, fmt.Errorf("clone name %q is not a valid box name (at most 63 characters; pass a shorter --name): %w", name, err)
		}
		slots = append(slots, forkSlot{index: i, name: name})
	}
	return slots, nil
}

// forkCreateOpts builds a clone's CreateOpts: everything that defines the
// machine is inherited from src, while the auth token is left empty so
// ResolveCreateOpts generates a fresh one per clone. The repository is already
// in the snapshot, so it is kept as metadata only (SkipRepoClone).
func forkCreateOpts(src *types.Box, base types.CreateOpts, name string) types.CreateOpts {
	return types.CreateOpts{
		Name:             name,
		Profile:          src.Profile,
		Runtime:          src.Runtime,
		GPU:              src.GPU,
		IdleSecs:         src.IdleSecs,
		SessionSecs:      src.SessionSecs,
		EncryptedPort:    forkPrimaryPort(src),
		ExtraPorts:       append([]int(nil), src.ExtraPorts...),
		Services:         append([]string(nil), src.Services...),
		Secrets:          append([]string(nil), src.Secrets...),
		Volumes:          append([]types.VolumeMount(nil), src.Volumes...),
		RepoURL:          src.RepoURL,
		SkipRepoClone:    true,
		SSHPubKey:        base.SSHPubKey,
		AppName:          base.AppName,
		InitScript:       base.InitScript,
		DockerLazyScript: base.DockerLazyScript,
	}
}

// forkPrimaryPort is the primary port a clone of src gets. Older versions gave
// every box port 3773, whether or not anything used it. The auth proxy behind it
// only runs with the t3 service, so a clone without that service would get a
// tunnel that nobody asked for and that no token protects.
func forkPrimaryPort(src *types.Box) int {
	if !src.HasService("t3") {
		return 0
	}
	return src.EncryptedPort
}

// forkSourceImage takes the single snapshot every clone starts from, using
// the same rules as `up --from <box>`: a paused/stopped box with a stored
// snapshot image is reused without waking it, otherwise a live snapshot is taken.
func forkSourceImage(ctx context.Context, st types.Store, lc types.LifecycleClient, src *types.Box, clones int, console *fanout.Console) (string, error) {
	if imageID := storedSnapshotImage(src); imageID != "" {
		console.Progressf("Using stored snapshot %s of %s box %q (not waking it).", imageID, src.Status, src.Name)
		return imageID, nil
	}
	console.Progressf("Snapshotting source box %q...", src.Name)
	imageID, err := boxops.SnapshotSource(ctx, lc, src)
	if err != nil {
		_ = st.LogEvent(ctx, src.Name, types.EventError, fmt.Sprintf("fork snapshot failed: %v", err))
		return "", err
	}
	if w := boxops.SourceWarning(ctx, st, src.Name, imageID); w != "" {
		console.Progressf("Warning: %s.", w)
	}
	_ = st.LogEvent(ctx, src.Name, types.EventSnapshot, fmt.Sprintf("image=%s fork clones=%d", imageID, clones))
	return imageID, nil
}

// forkProblems lists everything that makes the fork exit non-zero.
func forkProblems(res *forkResult) []string {
	var problems []string
	if res.Interrupted {
		problems = append(problems, "interrupted")
	}
	for _, c := range res.Clones {
		switch {
		case c.CreateError != "":
			problems = append(problems, fmt.Sprintf("%s: create failed (%s)", c.Name, c.CreateError))
			continue
		case c.CommandError != "":
			problems = append(problems, fmt.Sprintf("%s: %s", c.Name, c.CommandError))
		case c.ExitCode != nil && *c.ExitCode != 0:
			problems = append(problems, fmt.Sprintf("%s: exit %d", c.Name, *c.ExitCode))
		}
		if c.CollectError != "" {
			problems = append(problems, fmt.Sprintf("%s: collect failed (%s)", c.Name, c.CollectError))
		}
		if c.Unsaved != nil {
			problems = append(problems, c.Unsaved.Problem(c.Member))
		}
		if c.AfterError != "" && c.Unsaved != nil {
			problems = append(problems, fmt.Sprintf("%s: pausing it failed (%s)", c.Name, c.AfterError))
		} else if c.AfterError != "" {
			problems = append(problems, fmt.Sprintf("%s: --after %s failed (%s)", c.Name, res.After, c.AfterError))
		}
	}
	return problems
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
	case c.CommandError == forkErrInterrupted:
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
	if !c.ran {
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
