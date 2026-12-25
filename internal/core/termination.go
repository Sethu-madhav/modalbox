package core

import (
	"context"
	"fmt"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var _ types.SandboxStatusInspector = (*ModalClient)(nil)

// terminationReasons maps the SDK's reasons one by one, so that a reason that an
// SDK upgrade renames or adds becomes "unknown" instead of something untested.
var terminationReasons = map[modal.SandboxTerminationReason]types.TerminationReason{
	modal.SandboxTerminationReasonPreempted:         types.TerminationPreempted,
	modal.SandboxTerminationReasonMemoryLimit:       types.TerminationMemoryLimit,
	modal.SandboxTerminationReasonMemoryContention:  types.TerminationMemoryContention,
	modal.SandboxTerminationReasonMemoryThrashing:   types.TerminationMemoryThrashing,
	modal.SandboxTerminationReasonTimeout:           types.TerminationTimeout,
	modal.SandboxTerminationReasonIdleTimeout:       types.TerminationIdleTimeout,
	modal.SandboxTerminationReasonPlatformError:     types.TerminationPlatformError,
	modal.SandboxTerminationReasonSpendLimit:        types.TerminationSpendLimit,
	modal.SandboxTerminationReasonSchedulingTimeout: types.TerminationSchedulingTimeout,
	modal.SandboxTerminationReasonAppStopped:        types.TerminationAppStopped,
	modal.SandboxTerminationReasonSecurityPolicy:    types.TerminationSecurityPolicy,
	modal.SandboxTerminationReasonUserTerminated:    types.TerminationUserTerminated,
	modal.SandboxTerminationReasonStartFailed:       types.TerminationStartFailed,
	modal.SandboxTerminationReasonExited:            types.TerminationExited,
	modal.SandboxTerminationReasonFailed:            types.TerminationFailed,
}

// InspectTermination implements types.SandboxStatusInspector. It only reads, and
// takes no lock.
func (c *ModalClient) InspectTermination(ctx context.Context, box *types.Box) (*types.TerminationInfo, error) {
	if box == nil || box.SandboxID == "" || box.IsPersistent() {
		return nil, nil // the SDK has no status for persistent sandboxes
	}
	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil, err
	}
	sb, err := backend.GetSandbox(ctx, box.SandboxID)
	if err != nil {
		return nil, fmt.Errorf("load sandbox %s: %w", box.SandboxID, err)
	}
	st, err := sb.Status(ctx)
	if isInvalidError(err) {
		return nil, nil // not supported for this kind of sandbox
	}
	if err != nil {
		return nil, fmt.Errorf("get status of sandbox %s: %w", box.SandboxID, err)
	}
	return terminationInfo(st), nil
}

// terminationInfo returns nil if st does not say whether the sandbox has ended.
//
// IsRunning alone does not tell: it is true while the sandbox is being shut
// down, when Modal already reports the reason, and false before it has started.
func terminationInfo(st *modal.SandboxStatus) *types.TerminationInfo {
	if st == nil {
		return nil
	}
	switch st.State {
	case modal.SandboxStateTerminating, modal.SandboxStateTerminated:
	case modal.SandboxStateCreated, modal.SandboxStateScheduled, modal.SandboxStateStarting, modal.SandboxStateReady:
		return &types.TerminationInfo{}
	default: // newer than this SDK
		if st.IsRunning {
			return &types.TerminationInfo{}
		}
		if st.TerminatedWithError == nil { // set only once a sandbox has terminated
			return nil
		}
	}
	reason, ok := terminationReasons[st.TerminationReason]
	if !ok {
		reason = types.TerminationUnknown
	}
	return &types.TerminationInfo{
		Terminated: true,
		Reason:     reason,
		RawReason:  st.TerminationReasonName,
		ExitCode:   st.ExitCode,
		Message:    st.Message,
	}
}
