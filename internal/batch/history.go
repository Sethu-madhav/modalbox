package batch

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// historyTimeout limits each write to the run history, which another process can
// block. The sandboxes are billed meanwhile.
const historyTimeout = 10 * time.Second

// history keeps the record of one run up to date while it is going on. It never
// makes the run fail: the user is told once that something could not be saved,
// and finish tries again. A nil *history saves nothing.
type history struct {
	st      types.RunStore
	ctx     context.Context // does not end with Ctrl-C
	console *fanout.Console
	queue   *fanout.Queue // nil without items

	mu     sync.Mutex // held while writing, so that a newer state is never overwritten by an older one
	run    types.RunRecord
	items  []*types.RunItemRecord
	saved  []bool // whether items[i] is stored as it is
	logs   map[int]string
	over   bool
	warned bool
}

// startHistory records a run that is about to create its sandboxes. It returns
// nil if the store keeps no history or the run could not be recorded. logs has the
// saved output of items that were finished before, by index.
func startHistory(ctx context.Context, st types.Store, console *fanout.Console, queue *fanout.Queue, run types.RunRecord, logs map[int]string) *history {
	rs, ok := st.(types.RunStore)
	if !ok {
		return nil
	}
	h := &history{st: rs, ctx: context.WithoutCancel(ctx), console: console, queue: queue, run: run, logs: map[int]string{}}
	maps.Copy(h.logs, logs)
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.write(func(ctx context.Context) error { return rs.CreateRun(ctx, &h.run) }) {
		return nil
	}
	if queue != nil {
		h.items = make([]*types.RunItemRecord, len(queue.Items()))
		h.saved = make([]bool, len(h.items))
		for _, it := range queue.Items() {
			h.putItem(it, "")
		}
	}
	return h
}

func (h *history) write(save func(ctx context.Context) error) bool {
	ctx, cancel := context.WithTimeout(h.ctx, historyTimeout)
	defer cancel()
	err := save(ctx)
	if err != nil && !h.warned {
		h.warned = true
		h.console.Progressf("Warning: the history of this run (`modalbox run show %s`) may be missing or incomplete: %v", h.run.ID, err)
	}
	return err == nil
}

// setItemLog says where the output of an item is saved. It is stored with the next
// saveItem.
func (h *history) setItemLog(index int, rel string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logs[index] = rel
}

// saveItem stores the present state of it. A status other than "" replaces the
// one that the queue knows.
func (h *history) saveItem(it *fanout.Item, status string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.over {
		h.putItem(it, status)
	}
}

func (h *history) putItem(it *fanout.Item, status string) {
	now := h.queue.Snapshot(it)
	if status == "" {
		status = now.Status
	}
	attempts := "[]"
	if len(now.Attempts) > 0 {
		if data, err := json.Marshal(now.Attempts); err == nil {
			attempts = string(data)
		}
	}
	rec := &types.RunItemRecord{
		RunID: h.run.ID, Index: now.Index, Value: now.Value, Status: status, AttemptsJSON: attempts,
		Output: absPath(now.Output), CollectNote: now.CollectNote, CollectError: now.CollectError, LogFile: h.logs[now.Index],
	}
	i := now.Index
	if old := h.items[i]; old != nil && h.saved[i] {
		rec.UpdatedAt = old.UpdatedAt
		if *rec == *old {
			return
		}
	}
	rec.UpdatedAt = time.Now().UTC()
	h.items[i] = rec
	h.saved[i] = h.write(func(ctx context.Context) error { return h.st.UpsertRunItem(ctx, rec) })
}

// interrupted records that the run was told to stop. Ending its sandboxes can
// take long, and the user may not wait for it.
func (h *history) interrupted() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.over {
		return
	}
	h.run.Status, h.run.Interrupted = types.RunStatusInterrupted, true
	h.write(func(ctx context.Context) error { return h.st.UpdateRun(ctx, &h.run) })
}

// finish records the outcome of the run, once nobody works on its items any more.
func (h *history) finish(res *Result) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.over = true
	if h.queue != nil {
		for _, it := range h.queue.Items() {
			h.putItem(it, "")
		}
	}
	run := &h.run
	CountItems(run, h.items)
	run.Status = runStatus(res)
	run.Interrupted, run.OK, run.Problems = res.Interrupted, res.OK, res.Problems
	run.EstUSD = res.Estimate.USD
	run.FinishedAt = time.Now().UTC()
	h.write(func(ctx context.Context) error {
		data, err := json.Marshal(res)
		if err != nil {
			return err
		}
		run.ResultJSON = string(data)
		return h.st.UpdateRun(ctx, run)
	})
}

func runStatus(res *Result) types.RunStatus {
	switch {
	case res.Interrupted:
		return types.RunStatusInterrupted
	case res.OK:
		return types.RunStatusOK
	}
	return types.RunStatusFailed
}

// CountItems sets ItemsDone and ItemsFailed of run from its items. The stored
// counts are those of the end of the run, so a run without FinishedAt needs this.
func CountItems(run *types.RunRecord, items []*types.RunItemRecord) {
	run.ItemsDone, run.ItemsFailed = 0, 0
	for _, it := range items {
		switch {
		case it.CollectError != "" || it.Status == fanout.ItemFailed:
			run.ItemsFailed++
		case it.Status == fanout.ItemDone:
			run.ItemsDone++
		}
	}
}

// record is what is known about the run before its sandboxes are created.
func (r *runner) record(startedAt time.Time) types.RunRecord {
	res := r.res
	spec := r.opts.spec()
	spec.Image, spec.CollectDir = res.Image, absPath(res.CollectDir)
	if c := r.opts.cont; c != nil {
		// Continued from the image that these had led to; see continuation.options.
		spec.From, spec.SkipSetup = c.parent.Spec.From, c.parent.Spec.SkipSetup
		spec.Indexes = c.indexes
	}
	return types.RunRecord{
		ID:             res.RunID,
		ParentRunID:    res.ParentRunID,
		Mode:           res.Mode,
		Status:         types.RunStatusRunning,
		Recipe:         res.Recipe,
		Profile:        res.Profile,
		GPU:            res.GPU,
		From:           res.From,
		Image:          res.Image,
		Command:        res.Command,
		Spec:           spec,
		CollectDir:     spec.CollectDir,
		LogDir:         res.LogDir,
		SandboxesCount: res.Count,
		ItemsTotal:     len(r.opts.items),
		StartedAt:      startedAt.UTC(),
	}
}

// spec is the normalized o in its stored form, without what only the run knows. It
// has what the user asked for: what the recipe adds is not in it.
func (o *Options) spec() *types.RunSpec {
	s := &types.RunSpec{
		Mode:           o.mode(),
		Command:        o.Command,
		BatchCommand:   o.batchCommand,
		Recipe:         o.Recipe,
		SkipSetup:      o.SkipSetup,
		From:           o.From,
		Image:          o.Image,
		Profile:        o.Profile,
		GPU:            o.GPU,
		Idle:           o.Idle,
		Secrets:        o.Secrets,
		EnvFile:        strings.TrimSpace(o.EnvFile), // never o.create.EnvVars
		Ports:          o.Ports,
		Tags:           o.Tags,
		Count:          o.Count,
		BaseName:       o.BaseName,
		Parallel:       o.Parallel,
		Retries:        o.Retries,
		CollectBaseDir: o.CollectDir,
		OutputPath:     o.OutputPath,
		Workdir:        o.Workdir,
		After:          o.After,
		TimeoutSecs:    int(o.Timeout / time.Second),
		MaxRuntimeSecs: int(o.MaxRuntime / time.Second),
		Items:          o.items,
	}
	for _, v := range o.Volumes {
		if vm, err := types.ParseVolumeMount(v); err == nil { // checked by Normalize
			s.Volumes = append(s.Volumes, vm)
		}
	}
	for _, in := range o.inputs {
		s.Inputs = append(s.Inputs, types.RunInput{Local: in.Local, Remote: in.Remote})
	}
	if dir, err := os.Getwd(); err == nil {
		s.LocalDir = dir
	}
	return s
}

// absPath is p as an absolute path, if it is one at all.
func absPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}
