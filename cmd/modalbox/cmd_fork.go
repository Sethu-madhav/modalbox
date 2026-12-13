package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/core"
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
	forkAfterTimeout = 5 * time.Minute
)

// --after actions.
const (
	forkAfterPause = "pause"
	forkAfterKeep  = "keep"
	forkAfterRm    = "rm"
)

// Final per-clone states reported in the summary.
const (
	forkStateRunning     = "running"
	forkStatePaused      = "paused"
	forkStateRemoved     = "removed"
	forkStateCreateFail  = "create failed"
	forkStateNotCreated  = "not created"
	forkStatePauseFailed = "pause failed"
	forkStateRmFailed    = "rm failed"
)

func newForkCmd() *cobra.Command {
	var opts forkOptions

	cmd := &cobra.Command{
		Use:   "fork <box> [-n N] [--name BASE] [--parallel P] [--collect DIR] [--after pause|keep|rm] [--timeout DUR] [--json] [-- command args...]",
		Short: "Snapshot a box once and fan out N clones, optionally running a command in each",
		Long: "Takes one filesystem snapshot of <box>, creates N clones from it in parallel (named <base>-f1, <base>-f2, ...), " +
			"optionally runs the same command in every clone at the same time (as user dev, in the cloned repo directory), " +
			"collects what each clone changed as a git patch with --collect, and then pauses (default with a command), keeps, " +
			"or removes the clones.",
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
			defer st.Close()

			pubKey, _, err := ensureOrReadPublicKey(cfg)
			if err != nil {
				return fmt.Errorf("resolve SSH public key: %w", err)
			}

			lifecycle, err := newLifecycleClient(cfg, st)
			if err != nil {
				return err
			}
			defer lifecycle.Close()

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
			}
			return runFork(ctx, deps, opts)
		},
	}

	cmd.Flags().IntVarP(&opts.Count, "count", "n", forkDefaultCount, fmt.Sprintf("Number of clones to create (1-%d)", forkMaxCount))
	cmd.Flags().StringVar(&opts.BaseName, "name", "", "Base name for clones (<base>-f<i>; defaults to the source box name)")
	cmd.Flags().IntVar(&opts.Parallel, "parallel", forkDefaultParallel, "Maximum concurrent clone creates")
	cmd.Flags().StringVar(&opts.CollectDir, "collect", "", "Write each clone's changes as DIR/<clone>.patch (requires a command)")
	cmd.Flags().StringVar(&opts.After, "after", "", "What to do with clones afterwards: pause, keep, or rm (default: pause with a command, keep without)")
	cmd.Flags().DurationVar(&opts.Timeout, "timeout", 0, "Per-clone time limit for the command (e.g. 30m; default: none)")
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
	if o.Timeout < 0 {
		return fmt.Errorf("%w: --timeout must not be negative", types.ErrInvalidConfig)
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
	if d.AfterTimeout <= 0 {
		d.AfterTimeout = forkAfterTimeout
	}
}

// forkClone tracks one clone through create, command, collect, and --after.
type forkClone struct {
	Index        int    `json:"index"`
	Name         string `json:"name"`
	SandboxID    string `json:"sandbox_id,omitempty"`
	Status       string `json:"status"`
	CreateError  string `json:"create_error,omitempty"`
	Workdir      string `json:"workdir,omitempty"`
	BaseCommit   string `json:"base_commit,omitempty"`
	ExitCode     *int   `json:"exit_code,omitempty"`
	CommandError string `json:"command_error,omitempty"`
	DurationMS   int64  `json:"duration_ms,omitempty"`
	Patch        string `json:"patch,omitempty"`
	PatchStat    string `json:"patch_stat,omitempty"`
	CollectNote  string `json:"collect_note,omitempty"`
	CollectError string `json:"collect_error,omitempty"`
	AfterError   string `json:"after_error,omitempty"`

	opts             types.CreateOpts
	box              *types.Box
	ran              bool
	interruptedEarly bool
}

func (c *forkClone) created() bool { return c.box != nil }

// forkResult is the summary rendered as a table or JSON.
type forkResult struct {
	Source          string       `json:"source"`
	SnapshotImageID string       `json:"snapshot_image_id"`
	Command         []string     `json:"command,omitempty"`
	After           string       `json:"after"`
	CollectDir      string       `json:"collect_dir,omitempty"`
	EstHourlyUSD    float64      `json:"est_hourly_usd"`
	Interrupted     bool         `json:"interrupted"`
	OK              bool         `json:"ok"`
	Clones          []*forkClone `json:"clones"`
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

	clones := make([]*forkClone, 0, len(slots))
	var hourly float64
	for _, slot := range slots {
		resolved, _, err := core.ResolveCreateOpts(forkCreateOpts(src, deps.BaseOpts, slot.name))
		if err != nil {
			return fmt.Errorf("clone %q: %w", slot.name, err)
		}
		hourly += types.EstimateHourlyRate(&types.Box{Status: types.StatusRunning, Profile: resolved.Profile, GPU: resolved.GPU})
		clones = append(clones, &forkClone{Index: slot.index, Name: slot.name, Status: forkStateNotCreated, opts: resolved})
	}

	console := &forkConsole{out: deps.Out, errOut: deps.ErrOut}
	console.live = console.out
	if opts.JSON {
		console.live = console.errOut
	}

	names := make([]string, len(clones))
	for i, c := range clones {
		names[i] = c.Name
	}
	mode := "no command"
	if len(opts.Command) > 0 {
		mode = "command: " + strings.Join(opts.Command, " ")
	}
	console.progressf("Plan: fork %q into %d clone(s) [%s] profile=%s parallel=%d after=%s (%s); est. ~$%.2f/hr combined while running",
		src.Name, len(clones), strings.Join(names, ", "), clones[0].opts.Profile, opts.Parallel, opts.After, mode, hourly)

	imageID, err := forkSourceImage(ctx, st, lc, src, len(clones), console)
	if err != nil {
		return err
	}

	res := &forkResult{
		Source:          src.Name,
		SnapshotImageID: imageID,
		Command:         opts.Command,
		After:           opts.After,
		CollectDir:      opts.CollectDir,
		EstHourlyUSD:    hourly,
		Clones:          clones,
	}

	createForkClones(ctx, deps, src, imageID, clones, opts.Parallel, console)

	if len(opts.Command) > 0 && ctx.Err() == nil {
		runForkCommands(ctx, deps, src, clones, opts, console)
	}
	res.Interrupted = ctx.Err() != nil
	if res.Interrupted {
		console.progressf("Interrupted: stopping and applying --after=%s to created clones...", opts.After)
	}

	applyForkAfter(ctx, deps, clones, opts.After, opts.Parallel, console)

	problems := forkProblems(res)
	res.OK = len(problems) == 0
	reportForkLeftovers(res, console)

	if opts.JSON {
		enc := json.NewEncoder(deps.Out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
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
		EncryptedPort:    src.EncryptedPort,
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

// forkSourceImage takes the single snapshot every clone starts from, using
// the same rules as `up --from <box>`: a paused/stopped box with a stored
// snapshot image is reused without waking it, otherwise a live snapshot is taken.
func forkSourceImage(ctx context.Context, st types.Store, lc types.LifecycleClient, src *types.Box, clones int, console *forkConsole) (string, error) {
	if imageID := storedSnapshotImage(src); imageID != "" {
		console.progressf("Using stored snapshot %s of %s box %q (not waking it).", imageID, src.Status, src.Name)
		return imageID, nil
	}
	console.progressf("Snapshotting source box %q...", src.Name)
	imageID, err := snapshotSourceBox(ctx, lc, src)
	if err != nil {
		_ = st.LogEvent(ctx, src.Name, types.EventError, fmt.Sprintf("fork snapshot failed: %v", err))
		if errors.Is(err, types.ErrSandboxPaused) {
			return "", fmt.Errorf("%w (run `modalbox wake %s` first, then fork again)", err, src.Name)
		}
		return "", err
	}
	_ = st.LogEvent(ctx, src.Name, types.EventSnapshot, fmt.Sprintf("image=%s fork clones=%d", imageID, clones))
	return imageID, nil
}

// createForkClones creates every clone from imageID with at most parallel
// creates in flight, persisting each success. Failures are recorded per clone.
func createForkClones(ctx context.Context, deps forkDeps, src *types.Box, imageID string, clones []*forkClone, parallel int, console *forkConsole) {
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for _, c := range clones {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				c.CreateError = "not started: interrupted"
				return
			}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				c.CreateError = "not started: interrupted"
				return
			}
			createForkClone(ctx, deps, src, imageID, c, console)
		})
	}
	wg.Wait()
}

func createForkClone(ctx context.Context, deps forkDeps, src *types.Box, imageID string, c *forkClone, console *forkConsole) {
	opts := c.opts
	opts.Image = imageID
	console.progressf("[%s] creating from snapshot %s...", c.Name, imageID)

	box, err := deps.Lifecycle.Create(ctx, opts)
	if err == nil && box == nil {
		err = errors.New("create returned no box")
	}
	if err != nil {
		c.Status = forkStateCreateFail
		c.CreateError = err.Error()
		c.interruptedEarly = ctx.Err() != nil
		console.progressf("[%s] create failed: %v", c.Name, err)
		return
	}
	if box.RepoURL == "" {
		box.RepoURL = opts.RepoURL
	}

	detail := fmt.Sprintf("forked from %s (snapshot %s) profile=%s runtime=%s sandbox=%s", src.Name, imageID, box.Profile, box.Runtime, box.SandboxID)
	if box.GPU != "" {
		detail += " gpu=" + box.GPU
	}
	// Persist even if the user interrupts right now, so the clone is tracked
	// and --after can still park it.
	if err := persistCreatedBox(context.WithoutCancel(ctx), deps.Store, deps.Lifecycle, box, detail, console.errWriter()); err != nil {
		c.Status = forkStateCreateFail
		c.SandboxID = box.SandboxID
		c.CreateError = err.Error()
		console.progressf("[%s] %v (sandbox %s terminated)", c.Name, err, box.SandboxID)
		return
	}
	c.box = box
	c.SandboxID = box.SandboxID
	c.Status = forkStateRunning
	console.progressf("[%s] created (sandbox %s)", c.Name, box.SandboxID)
}

// applyForkAfter pauses, keeps, or removes every created clone. It uses a
// context detached from ctx (bounded by deps.AfterTimeout) so Ctrl-C during
// the run still parks the clones instead of leaving them billing.
func applyForkAfter(ctx context.Context, deps forkDeps, clones []*forkClone, after string, parallel int, console *forkConsole) {
	if after == forkAfterKeep {
		return
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deps.AfterTimeout)
	defer cancel()

	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for _, c := range clones {
		if !c.created() {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			switch after {
			case forkAfterPause:
				updated, err := deps.Pause(actx, c.box)
				if err != nil {
					c.Status = forkStatePauseFailed
					c.AfterError = err.Error()
					console.progressf("[%s] pause failed: %v", c.Name, err)
					return
				}
				if updated != nil {
					c.box = updated
					if updated.SandboxID != "" {
						c.SandboxID = updated.SandboxID
					}
				}
				c.Status = forkStatePaused
				console.progressf("[%s] paused ($0/hr)", c.Name)
			case forkAfterRm:
				if err := deps.Remove(actx, c.box, console.errWriter()); err != nil {
					c.Status = forkStateRmFailed
					c.AfterError = err.Error()
					console.progressf("[%s] rm failed: %v", c.Name, err)
					return
				}
				c.Status = forkStateRemoved
				console.progressf("[%s] removed", c.Name)
			}
		})
	}
	wg.Wait()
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
		if c.AfterError != "" {
			problems = append(problems, fmt.Sprintf("%s: --after %s failed (%s)", c.Name, res.After, c.AfterError))
		}
	}
	return problems
}

// reportForkLeftovers warns about clones that may still be billing after an
// interrupt or a failed --after action, with the command that removes them.
func reportForkLeftovers(res *forkResult, console *forkConsole) {
	var running, orphaned []string
	for _, c := range res.Clones {
		switch c.Status {
		case forkStatePauseFailed, forkStateRmFailed:
			running = append(running, c.Name)
		case forkStateRunning:
			if res.Interrupted {
				running = append(running, c.Name)
			}
		}
		if res.Interrupted && c.interruptedEarly {
			orphaned = append(orphaned, c.Name)
		}
	}
	if len(running) > 0 {
		console.progressf("Clones that may still be running (and billing): %s", strings.Join(running, ", "))
		console.progressf("Remove them with:")
		for _, name := range running {
			console.progressf("  modalbox rm --force %s", name)
		}
	}
	if len(orphaned) > 0 {
		console.progressf("Creates interrupted mid-flight for %s; if a sandbox was created remotely it has no local record, so check the Modal dashboard.", strings.Join(orphaned, ", "))
	}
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
	d := time.Duration(c.DurationMS) * time.Millisecond
	if d < time.Second {
		return d.String()
	}
	if d < time.Minute {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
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
