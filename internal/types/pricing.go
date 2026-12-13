package types

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Approximate Modal on-demand hourly rates (USD/hr) used for cost visibility
// in `modalbox ls` and MCP summaries. Actual Modal billing is per-second and
// CPU/RAM burst above floor varies with workload.
var gpuBaseHourlyRates = map[string]float64{
	"T4":        0.59,
	"L4":        0.80,
	"A10G":      1.10,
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
func EstimateHourlyRate(box *Box) float64 {
	if box == nil || box.Status != StatusRunning {
		return 0
	}
	if gpu := strings.ToUpper(strings.TrimSpace(box.GPU)); gpu != "" {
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
	if box.Profile == ProfileLite {
		return liteFloorHourlyRate
	}
	return devFloorHourlyRate
}

// FormatBurnEstimate formats a concise human-readable burn rate for `modalbox ls`
// (e.g. "$0/hr" when paused/stopped, or "~$0.80/hr (up 14m)" when running).
func FormatBurnEstimate(box *Box, now time.Time) string {
	if box == nil || box.Status != StatusRunning {
		return "$0/hr"
	}
	rate := EstimateHourlyRate(box)
	uptime := formatShortUptime(box.LastActiveAt, now)
	if uptime == "" {
		return fmt.Sprintf("~$%.2f/hr", rate)
	}
	return fmt.Sprintf("~$%.2f/hr (up %s)", rate, uptime)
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
