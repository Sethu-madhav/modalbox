package fanout

import (
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ErrAlreadyRemoved is returned by a Pause whose sandbox somebody else has
// removed in the meantime.
var ErrAlreadyRemoved = errors.New("the sandbox was already removed")

// What Live says a sandbox is doing.
const (
	doingCreate      = "being created"
	doingWork        = "running"
	doingRemove      = "being removed"
	doingPause       = "being paused"
	doingRemoveError = "still running, because removing it failed"
	doingPauseError  = "still running, because pausing it failed"
)

// Live knows which sandboxes of a run or fork exist at this moment, and which
// hold the only copy of a finished command's output. Unlike a Member it can be
// read while the work is going on. A nil *Live ignores everything.
type Live struct {
	mu    sync.Mutex
	boxes []*liveBox // oldest first
}

type liveBox struct {
	name, doing string
	holds       *Unsaved
}

// update changes the entry called name; create adds it if there is none.
func (l *Live) update(name string, create bool, change func(b *liveBox)) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, b := range l.boxes {
		if b.name == name {
			change(b)
			return
		}
	}
	if create {
		b := &liveBox{name: name}
		change(b)
		l.boxes = append(l.boxes, b)
	}
}

func (l *Live) set(name, doing string) {
	l.update(name, true, func(b *liveBox) { b.doing = doing })
}

// ended forgets a sandbox that does not run any more.
func (l *Live) ended(name string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, b := range l.boxes {
		if b.name == name {
			l.boxes = append(l.boxes[:i:i], l.boxes[i+1:]...)
			return
		}
	}
}

// Creating, Pausing and Ended are for a command that handles its sandbox itself,
// without a Fleet. They record that the sandbox may exist from now on, that it is
// to be paused, and that it is not of interest any more.
func (l *Live) Creating(name string) { l.set(name, doingCreate) }
func (l *Live) Pausing(name string)  { l.set(name, doingPause) }
func (l *Live) Ended(name string)    { l.ended(name) }

// Hold records that a command in the sandbox has finished and that its output
// exists only there.
func (l *Live) Hold(name string, u *Unsaved) {
	l.update(name, false, func(b *liveBox) { b.holds = u })
}

// Release records that the sandbox has no output any more that anybody needs.
func (l *Live) Release(name string) {
	l.update(name, false, func(b *liveBox) { b.holds = nil })
}

// Unsaved describes the output that exists only in the sandbox, which must then
// not be removed. It is nil if there is none.
func (l *Live) Unsaved(name string) (u *Unsaved) {
	l.update(name, false, func(b *liveBox) { u = b.holds })
	return u
}

// Status lists, one per line, what is going on with every sandbox.
func (l *Live) Status() string {
	return l.lines(func(b liveBox) string {
		if b.holds != nil {
			return fmt.Sprintf("%s: %s; it has the only copy of %s", b.name, b.doing, b.holds.what())
		}
		return b.name + ": " + b.doing
	})
}

// Abandoned lists, one per line, how to end or save every sandbox if modalbox
// exits now.
func (l *Live) Abandoned() string {
	return l.lines(func(b liveBox) string {
		switch {
		case b.doing == doingCreate:
			return b.name + ": was being created. If its sandbox exists, there is no local record of it: look in the Modal dashboard. In a few minutes `modalbox reap` finds it too, unless it is persistent (profiles dev and lite)"
		case b.holds != nil:
			return fmt.Sprintf("%s: has the only copy of %s, in %s. Save it with `modalbox pause %s`; copy it with `%s`", b.name, b.holds.what(), b.holds.Path, b.name, b.holds.CopyCommand)
		case b.doing == doingPause, b.doing == doingPauseError:
			return fmt.Sprintf("%s: was to be paused. Keep its disk with `modalbox pause %s`, or remove it with `modalbox rm %s`", b.name, b.name, b.name)
		default:
			return fmt.Sprintf("%s: remove it with `modalbox rm %s`", b.name, b.name)
		}
	})
}

func (l *Live) lines(text func(b liveBox) string) string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out strings.Builder
	for _, b := range l.boxes {
		fmt.Fprintf(&out, "  %s\n", text(*b))
	}
	return out.String()
}
