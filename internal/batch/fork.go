package batch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// ForkMaxCount caps clones per fork: every clone is a separately billed sandbox.
	ForkMaxCount        = MaxCount
	ForkDefaultCount    = 2
	ForkDefaultParallel = DefaultParallel
)

// forkPrepareScript picks the working directory ($1 if it is a directory,
// else $2) and, if it is inside a git work tree, records the base commit (the
// empty tree for a repository without commits). When $3 is "tree" it also
// records the work tree exactly as it is right now, uncommitted and untracked
// files included, as a tree object, so a later collect can diff against the
// state the command started from rather than against HEAD. That step stages
// into a throwaway index and is best effort: without a tree line the caller
// falls back to the base commit. The last line, done=1, shows that no line got
// lost on the way.
const forkPrepareScript = `d="$2"
if [ -n "$1" ] && [ -d "$1" ]; then d="$1"; fi
printf 'workdir=%s\n' "$d"
if git -C "$d" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  if ! base="$(git -C "$d" rev-parse --verify --quiet 'HEAD^{commit}' 2>/dev/null)"; then
    base="$(git -C "$d" hash-object -t tree /dev/null)"
  fi
  printf 'base=%s\n' "$base"
  if [ "${3:-}" = "tree" ] && cd -- "$d"; then
    real_index="$(git rev-parse --git-path index)"
    if tmp_index="$(mktemp "${TMPDIR:-/tmp}/modalbox-fork-index.XXXXXX")"; then
      trap 'rm -f "$tmp_index"' EXIT
      if [ -f "$real_index" ]; then cp "$real_index" "$tmp_index"; else rm -f "$tmp_index"; fi
      if tree="$(GIT_INDEX_FILE="$tmp_index" git add -A >/dev/null 2>&1 && GIT_INDEX_FILE="$tmp_index" git write-tree 2>/dev/null)" && [ -n "$tree" ]; then
        printf 'tree=%s\n' "$tree"
      fi
    fi
  fi
fi
echo done=1`

// ForkOptions are the user-facing knobs of `modalbox fork`.
type ForkOptions struct {
	Source     string
	Count      int
	BaseName   string
	Parallel   int
	CollectDir string
	After      string // "" selects the default for the mode (pause with command, keep without).
	Timeout    time.Duration
	JSON       bool
	Command    []string
	// Tags are added to the source box's tags on every clone.
	Tags map[string]string
}

// Normalize validates o and fills defaults without contacting Modal.
func (o *ForkOptions) Normalize() error {
	if o.Count < 1 {
		return invalid("--count must be at least 1 (got %d)", o.Count)
	}
	if o.Count > ForkMaxCount {
		return invalid("--count %d exceeds the maximum of %d clones per fork; every clone is a separately billed Modal sandbox", o.Count, ForkMaxCount)
	}
	if o.Parallel < 1 {
		return invalid("--parallel must be at least 1 (got %d)", o.Parallel)
	}
	if err := fanout.CheckTimeout(o.Timeout); err != nil {
		return err
	}
	for k := range o.Tags {
		if strings.EqualFold(strings.TrimSpace(k), fanout.TagRun) {
			return invalid("tag %q is set by modalbox itself", k)
		}
	}
	hasCommand := len(o.Command) > 0
	if strings.TrimSpace(o.CollectDir) != "" && !hasCommand {
		return invalid("--collect requires a command after `--` (there is nothing to collect from a plain fork)")
	}
	if o.Timeout > 0 && !hasCommand {
		return invalid("--timeout requires a command after `--`")
	}
	o.CollectDir = strings.TrimSpace(o.CollectDir)
	o.After = strings.ToLower(strings.TrimSpace(o.After))
	switch o.After {
	case "":
		if hasCommand {
			o.After = fanout.AfterPause
		} else {
			o.After = fanout.AfterKeep
		}
	case fanout.AfterPause, fanout.AfterKeep, fanout.AfterRm:
	default:
		return invalid("--after must be pause, keep, or rm (got %q)", o.After)
	}
	return nil
}

// ForkClone tracks one clone through create, command, collect, and --after.
// Create and --after state lives in the embedded fanout.Member.
type ForkClone struct {
	*fanout.Member

	Workdir      string
	BaseCommit   string
	ExitCode     *int
	CommandError string
	DurationMS   int64
	// Ran is whether the command was started.
	Ran          bool
	Patch        string
	PatchStat    string
	CollectNote  string
	CollectError string
}

// MarshalJSON keeps the clone's JSON fields in the order fork has always
// printed them.
func (c *ForkClone) MarshalJSON() ([]byte, error) {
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

// ForkResult is what a fork did. Its JSON form is what `modalbox fork --json`
// prints.
type ForkResult struct {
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
	Problems          []string            `json:"problems,omitempty"`
	Clones            []*ForkClone        `json:"clones"`
}

// problems lists everything that makes the fork exit non-zero.
func (res *ForkResult) problems() []string {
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
		problems = appendMemberAfterProblems(problems, c.Member, c.CollectError, res.After)
	}
	return problems
}

// forkRunner holds the state of one fork.
type forkRunner struct {
	deps      Deps
	opts      ForkOptions
	src       *types.Box
	repoDir   string // where src's repository was cloned ("" without one)
	console   *fanout.Console
	fleet     *fanout.Fleet
	collector Collector // nil without CollectDir
}

// Fork snapshots opts.Source once, creates opts.Count clones from that
// snapshot, optionally runs opts.Command in each as soon as it is ready,
// collects git patches into <CollectDir>/<runID>/<clone>.patch when
// CollectDir is set, and applies opts.After to each clone as soon as its work
// ends. A clone whose finished changes could not be copied, or that has no git
// repository to make a patch from, is paused instead of removed.
//
// The error is non-nil unless every create succeeded and every command exited
// 0 (and collection / --after worked). The ForkResult is non-nil whenever the
// fork got as far as creating clones.
func Fork(ctx context.Context, deps Deps, opts ForkOptions) (*ForkResult, error) {
	if err := opts.Normalize(); err != nil {
		return nil, err
	}
	deps.fillDefaults()
	st, lc := deps.Store, deps.Lifecycle

	srcName := types.NormalizeBoxName(opts.Source)
	if err := types.ValidateBoxName(srcName); err != nil {
		return nil, err
	}
	src, err := st.GetBox(ctx, srcName)
	if err != nil {
		return nil, fmt.Errorf("source box %q: %w", srcName, err)
	}

	base := src.Name
	if strings.TrimSpace(opts.BaseName) != "" {
		base = types.NormalizeBoxName(opts.BaseName)
		if err := types.ValidateBoxName(base); err != nil {
			return nil, fmt.Errorf("--name: %w", err)
		}
	}
	names, err := allocateForkNames(ctx, st, base, opts.Count)
	if err != nil {
		return nil, err
	}

	runID, err := deps.NewRunID()
	if err != nil {
		return nil, fmt.Errorf("generate run id: %w", err)
	}
	tags := forkTags(src.Tags, opts.Tags, runID)

	clones := make([]*ForkClone, 0, len(names))
	members := make([]*fanout.Member, 0, len(names))
	var hourly float64
	for i, name := range names {
		create := forkCreateOpts(src, deps.BaseOpts, name)
		create.Tags = tags
		resolved, _, err := core.ResolveCreateOpts(create)
		if err != nil {
			return nil, fmt.Errorf("clone %q: %w", name, err)
		}
		hourly += hourlyRate(resolved)
		// The position in this fork, 1 to Count, which is what the command
		// divides the work by. The number in the name can be higher.
		m := fanout.NewMember(i+1, name, resolved)
		members = append(members, m)
		clones = append(clones, &ForkClone{Member: m})
	}
	first := members[0].Opts

	console := fanout.NewConsole(deps.Out, deps.ErrOut, opts.JSON)

	collectRoot, started := "", false
	var collector Collector
	if opts.CollectDir != "" {
		// Before anything is billed: the patches need a place to go to.
		collectRoot = filepath.Join(opts.CollectDir, runID)
		if err := os.MkdirAll(collectRoot, 0o755); err != nil {
			return nil, fmt.Errorf("create collect directory: %w", err)
		}
		collector = &patchCollector{deps: deps, console: console, collectRoot: collectRoot}
		defer func() {
			if !started {
				_ = os.Remove(collectRoot) // only if empty
			}
		}()
	}

	mode := "no command"
	if len(opts.Command) > 0 {
		mode = "command: " + strings.Join(opts.Command, " ")
	}
	console.Progressf("Plan: fork %q into %d clone(s) [%s] profile=%s parallel=%d after=%s run=%s (%s); est. ~$%.2f/hr combined while running",
		src.Name, len(clones), strings.Join(names, ", "), first.Profile, opts.Parallel, opts.After, runID, mode, hourly)
	for _, n := range types.GPUNotes(first.GPU) {
		console.Progressf("Note: %s.", n)
	}

	imageID, err := forkSourceImage(ctx, st, lc, src, len(clones), console)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		m.Opts.Image = imageID
	}

	started = true
	res := &ForkResult{
		RunID:             runID,
		Tags:              tags,
		BilledCostCommand: fanout.BilledCostCommand(fanout.TagRun, runID),
		Source:            src.Name,
		SnapshotImageID:   imageID,
		Command:           opts.Command,
		After:             opts.After,
		CollectDir:        collectRoot,
		EstHourlyUSD:      hourly,
		Clones:            clones,
	}

	repoDir := ""
	if strings.TrimSpace(src.RepoURL) != "" {
		repoDir = core.RepoCloneDir(src.RepoURL)
	}

	fr := &forkRunner{
		deps:      deps,
		opts:      opts,
		src:       src,
		repoDir:   repoDir,
		console:   console,
		collector: collector,
		fleet: &fanout.Fleet{
			Deps:         deps.fleetDeps(),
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
			InterruptGrace: deps.InterruptGrace,
			OrphanHint:     orphanHint(first.Profile, shortDuration(time.Duration(first.SessionSecs)*time.Second)),
		},
	}

	keepNote := ""
	if opts.CollectDir != "" && opts.After == fanout.AfterRm {
		keepNote = " A clone whose command had finished, but whose changes were not copied, is paused instead."
	}
	stopNotice := context.AfterFunc(ctx, func() {
		console.Progressf("Interrupted: stopping commands, letting in-flight creates finish (up to %s), and applying --after=%s to created clones...%s", deps.InterruptGrace, opts.After, keepNote)
	})
	defer stopNotice()

	byClone := make(map[*fanout.Member]*ForkClone, len(clones))
	for _, c := range clones {
		byClone[c.Member] = c
	}
	fr.fleet.Create(ctx, func(m *fanout.Member) {
		if len(opts.Command) > 0 {
			fr.work(ctx, byClone[m])
		}
		fr.fleet.ApplyAfterOne(ctx, m, opts.After)
	})
	fr.fleet.ApplyAfter(ctx, opts.After)

	res.Interrupted = ctx.Err() != nil
	res.Problems = res.problems()
	res.OK = len(res.Problems) == 0
	res.Estimate = fanout.EstimateCost(members, time.Now())
	res.BilledCostNote = fanout.BilledCostNote(members)
	fr.fleet.ReportLeftovers(res.Interrupted, opts.After)
	reportUnsavedCopyHints(console, members, "changes")

	if !res.OK {
		return res, fmt.Errorf("fork finished with %d problem(s): %s", len(res.Problems), strings.Join(res.Problems, "; "))
	}
	return res, nil
}

// work runs the command in a created clone and collects what it changed.
func (f *forkRunner) work(ctx context.Context, c *ForkClone) {
	if ctx.Err() != nil {
		c.CommandError = fanout.ErrInterrupted
		return
	}
	lc := f.deps.Lifecycle

	pctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	workdir, base, startTree, err := forkPrepare(pctx, lc, c.Box, f.repoDir, f.collector != nil)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			c.CommandError = fanout.ErrInterrupted
		} else {
			c.CommandError = fmt.Sprintf("prepare failed: %v", err)
		}
		f.console.Progressf("[%s] %s", c.Name, c.CommandError)
		return
	}
	c.Workdir = workdir
	if f.collector != nil {
		c.BaseCommit = base
	}

	env := map[string]string{
		"MODALBOX_FORK_INDEX":  strconv.Itoa(c.Index),
		"MODALBOX_FORK_COUNT":  strconv.Itoa(f.opts.Count),
		"MODALBOX_FORK_NAME":   c.Name,
		"MODALBOX_FORK_SOURCE": f.src.Name,
	}
	stdoutW := f.console.LiveWriter(c.Name)
	stderrW := f.console.StderrWriter(c.Name)
	// Until the changes are copied, the clone has the only copy of them.
	hold := func() {
		if f.collector != nil {
			f.deps.Live.Hold(c.Name, fanout.NewUnsaved(c.Name, workdir))
		}
	}

	f.console.Progressf("[%s] running in %s", c.Name, workdir)
	start := time.Now()
	code, started, err := fanout.StreamCommand(ctx, lc, c.Box, core.DevArgv(workdir, f.opts.Command), env, f.opts.Timeout, fanout.Hooks{Exited: hold}, stdoutW, stderrW)
	c.Ran = started
	c.DurationMS = time.Since(start).Milliseconds()
	switch {
	case err == nil:
		c.ExitCode = &code
		f.console.Progressf("[%s] exited %d after %s", c.Name, code, fanout.FormatDuration(time.Duration(c.DurationMS)*time.Millisecond))
	default:
		c.CommandError = err.Error()
		f.console.Progressf("[%s] %s", c.Name, c.CommandError)
	}

	if f.collector == nil || !started || fanout.IsInterrupted(err) {
		return
	}
	hold() // also after a timeout
	if c.BaseCommit == "" {
		f.console.Progressf("[%s] %s is not a git repository; skipping --collect for this clone", c.Name, workdir)
		if f.opts.After == fanout.AfterRm {
			c.CollectError = workdir + " is not a git repository, so there is no patch of the changes"
			f.keepUnsaved(ctx, c)
		} else {
			c.CollectNote = "not a git repository"
		}
		return
	}

	// Diff against the work tree as it was when the command started, so the
	// patch holds only what the command did. Uncommitted changes the source box
	// already had are in that starting tree and therefore left out.
	diffBase := startTree
	if diffBase == "" {
		diffBase = c.BaseCommit
	}
	cr := f.collector.Collect(ctx, c.Member, CollectRequest{
		Label:      c.Name,
		RemotePath: workdir,
		DiffBase:   diffBase,
	})
	c.Patch, c.PatchStat, c.CollectNote, c.CollectError = cr.Path, cr.Stat, cr.Note, cr.Err
	if cr.Unsaved {
		f.keepUnsaved(ctx, c)
	} else {
		f.deps.Live.Release(c.Name)
	}
}

// keepUnsaved records that the clone has the only copy of its changes, because
// of c.CollectError.
func (f *forkRunner) keepUnsaved(ctx context.Context, c *ForkClone) {
	c.Unsaved = fanout.NewUnsaved(c.Name, c.Workdir)
	_ = f.deps.Store.LogEvent(context.WithoutCancel(ctx), c.Name, types.EventError, fmt.Sprintf("changes in %s could not be copied: %s", c.Workdir, c.CollectError))
}

// forkPrepare resolves the clone's working directory and git base commit.
// With snapshotTree it also records the starting work tree (uncommitted and
// untracked files included) and returns its tree ID; tree is "" when that was
// not requested or could not be recorded.
func forkPrepare(ctx context.Context, lc types.LifecycleClient, box *types.Box, repoDir string, snapshotTree bool) (workdir, base, tree string, err error) {
	out := fanout.NewLimitedBuffer(64 * 1024)
	mode := "commit"
	if snapshotTree {
		mode = "tree"
	}
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", forkPrepareScript, "modalbox-fork-prepare", repoDir, core.WorkspaceDir, mode})
	code, stderr, err := fanout.ExecCapture(ctx, lc, box, argv, nil, prepareTimeout, out)
	if err != nil {
		return "", "", "", err
	}
	if code != 0 {
		return "", "", "", fanout.ExitErrorWithStderr(code, stderr)
	}
	complete := false
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "workdir="):
			workdir = strings.TrimPrefix(line, "workdir=")
		case strings.HasPrefix(line, "base="):
			base = strings.TrimSpace(strings.TrimPrefix(line, "base="))
		case strings.HasPrefix(line, "tree="):
			tree = strings.TrimSpace(strings.TrimPrefix(line, "tree="))
		case line == "done=1":
			complete = true
		}
	}
	if !complete {
		return "", "", "", errors.New("the clone's answer is incomplete")
	}
	if workdir == "" {
		return "", "", "", errors.New("could not determine working directory")
	}
	return workdir, base, tree, nil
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

// allocateForkNames returns the first n free <base>-f<i> names (i from 1),
// skipping names that already exist in the store. Every name must be a valid
// box name; nothing is created if one is not.
func allocateForkNames(ctx context.Context, st types.Store, base string, n int) ([]string, error) {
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
	names := make([]string, 0, n)
	for i := 1; len(names) < n; i++ {
		name := fmt.Sprintf("%s-f%d", base, i)
		if _, taken := existing[name]; taken {
			continue
		}
		if err := types.ValidateBoxName(name); err != nil {
			return nil, fmt.Errorf("clone name %q is not a valid box name (at most 63 characters; pass a shorter --name): %w", name, err)
		}
		names = append(names, name)
	}
	return names, nil
}

// forkCreateOpts builds a clone's CreateOpts: everything that defines the
// machine is inherited from src, while the auth token is left empty so
// ResolveCreateOpts generates a fresh one per clone. The repository is already
// in the snapshot, so it is kept as metadata only (SkipRepoClone).
//
// The source's EncryptedPort is not inherited. No flag sets it: a box has 3773
// there because modalbox used to open that port on every box. Ports that
// somebody asked for are in ExtraPorts.
func forkCreateOpts(src *types.Box, base types.CreateOpts, name string) types.CreateOpts {
	return types.CreateOpts{
		Name:             name,
		Profile:          src.Profile,
		Runtime:          src.Runtime,
		GPU:              src.GPU,
		IdleSecs:         src.IdleSecs,
		SessionSecs:      src.SessionSecs,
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
func forkSourceImage(ctx context.Context, st types.Store, lc types.LifecycleClient, src *types.Box, clones int, console *fanout.Console) (string, error) {
	if imageID := boxops.StoredSnapshotImage(src); imageID != "" {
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
