package batch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// continuation is what a run takes over from the one that it continues.
type continuation struct {
	parent *types.RunRecord
	// With items: those that are finished, and the logs they have in parent.LogDir.
	doneItems map[int]*fanout.Item
	itemLogs  map[int]string
	// Without items: the sandboxes that succeeded, and the indexes of the others.
	doneSandboxes []*Sandbox
	indexes       []int
	total         int
	// lostOutput counts what is only done again because its output is gone.
	lostOutput int
}

func (c *continuation) done() int { return len(c.doneItems) + len(c.doneSandboxes) }
func (c *continuation) left() int { return c.total - c.done() }

// what counts the items or sandboxes of the run.
func (c *continuation) what(n int) string {
	if c.parent.Mode == ModeItems {
		return fanout.Plural(n, "item", "items")
	}
	return fanout.Plural(n, "sandbox", "sandboxes")
}

// lockRun claims a run for this process; see core.LockRun.
func lockRun(lockDir, id string) (func(), error) {
	release, err := core.LockRun(lockDir, id)
	if errors.Is(err, core.ErrRunLocked) {
		return nil, fmt.Errorf("run %s is still running (or already being resumed) in another process", id)
	}
	if err != nil {
		return nil, fmt.Errorf("lock run %s: %w", id, err)
	}
	return release, nil
}

// loadContinuation claims the run called id and finds out what is left to do. The
// claim lasts until release, which is not nil if err is.
func loadContinuation(ctx context.Context, deps Deps, id string) (c *continuation, release func(), err error) {
	st, ok := deps.Store.(types.RunStore)
	if !ok || deps.LockDir == "" {
		return nil, nil, errors.New("--resume needs a run history and a directory for locks")
	}
	get := func() (*types.RunRecord, error) {
		run, err := st.GetRun(ctx, id)
		if errors.Is(err, types.ErrRunNotFound) {
			err = fmt.Errorf("%w (see `modalbox run ls`)", err)
		}
		return run, err
	}
	if _, err := get(); err != nil {
		return nil, nil, err // without a lock file for something that is no run
	}
	unlock, err := lockRun(deps.LockDir, id)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	// Again, because whoever had the lock may only just have finished.
	parent, err := get()
	if err != nil {
		return nil, nil, err
	}
	if parent.Spec == nil {
		return nil, nil, fmt.Errorf("the record of run %s is incomplete: it does not say what the run was asked to do, so it cannot be resumed", id)
	}
	if err := checkNotContinued(ctx, st, id); err != nil {
		return nil, nil, err
	}
	c = &continuation{parent: parent}
	switch parent.Spec.Mode {
	case ModeItems:
		err = c.loadItems(ctx, st)
	case ModePerSandbox:
		err = c.loadSandboxes()
	default:
		err = fmt.Errorf("the record of run %s is incomplete: unknown mode %q", id, parent.Spec.Mode)
	}
	if err != nil {
		return nil, nil, err
	}
	return c, unlock, nil
}

// checkNotContinued fails if a later run has continued the one called id. That one
// has all results of both, and going back would do its work again and replace its
// output. The lock on id must be held, so that no such run is active.
func checkNotContinued(ctx context.Context, st types.RunStore, id string) error {
	runs, err := st.ListRuns(ctx, 0)
	if err != nil {
		return err
	}
	last := id
	for i := len(runs) - 1; i >= 0; i-- { // oldest first
		r := runs[i]
		// One that was killed without items has no results to go on from.
		if r.ParentRunID == last && r.ID != id && (r.Mode == ModeItems || !r.FinishedAt.IsZero()) {
			last = r.ID
		}
	}
	if last != id {
		return fmt.Errorf("run %s was already continued by run %s, which has the results of both; use --resume %s", id, last, last)
	}
	return nil
}

// collected reports whether the output of successful work is where it was copied
// to, if it was to be copied at all.
func (c *continuation) collected(output, note string) bool {
	switch {
	case c.parent.Spec.CollectDir == "":
		return true
	case output == "":
		return note != "" // there was none
	}
	_, err := os.Stat(output)
	if err != nil {
		c.lostOutput++
	}
	return err == nil
}

func (c *continuation) loadItems(ctx context.Context, st types.RunStore) error {
	spec := c.parent.Spec
	if len(spec.Items) == 0 {
		return fmt.Errorf("the record of run %s is incomplete: it has no items", c.parent.ID)
	}
	records, err := st.ListRunItems(ctx, c.parent.ID)
	if err != nil {
		return err
	}
	c.total = len(spec.Items)
	c.doneItems, c.itemLogs = map[int]*fanout.Item{}, map[int]string{}
	for _, rec := range records {
		if rec.Index < 0 || rec.Index >= c.total || rec.Value != spec.Items[rec.Index] ||
			rec.Status != fanout.ItemDone || rec.CollectError != "" || !c.collected(rec.Output, rec.CollectNote) {
			continue
		}
		it := &fanout.Item{Index: rec.Index, Value: rec.Value, Status: rec.Status, Output: rec.Output, CollectNote: rec.CollectNote}
		if rec.AttemptsJSON != "" {
			if err := json.Unmarshal([]byte(rec.AttemptsJSON), &it.Attempts); err != nil {
				return fmt.Errorf("decode the attempts of item #%d of run %s: %w", rec.Index, c.parent.ID, err)
			}
		}
		c.doneItems[rec.Index], c.itemLogs[rec.Index] = it, rec.LogFile
	}
	return nil
}

func (c *continuation) loadSandboxes() error {
	parent := c.parent
	if parent.ResultJSON == "" {
		hint := fmt.Sprintf("look at `modalbox run show %s` and start the missing part as a new run", parent.ID)
		if parent.ParentRunID != "" {
			hint += fmt.Sprintf(", or go back to the run that it continued with --resume %s", parent.ParentRunID)
		}
		return fmt.Errorf("run %s was killed before it could save how its sandboxes ended, so there is no telling which of them succeeded, and it cannot be resumed; %s", parent.ID, hint)
	}
	var res Result
	if err := json.Unmarshal([]byte(parent.ResultJSON), &res); err != nil {
		return fmt.Errorf("decode the result of run %s: %w", parent.ID, err)
	}
	if c.total = parent.Spec.Count; c.total < 1 {
		return fmt.Errorf("the record of run %s is incomplete: it has no sandboxes", parent.ID)
	}
	// A sandbox that was lost and the ones that replaced it have the same index. At
	// most one of them has succeeded.
	done := map[int]*Sandbox{}
	for _, s := range res.Sandboxes {
		if s == nil || s.Index < 0 || s.Index >= c.total ||
			s.CreateError != "" || s.PrepareError != "" || s.CommandError != "" || s.ExitCode == nil || *s.ExitCode != 0 || s.CollectError != "" {
			continue
		}
		s.Output = c.local(s.Output)
		if !c.collected(s.Output, s.CollectNote) {
			continue
		}
		if s.FromRun == "" {
			s.FromRun = parent.ID
		}
		done[s.Index] = s
	}
	for i := range c.total {
		if s := done[i]; s != nil {
			c.doneSandboxes = append(c.doneSandboxes, s)
		} else {
			c.indexes = append(c.indexes, i)
		}
	}
	return nil
}

// local is the path p as the parent run meant it, wherever modalbox is started now.
func (c *continuation) local(p string) string {
	if p == "" || filepath.IsAbs(p) || c.parent.Spec.LocalDir == "" {
		return p
	}
	return filepath.Join(c.parent.Spec.LocalDir, p)
}

// options are those of the parent run, with what the user set in over.
func (c *continuation) options(over Options) (Options, error) {
	spec := c.parent.Spec
	o := Options{
		RunID:      over.RunID,
		Resume:     over.Resume,
		JSON:       over.JSON,
		Count:      spec.Count,
		BaseName:   firstNonEmpty(over.BaseName, spec.BaseName),
		Recipe:     spec.Recipe,
		SkipSetup:  spec.SkipSetup,
		From:       spec.From,
		Profile:    spec.Profile,
		GPU:        spec.GPU,
		Idle:       firstNonEmpty(over.Idle, spec.Idle),
		Secrets:    spec.Secrets,
		EnvFile:    c.local(spec.EnvFile),
		Ports:      spec.Ports,
		Tags:       spec.Tags,
		Parallel:   spec.Parallel,
		Retries:    spec.Retries,
		CollectDir: c.local(spec.CollectBaseDir),
		OutputPath: spec.OutputPath,
		Workdir:    spec.Workdir,
		After:      firstNonEmpty(over.After, spec.After),
		Timeout:    time.Duration(spec.TimeoutSecs) * time.Second,
		MaxRuntime: time.Duration(spec.MaxRuntimeSecs) * time.Second,
		Command:    spec.Command,

		cont:         c,
		batchCommand: spec.BatchCommand,
	}
	if len(spec.Command) == 0 {
		return o, fmt.Errorf("the record of run %s is incomplete: it has no command", c.parent.ID)
	}
	if o.Recipe != "" && !recipe.IsBuiltinRef(o.Recipe) {
		o.Recipe = c.local(o.Recipe)
	}
	if spec.Image != "" {
		// What From and the recipe's setup had led to. It can have changed since,
		// and the results of one run should not come from two environments.
		o.Image, o.From, o.SkipSetup = spec.Image, "", spec.Recipe != ""
	}
	if spec.CollectDir == "" {
		o.CollectDir = ""
	} else if o.CollectDir == "" {
		o.CollectDir = filepath.Dir(spec.CollectDir)
	}
	for _, v := range spec.Volumes {
		o.Volumes = append(o.Volumes, v.Name+":"+v.MountPath)
	}
	for _, in := range spec.Inputs {
		o.InputFiles = append(o.InputFiles, Input{Local: c.local(in.Local), Remote: in.Remote})
	}

	if spec.Mode == ModeItems {
		o.Count = min(spec.Count, c.left())
	}
	if over.Count != 0 {
		if spec.Mode == ModePerSandbox && over.Count != spec.Count {
			return o, invalid("-n cannot be changed when run %s is resumed: its %d sandboxes divided the work by MODALBOX_RUN_COUNT", c.parent.ID, spec.Count)
		}
		o.Count = over.Count
	}
	if gpu := strings.TrimSpace(over.GPU); gpu != "" {
		o.GPU, o.Profile = gpu, string(types.ProfileGPU)
	}
	if over.Parallel != 0 {
		o.Parallel = over.Parallel
	}
	if over.Retries != 0 || over.NoRetries {
		o.Retries = over.Retries
	}
	if over.Timeout != 0 || over.NoTimeout {
		o.Timeout = over.Timeout
	}
	if over.MaxRuntime != 0 {
		o.MaxRuntime = over.MaxRuntime
	}
	return o, nil
}

// nothingLeft is the result if there is nothing to run.
func (c *continuation) nothingLeft() *Result {
	p, spec := c.parent, c.parent.Spec
	res := &Result{
		ParentRunID:    p.ID,
		Skipped:        c.done(),
		Mode:           spec.Mode,
		Command:        spec.Command,
		Recipe:         p.Recipe,
		From:           spec.From,
		Image:          spec.Image,
		Profile:        spec.Profile,
		GPU:            spec.GPU,
		After:          spec.After,
		MaxRuntimeSecs: spec.MaxRuntimeSecs,
		TimeoutSecs:    spec.TimeoutSecs,
		Retries:        spec.Retries,
		OutputPath:     spec.OutputPath,
		CollectDir:     spec.CollectDir,
		Tags:           map[string]string{},
		Estimate:       fanout.EstimateCost(nil, time.Now()),
		OK:             true,
		Sandboxes:      append([]*Sandbox{}, c.doneSandboxes...),
	}
	for i := range c.total {
		if it := c.doneItems[i]; it != nil {
			res.Items = append(res.Items, it)
		}
	}
	return res
}

// adoptLogs makes the saved output of what is done already part of this run's
// logs, and returns that of the items.
func (c *continuation) adoptLogs(logs *runLogs) map[int]string {
	for _, s := range c.doneSandboxes {
		logs.adopt(c.parent.LogDir, SandboxLogFile(s.Name))
	}
	items := map[int]string{}
	for i, rel := range c.itemLogs {
		if logs.adopt(c.parent.LogDir, rel) {
			items[i] = rel
		}
	}
	return items
}

// withDone returns the sandboxes of this run and those that had succeeded before,
// by index.
func (c *continuation) withDone(own []*Sandbox) []*Sandbox {
	all := slices.Concat(c.doneSandboxes, own)
	slices.SortStableFunc(all, func(a, b *Sandbox) int { return a.Index - b.Index })
	return all
}

// report says what is taken over, and which sandboxes the parent run left behind.
func (c *continuation) report(ctx context.Context, st types.Store, console *fanout.Console) {
	console.Progressf("Continuing run %s: %d of %s already complete, %d to run.", c.parent.ID, c.done(), c.what(c.total), c.left())
	if c.lostOutput > 0 {
		console.Progressf("Note: %s had succeeded, but the collected output is not there any more, so this is run again.", c.what(c.lostOutput))
	}
	var left []string
	for _, name := range PossibleSandboxNames(c.parent) {
		if box, err := st.GetBox(ctx, name); err == nil {
			left = append(left, fmt.Sprintf("%s (%s)", name, box.Status))
		}
	}
	if len(left) > 0 {
		console.Progressf("Note: run %s left %s: %s. They are not used again. See `modalbox run show %s` for output that only they have, and remove them with `modalbox rm`.",
			c.parent.ID, fanout.Plural(len(left), "sandbox", "sandboxes"), strings.Join(left, ", "), c.parent.ID)
	}
}
