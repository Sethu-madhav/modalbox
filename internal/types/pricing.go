package types

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Approximate Modal on-demand hourly rates (USD/hr) used for the live spend
// estimates in `modalbox ls`, `status`, `cost`, and MCP summaries. They are
// estimates, never billed amounts: Modal bills per second, CPU/RAM above the
// floor varies with workload, and list prices change. Billed amounts come from
// Modal's own sandbox stats (`modalbox cost`).
var gpuBaseHourlyRates = map[string]float64{
	"T4":        0.59,
	"L4":        0.80,
	"A10G":      1.10,
	"L40S":      1.95,
	"A100":      2.10,
	"A100-40GB": 2.10,
	"A100-80GB": 2.50,
	"H100":      3.95,
	"H200":      4.54,
	"B200":      6.25,
}

const (
	devFloorHourlyRate  = 0.03
	liteFloorHourlyRate = 0.02
)

// EstimateHourlyRate returns the approximate active hourly cost in USD for box.
// Returns 0 when the box is nil, paused, or stopped.
//
// For a GPU preference list ("L4,A10G,A100") the rate of the granted type is
// used when it is known (Box.GPUGranted); otherwise the most expensive entry
// of the list is used, so the figure is an upper bound (see
// EstimateIsUpperBound).
func EstimateHourlyRate(box *Box) float64 {
	if box == nil || box.Status != StatusRunning {
		return 0
	}
	if granted := strings.TrimSpace(box.GPUGranted); granted != "" {
		return GPUHourlyRate(granted)
	}
	if prefs := box.GPUPreferences(); len(prefs) > 0 {
		var maxRate float64
		for _, p := range prefs {
			if r := GPUHourlyRate(p); r > maxRate {
				maxRate = r
			}
		}
		return maxRate
	}
	if box.Profile == ProfileLite {
		return liteFloorHourlyRate
	}
	return devFloorHourlyRate
}

// EstimateIsUpperBound reports whether EstimateHourlyRate(box) is a ceiling
// rather than a point estimate: the box asked for a GPU preference list and
// the type it was granted is not known.
func EstimateIsUpperBound(box *Box) bool {
	if box == nil || strings.TrimSpace(box.GPUGranted) != "" {
		return false
	}
	return len(box.GPUPreferences()) > 1
}

// GPUHourlyRate returns the approximate hourly USD rate for a single GPU spec
// such as "L4", "A100-80GB", or "H100:4". Unknown types are priced as L4.
func GPUHourlyRate(spec string) float64 {
	gpu := strings.ToUpper(strings.TrimSpace(spec))
	if gpu == "" {
		return 0
	}
	base := gpu
	count := 1
	if idx := strings.IndexByte(gpu, ':'); idx >= 0 {
		base = gpu[:idx]
		if n, err := strconv.Atoi(gpu[idx+1:]); err == nil && n > 0 {
			count = n
		}
	}
	if rate, ok := gpuBaseHourlyRates[base]; ok {
		return rate * float64(count)
	}
	if dash := strings.IndexByte(base, '-'); dash > 0 {
		if rate, ok := gpuBaseHourlyRates[base[:dash]]; ok {
			return rate * float64(count)
		}
	}
	return gpuBaseHourlyRates["L4"] * float64(count)
}

// FormatBurnEstimate formats a concise human-readable burn rate for `modalbox ls`
// (e.g. "$0/hr" when paused/stopped, or "~$0.80/hr (up 14m)" when running).
// An upper-bound estimate (GPU preference list, granted type unknown) is
// written as "<=$2.10/hr".
func FormatBurnEstimate(box *Box, now time.Time) string {
	if box == nil || box.Status != StatusRunning {
		return "$0/hr"
	}
	rate := EstimateHourlyRate(box)
	prefix := "~"
	if EstimateIsUpperBound(box) {
		prefix = "<="
	}
	uptime := formatShortUptime(box.LastActiveAt, now)
	if uptime == "" {
		return fmt.Sprintf("%s$%.2f/hr", prefix, rate)
	}
	return fmt.Sprintf("%s$%.2f/hr (up %s)", prefix, rate, uptime)
}

// TotalActiveHourlyRate counts running boxes and sums their estimated hourly burn rate.
func TotalActiveHourlyRate(boxes []*Box) (running int, totalUSDPerHour float64) {
	for _, b := range boxes {
		if b != nil && b.Status == StatusRunning {
			running++
			totalUSDPerHour += EstimateHourlyRate(b)
		}
	}
	return running, totalUSDPerHour
}

// CountUpperBoundEstimates returns how many running boxes have an upper-bound
// (rather than point) rate estimate.
func CountUpperBoundEstimates(boxes []*Box) int {
	n := 0
	for _, b := range boxes {
		if b != nil && b.Status == StatusRunning && EstimateIsUpperBound(b) {
			n++
		}
	}
	return n
}

// FormatShortUptime renders the time since `since` compactly ("<1m", "14m",
// "1h30m"), or "" when since is zero.
func FormatShortUptime(since, now time.Time) string {
	return formatShortUptime(since, now)
}

func formatShortUptime(since, now time.Time) string {
	if since.IsZero() {
		return ""
	}
	d := now.Sub(since)
	if d < time.Minute {
		return "<1m"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	hours := int(d.Hours())
	mins := int(d.Minutes()) % 60
	if mins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%dm", hours, mins)
}
