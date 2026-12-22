package main

import (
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

// formatTagsCell renders tags for a table cell.
func formatTagsCell(tags map[string]string) string {
	if len(tags) == 0 {
		return "-"
	}
	return strings.ReplaceAll(core.FormatTags(tags), ", ", ",")
}

func anyBoxHasTags(boxes []*types.Box) bool {
	for _, b := range boxes {
		if b != nil && len(b.Tags) > 0 {
			return true
		}
	}
	return false
}
