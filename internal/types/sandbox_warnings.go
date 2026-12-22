package types

import "fmt"

// SandboxWarnings describes what Modal refused when box's current sandbox was
// created and what follows from it. It is empty once that sandbox is gone.
func SandboxWarnings(box *Box) []string {
	if box == nil || box.Status != StatusRunning {
		return nil
	}
	var out []string
	if box.TagsRejected {
		out = append(out, fmt.Sprintf("Modal rejected the tags of sandbox %s, so it has none: `modalbox cost` counts it as \"(untagged)\", --filter does not find it, and `modalbox reap` cannot see it", box.SandboxID))
	}
	if box.ExitSnapshotRejected {
		out = append(out, fmt.Sprintf("Modal rejected enable_exit_snapshot for sandbox %s, so everything since the last pause or snapshot is lost if it stops by itself (idle after %ds, session limit, crash); run `modalbox pause %s` before that", box.SandboxID, box.IdleSecs, box.Name))
	}
	return out
}
