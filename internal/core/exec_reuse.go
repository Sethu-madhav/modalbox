package core

import (
	"strings"
	"sync"
	"time"

	modal "github.com/modal-labs/modal-client/go"
)

const (
	// execHandleIdle is how long after a command its handle may take another
	// one. The SDK closes the connection of a handle after the same time, so
	// what is reused is a connection that was in use a moment ago. After that,
	// and so for a sandbox that has reached its idle timeout, everything is
	// looked up again.
	execHandleIdle = 30 * time.Second
	// maxExecHandles bounds execHandles; beyond it handles are dropped.
	maxExecHandles = 256
)

// execHandles keeps the SDK handles of finished commands for the next command in
// the same sandbox. A handle that has run one knows the sandbox's task and has
// access to and a connection with its command router, which takes a new handle
// about five round trips. NOTES.md section 6 says what must not be reused.
//
// The zero value is ready to use.
type execHandles struct {
	mu   sync.Mutex
	idle map[string]idleExecHandle // by sandbox ID
}

type idleExecHandle struct {
	sb *modal.Sandbox
	// since has no monotonic part: that stands still while the computer sleeps,
	// which the connection does not survive.
	since time.Time
}

// take returns a handle for one command in the sandbox, or nil. No other command
// gets the same handle until it is put back.
func (h *execHandles) take(sandboxID string) *modal.Sandbox {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropOld()
	entry := h.idle[sandboxID]
	delete(h.idle, sandboxID)
	return entry.sb
}

// put offers sb, whose command has exited, to the next command.
func (h *execHandles) put(sb *modal.Sandbox) {
	if strings.HasPrefix(sb.SandboxID, "sx-") {
		return // remembers that its session has ended, even after a resume
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropOld()
	if len(h.idle) >= maxExecHandles {
		return
	}
	if h.idle == nil {
		h.idle = make(map[string]idleExecHandle)
	}
	h.idle[sb.SandboxID] = idleExecHandle{sb: sb, since: time.Now().Round(0)}
}

// drop forgets the handle of a sandbox. It does not detach it: its last command
// may still have output to read, which would then fail. The SDK closes the
// connection once it has been idle.
func (h *execHandles) drop(sandboxID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.idle, sandboxID)
}

// dropOld must be called with mu held.
func (h *execHandles) dropOld() {
	now := time.Now().Round(0)
	for id, entry := range h.idle {
		if age := now.Sub(entry.since); age < 0 || age >= execHandleIdle {
			delete(h.idle, id)
		}
	}
}
