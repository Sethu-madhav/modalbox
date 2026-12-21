package types

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Modal list prices in USD per second, read from https://modal.com/pricing on
// PriceTableDate. They feed the live spend estimates in `modalbox ls`,
// `status`, `cost`, `run`, `fork`, and MCP summaries, which are estimates and
// never billed amounts: list prices change, credits and plan discounts are not
// applied, and Modal bills CPU and memory that a sandbox uses above its request.
// Billed amounts come from Modal's own sandbox stats (`modalbox cost`).
//
// CPU and memory use the non-preemptible rate, which is what the page says
// Sandboxes are billed at. The page lists one rate per GPU type. It gives no
// separate GPU rate for Sandboxes and does not say whether the non-preemptible
// multiplier also applies to GPUs, so the listed GPU rate is used unchanged.
const (
	// PriceTableDate is when the rates below were read from PriceTableSource.
	PriceTableDate   = "2026-12-13"
	PriceTableSource = "https://modal.com/pricing"

	cpuCoreUSDPerSecond   = 0.00003942 // per physical core
	memoryGiBUSDPerSecond = 0.00000667 // per GiB
)

// gpuUSDPerSecond is the list price of one GPU of each type.
//
// Being in this table does not make a type valid for --gpu; SupportedGPUs
// decides that. The page calls the A10G "A10"; both names are priced so that a
// card reporting itself as an A10 is priced too. RTX PRO 6000 and B300 are
// priced for reference, but the spelling Modal accepts for them is not
// confirmed.
var gpuUSDPerSecond = map[string]float64{
	"T4":           0.000150,
	"L4":           0.000206,
	"A10":          0.000275,
	"A10G":         0.000275,
	"L40S":         0.000553,
	"A100":         0.000608, // Modal's Python SDK resolves a bare A100 to the 40GB card
	"A100-40GB":    0.000608,
	"A100-80GB":    0.000747,
	"RTX-PRO-6000": 0.000942,
	"H100":         0.001192,
	"H200":         0.001386,
	"B200":         0.002081,
	"B300":         0.002497,
}

// hourlyUSD converts a per-second price, dropping floating-point noise below a
// millionth of a dollar.
func hourlyUSD(perSecond float64) float64 {
	return math.Round(perSecond*3600*1e6) / 1e6
}

// FloorHourlyRate returns the list price of the CPU and memory that profile
// reserves (see ProfileFloor). It is 0 for the gpu profile, which reserves
// none: Modal still bills the CPU and memory such a box uses, and that amount
// cannot be known ahead of time.
func FloorHourlyRate(profile ProfileName) float64 {
	cpu, memMiB := ProfileFloor(profile)
	return hourlyUSD(cpu*cpuCoreUSDPerSecond + float64(memMiB)/1024*memoryGiBUSDPerSecond)
}

// EstimateHourlyRate returns the approximate active hourly cost in USD for box:
// the CPU and memory its profile reserves plus its GPU, if any.
// Returns 0 when the box is nil, paused, or stopped.
//
// For a GPU preference list ("L4,A10G,A100") the rate of the granted type is
// used when it is known (Box.GPUGranted); otherwise the most expensive entry
// of the list is used, so the GPU part is an upper bound (see
// EstimateIsUpperBound).
func EstimateHourlyRate(box *Box) float64 {
	if box == nil || box.Status != StatusRunning {
		return 0
	}
	var gpuRate float64
	if granted := strings.TrimSpace(box.GPUGranted); granted != "" {
		gpuRate = GPUHourlyRate(granted)
	} else {
		for _, p := range box.GPUPreferences() {
			gpuRate = math.Max(gpuRate, GPUHourlyRate(p))
		}
	}
	return math.Round((FloorHourlyRate(box.Profile)+gpuRate)*1e6) / 1e6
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
	if rate, ok := gpuUSDPerSecond[base]; ok {
		return hourlyUSD(rate * float64(count))
	}
	if dash := strings.IndexByte(base, '-'); dash > 0 {
		if rate, ok := gpuUSDPerSecond[base[:dash]]; ok {
			return hourlyUSD(rate * float64(count))
		}
	}
	return hourlyUSD(gpuUSDPerSecond["L4"] * float64(count))
}

// FormatBurnEstimate formats a concise human-readable burn rate for `modalbox ls`
// (e.g. "$0/hr" when paused/stopped, or "~$0.74/hr (up 14m)" when running).
// An upper-bound estimate (GPU preference list, granted type unknown) is
// written as "<=$2.19/hr".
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
