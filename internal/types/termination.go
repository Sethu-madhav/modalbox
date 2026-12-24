package types

import (
	"context"
	"strings"
)

// TerminationReason is why a sandbox ended, as reported by Modal.
type TerminationReason string

const (
	TerminationPreempted         TerminationReason = "preempted"          // Modal took the host back
	TerminationMemoryLimit       TerminationReason = "memory_limit"       // over its own memory limit
	TerminationMemoryContention  TerminationReason = "memory_contention"  // over its request while the host was short of memory
	TerminationMemoryThrashing   TerminationReason = "memory_thrashing"   // thrashing at its memory limit
	TerminationTimeout           TerminationReason = "timeout"            // reached its maximum runtime
	TerminationIdleTimeout       TerminationReason = "idle_timeout"       // idle for too long
	TerminationPlatformError     TerminationReason = "platform_error"     // an error on Modal's side
	TerminationSpendLimit        TerminationReason = "spend_limit"        // the workspace or environment reached its limit
	TerminationSchedulingTimeout TerminationReason = "scheduling_timeout" // no machine was found in time
	TerminationAppStopped        TerminationReason = "app_stopped"        // somebody stopped its app
	TerminationSecurityPolicy    TerminationReason = "security_policy"    // violated a security policy
	TerminationUserTerminated    TerminationReason = "user_terminated"    // terminated through the API or dashboard
	TerminationStartFailed       TerminationReason = "start_failed"       // could not be set up
	TerminationExited            TerminationReason = "exited"             // its main process ended with code 0
	TerminationFailed            TerminationReason = "failed"             // its main process ended with another code
	TerminationUnknown           TerminationReason = "unknown"            // not reported, or newer than this SDK
)

var terminationTexts = map[TerminationReason]string{
	TerminationPreempted:         "preempted",
	TerminationMemoryLimit:       "out of memory",
	TerminationMemoryContention:  "out of memory (host contention)",
	TerminationMemoryThrashing:   "out of memory (thrashing)",
	TerminationTimeout:           "max runtime exceeded",
	TerminationIdleTimeout:       "idle timeout",
	TerminationPlatformError:     "platform error",
	TerminationSpendLimit:        "spend limit reached",
	TerminationSchedulingTimeout: "scheduling timeout",
	TerminationAppStopped:        "app stopped",
	TerminationSecurityPolicy:    "security policy violation",
	TerminationUserTerminated:    "terminated by user",
	TerminationStartFailed:       "sandbox failed to start",
	TerminationExited:            "sandbox exited",
	TerminationFailed:            "sandbox exited with an error",
	TerminationUnknown:           "sandbox terminated for an unknown reason",
}

// Describe returns the reason in words. One that this version does not know is
// returned as Modal spells it, with spaces.
func (r TerminationReason) Describe() string {
	if text, ok := terminationTexts[r]; ok {
		return text
	}
	return strings.ReplaceAll(string(r), "_", " ")
}

// maxTerminationMessage keeps Modal's message short enough for one line.
const maxTerminationMessage = 160

// TerminationInfo says whether a sandbox has ended, and why. Its methods can be
// called on nil, which means that nothing is known.
type TerminationInfo struct {
	// Terminated is also true for a sandbox that is just being shut down.
	Terminated bool
	Reason     TerminationReason
	// RawReason is the reason as Modal spells it. It can be newer than Reason,
	// which then is the closest one that the SDK knows, or TerminationUnknown.
	RawReason string
	ExitCode  *int
	Message   string
}

func (i *TerminationInfo) reason() TerminationReason {
	if i == nil || !i.Terminated {
		return ""
	}
	return i.Reason
}

// Code is the reason for machines, such as "preempted": RawReason if the SDK
// does not know the reason, and "" if the sandbox has not ended.
func (i *TerminationInfo) Code() string {
	r := i.reason()
	if r == TerminationUnknown && i.RawReason != "" {
		return i.RawReason
	}
	return string(r)
}

// Summary is the reason in words, with Modal's message if that adds something.
// It is "" if the sandbox has not ended.
func (i *TerminationInfo) Summary() string {
	if i == nil || !i.Terminated {
		return ""
	}
	text := TerminationReason(i.Code()).Describe()
	if text == "" {
		text = TerminationUnknown.Describe()
	}
	msg := strings.Join(strings.Fields(i.Message), " ")
	switch bare := strings.ToLower(strings.TrimRight(msg, ".")); bare {
	case "", strings.ToLower(text), strings.ToLower(i.RawReason), string(i.Reason):
		return text
	}
	if r := []rune(msg); len(r) > maxTerminationMessage {
		msg = string(r[:maxTerminationMessage-3]) + "..."
	}
	return text + ": " + msg
}

// IsInfrastructureLoss reports whether the platform ended the sandbox for
// reasons of its own, so that the same work can succeed in another one.
func (i *TerminationInfo) IsInfrastructureLoss() bool {
	switch i.reason() {
	case TerminationPreempted, TerminationPlatformError, TerminationMemoryContention:
		return true
	}
	return false
}

// IsOOM reports whether the sandbox ended because of memory.
func (i *TerminationInfo) IsOOM() bool {
	switch i.reason() {
	case TerminationMemoryLimit, TerminationMemoryThrashing, TerminationMemoryContention:
		return true
	}
	return false
}

// ShouldReplaceWorker reports whether another sandbox may take over the work that
// is left. That is not so for a limit the user has set (--max-runtime, spending),
// for something the user did, or for an unknown reason, which could be either.
func (i *TerminationInfo) ShouldReplaceWorker() bool {
	return i.IsInfrastructureLoss() || i.IsOOM()
}

// SandboxStatusInspector is an optional LifecycleClient capability: to ask Modal
// whether, and why, the sandbox of box has ended. The result is nil if that
// cannot be known, for example for a persistent (sx-) sandbox.
type SandboxStatusInspector interface {
	InspectTermination(ctx context.Context, box *Box) (*TerminationInfo, error)
}

// InspectTermination calls lc's InspectTermination. Without that capability it
// returns nil, which means that nothing is known.
func InspectTermination(ctx context.Context, lc LifecycleClient, box *Box) (*TerminationInfo, error) {
	if i, ok := lc.(SandboxStatusInspector); ok {
		return i.InspectTermination(ctx, box)
	}
	return nil, nil
}
