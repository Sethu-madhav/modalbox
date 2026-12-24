package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// This file is about sandboxes that end while a run still needs them: finding out
// that and why, and putting another one in their place.

const (
	// MaxReplacementsPerSlot is how many sandboxes a run creates, one after the
	// other, in place of one that Modal took away. A run of N sandboxes therefore
	// never creates more than N*(1+MaxReplacementsPerSlot).
	MaxReplacementsPerSlot = 2

	// defaultWatchInterval is how often Modal is asked whether a sandbox with work
	// still exists.
	defaultWatchInterval = 30 * time.Second

	maxBoxNameLen = 63 // types.ValidateBoxName
)

// errSandboxEnded is why watch cancelled a context.
var errSandboxEnded = errors.New("the sandbox has ended")

// watch returns a context for the work in s that also ends when Modal says that
// the sandbox has ended. Waiting for the command is not enough: if the host is
// gone, the SDK keeps trying to reach it, without a limit for a command that has
// none. The first such answer gives the command one more interval, because it is
// also given while the sandbox is being shut down. stop must be called.
func (r *runner) watch(ctx context.Context, s *Sandbox) (wctx context.Context, stop func()) {
	wctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(r.deps.WatchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-ticker.C:
			}
			if s.seenEnd.Load() != nil {
				cancel(errSandboxEnded)
				return
			}
			pctx, pcancel := context.WithTimeout(wctx, probeTimeout)
			info, err := types.InspectTermination(pctx, r.deps.Lifecycle, s.Box)
			pcancel()
			if err == nil && info != nil && info.Terminated {
				s.seenEnd.Store(info)
			}
		}
	}()
	return wctx, func() {
		cancel(context.Canceled)
		<-done
	}
}

// inspect asks Modal whether s has ended, and why. nil means that it cannot tell.
func (r *runner) inspect(ctx context.Context, s *Sandbox) *types.TerminationInfo {
	if info := s.seenEnd.Load(); info != nil {
		return info
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	info, err := types.InspectTermination(pctx, r.deps.Lifecycle, s.Box)
	if err != nil {
		if ctx.Err() == nil {
			r.console.Progressf("[%s] could not ask Modal whether the sandbox still runs: %v", s.Name, err)
		}
		return nil
	}
	return info
}

// checkEnded finds out, after something in s has failed, whether that is because
// the sandbox has ended. It notes the reason in s and returns it; the reason is
// nil if Modal does not give one. With suspicious, which says that the failure
// looks like a lost sandbox, one that cannot run a trivial command any more counts
// as ended too. If ctx ends meanwhile, the answer is no.
func (r *runner) checkEnded(ctx context.Context, s *Sandbox, suspicious bool) (info *types.TerminationInfo, ended bool) {
	if info = r.inspect(ctx, s); info == nil || !info.Terminated {
		if !suspicious || r.healthy(ctx, s) || ctx.Err() != nil {
			return nil, false
		}
		if info != nil {
			info = r.inspect(ctx, s) // Modal may have noticed it only now
		}
		if info == nil || !info.Terminated {
			return nil, ctx.Err() == nil
		}
	}
	s.noteEnd(info)
	return info, true
}

// looksLost reports whether a command that ended like this may have lost its
// sandbox. 137 and 143 are SIGKILL and SIGTERM.
func looksLost(started bool, code int, err error) bool {
	if err != nil {
		return !started || !fanout.IsTimeout(err) && !fanout.IsInterrupted(err)
	}
	return code == 137 || code == 143
}

// healthy reports whether the sandbox can still run a trivial command, to
// tell a broken sandbox from a command that could not start.
func (r *runner) healthy(ctx context.Context, s *Sandbox) bool {
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	code, _, err := fanout.ExecCapture(pctx, r.deps.Lifecycle, s.Box, []string{"true"}, nil, probeTimeout, io.Discard)
	return err == nil && code == 0
}

// noteEnd records that Modal reports the sandbox as ended.
func (s *Sandbox) noteEnd(info *types.TerminationInfo) {
	s.end = info
	s.TerminationReason = info.Code()
	s.MarkLost(time.Now())
}

// stream is fanout.StreamCommand in s. work is ctx or a context from watch; if only
// that one has ended, the error says so and is not an interrupt. log also gets the
// output.
func (r *runner) stream(ctx, work context.Context, s *Sandbox, argv []string, env map[string]string, hooks fanout.Hooks, log *commandLog, label string) (code int, started bool, err error) {
	code, started, err = fanout.StreamCommand(work, r.deps.Lifecycle, s.Box, core.DevArgv(r.opts.Workdir, argv),
		env, r.opts.Timeout, hooks, log.tee(r.console.LiveWriter(label)), log.tee(r.console.StderrWriter(label)))
	if fanout.IsInterrupted(err) && ctx.Err() == nil {
		err = errSandboxEnded
	}
	return code, started, err
}

// collect copies the output directory of s to label. If the sandbox has ended, the
// output counts as not copied: it may be on the disk that Modal saves then.
func (r *runner) collect(ctx, work context.Context, s *Sandbox, label string) CollectResult {
	if s.end != nil {
		c := CollectResult{Err: s.endedBeforeCopy(), Unsaved: true}
		r.console.Progressf("[%s] collect failed: %s", s.Name, c.Err)
		return c
	}
	c := r.collector.Collect(work, s.Member, CollectRequest{Label: label, RemotePath: r.opts.OutputPath, Replace: r.queue != nil && r.opts.cont != nil})
	if c.Unsaved && ctx.Err() == nil {
		if info := r.inspect(ctx, s); info != nil && info.Terminated {
			s.noteEnd(info)
			if work.Err() != nil {
				c.Err = strings.Replace(c.Err, fanout.ErrInterrupted, s.endedBeforeCopy(), 1)
			}
		}
	}
	return c
}

func (s *Sandbox) endedBeforeCopy() string {
	return fmt.Sprintf("the sandbox ended (%s) before its output was copied", s.end.Summary())
}

// canReplace reports whether another sandbox may still take the place of s.
func (r *runner) canReplace(ctx context.Context, s *Sandbox) bool {
	return ctx.Err() == nil && s.replacement < MaxReplacementsPerSlot
}

// replace creates a sandbox in place of s, which has been torn down, if s asks
// for one and there is work for it. It returns nil if there is none to work with.
func (r *runner) replace(ctx context.Context, s *Sandbox) *Sandbox {
	switch {
	case !s.wantsReplacement || ctx.Err() != nil:
		return nil
	case r.queue != nil && !r.queue.Pending():
		return nil // the others have taken what was left
	case !r.canReplace(ctx, s):
		r.console.Progressf("[%s] is not replaced again: a run creates at most %s in place of one that is lost", s.Name, fanout.Plural(MaxReplacementsPerSlot, "sandbox", "sandboxes"))
		return nil
	}
	n := s.replacement + 1
	o := r.template
	o.Name = replacementName(r.opts.BaseName, r.opts.RunID, s.Index, n)
	resolved, _, err := core.ResolveCreateOpts(o) // with an auth token of its own
	if err != nil {
		r.console.Progressf("[%s] cannot be replaced: %v", s.Name, err)
		return nil
	}
	next := &Sandbox{Member: fanout.NewMember(s.Index, resolved.Name, resolved), Replaces: s.Name, replacement: n}
	s.ReplacedBy = next.Name
	r.mu.Lock()
	r.res.Sandboxes = append(r.res.Sandboxes, next)
	r.mu.Unlock()
	r.console.Progressf("[%s] is replaced by %s (%d of at most %d)", s.Name, next.Name, n, MaxReplacementsPerSlot)
	r.fleet.AddReplacement(ctx, next.Member)
	if !next.Created() {
		return nil // CreateError says why
	}
	return next
}

// replacementName is the name of the n-th sandbox in place of the one with index.
// The base is shortened if necessary, so that the name is always valid; the run id
// keeps it unique.
func replacementName(base, runID string, index, n int) string {
	suffix := fmt.Sprintf("-%s-%d-r%d", runID, index, n)
	if room := maxBoxNameLen - len(suffix); len(base) > room {
		base = strings.TrimRight(base[:room], "-")
	}
	return base + suffix
}
