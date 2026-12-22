package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// formatGPUCell renders a box's GPU for the `ls` table: the single type as
// before ("L4"), the granted type with the preference list ("A10G (of
// L4,A10G,A100)"), or the bare list when the granted type is unknown.
func formatGPUCell(b *types.Box) string {
	if b == nil || strings.TrimSpace(b.GPU) == "" {
		return "-"
	}
	prefs := b.GPUPreferences()
	granted := strings.TrimSpace(b.GPUGranted)
	if len(prefs) <= 1 {
		if granted != "" && !strings.EqualFold(granted, b.GPU) {
			return granted + " (asked " + b.GPU + ")"
		}
		return b.GPU
	}
	if granted != "" {
		return granted + " (of " + strings.Join(prefs, ",") + ")"
	}
	return strings.Join(prefs, ",")
}

// formatGPUDetail renders a box's GPU for `status`.
func formatGPUDetail(b *types.Box) string {
	if b == nil || strings.TrimSpace(b.GPU) == "" {
		return "-"
	}
	prefs := b.GPUPreferences()
	granted := strings.TrimSpace(b.GPUGranted)
	if len(prefs) <= 1 {
		if granted != "" && !strings.EqualFold(granted, b.GPU) {
			return granted + " (requested " + b.GPU + ")"
		}
		return b.GPU
	}
	list := strings.Join(prefs, " > ")
	if granted != "" {
		billed, exact := types.BilledGPU(b)
		switch {
		case !exact:
			return granted + " (granted; preference " + list + "; which entry Modal bills is unclear, priced as " + billed + ")"
		case types.GPUHourlyRate(billed) != types.GPUHourlyRate(granted):
			return granted + " (granted; preference " + list + "; billed as " + billed + ")"
		}
		return granted + " (granted; preference " + list + ")"
	}
	return "preference " + list + " (granted type unknown; estimates are an upper bound)"
}

// formatTagsCell renders a box's tags for a table cell.
func formatTagsCell(b *types.Box) string {
	if len(b.Tags) == 0 {
		return "-"
	}
	cell := strings.ReplaceAll(core.FormatTags(b.Tags), ", ", ",")
	if b.TagsRejected {
		cell += " (rejected)"
	}
	return cell
}

// formatTagsDetail renders a box's tags and says when its sandbox does not
// carry them.
func formatTagsDetail(b *types.Box) string {
	switch {
	case b.TagsRejected:
		return core.FormatTags(b.Tags) + " (rejected by Modal; not on the sandbox)"
	case b.IsPersistent():
		return core.FormatTags(b.Tags) + " (only recorded here; persistent sandboxes cannot carry tags)"
	}
	return core.FormatTags(b.Tags)
}

// printSandboxWarnings reports what Modal refused when the boxes' sandboxes
// were created. Like printSnapshotWarnings it writes to stderr.
func printSandboxWarnings(w io.Writer, boxes ...*types.Box) {
	for _, b := range boxes {
		for _, msg := range types.SandboxWarnings(b) {
			fmt.Fprintf(w, "Warning: box %q: %s.\n", b.Name, msg)
		}
	}
}

// rejectedTagsNote names the boxes whose tags Modal rejected, or returns "".
func rejectedTagsNote(boxes []*types.Box, consequence string) string {
	var names []string
	for _, b := range boxes {
		if b != nil && b.TagsRejected {
			names = append(names, b.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("Modal rejected the tags of the latest sandbox of each of these boxes (%s): %s", strings.Join(names, ", "), consequence)
}

func anyBoxHasTags(boxes []*types.Box) bool {
	for _, b := range boxes {
		if b != nil && len(b.Tags) > 0 {
			return true
		}
	}
	return false
}
