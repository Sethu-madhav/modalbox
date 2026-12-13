package bench

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// Summary holds order statistics for a set of duration samples.
type Summary struct {
	N      int
	Min    time.Duration
	Median time.Duration
	P90    time.Duration
	Max    time.Duration
	Mean   time.Duration
}

// Summarize computes order statistics. Percentiles use linear interpolation
// between closest ranks (the numpy/Excel PERCENTILE.INC "linear" method): for
// sorted samples x[0..n-1] the p-th percentile sits at rank r = p*(n-1), and the
// result is x[floor(r)] + (r-floor(r))*(x[ceil(r)]-x[floor(r)]). With one sample,
// every statistic equals that sample; with none, the zero Summary is returned.
func Summarize(samples []time.Duration) Summary {
	if len(samples) == 0 {
		return Summary{}
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var total float64
	for _, s := range sorted {
		total += float64(s)
	}
	return Summary{
		N:      len(sorted),
		Min:    sorted[0],
		Median: percentile(sorted, 0.5),
		P90:    percentile(sorted, 0.9),
		Max:    sorted[len(sorted)-1],
		Mean:   time.Duration(math.Round(total / float64(len(sorted)))),
	}
}

// percentile expects sorted input and p in [0,1].
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := p * float64(len(sorted)-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		return sorted[lo]
	}
	frac := rank - float64(lo)
	return sorted[lo] + time.Duration(math.Round(frac*float64(sorted[hi]-sorted[lo])))
}

// FormatDuration renders a duration for humans: "0.42ms", "4.2ms", "850ms",
// "8.21s", "42.5s", "1m12s".
func FormatDuration(d time.Duration) string {
	if d < 0 {
		return "-" + FormatDuration(-d)
	}
	ms := float64(d) / float64(time.Millisecond)
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%.2fms", ms)
	case d < 10*time.Millisecond:
		return fmt.Sprintf("%.1fms", ms)
	case d < time.Second:
		return fmt.Sprintf("%dms", int(math.Round(ms)))
	case d < 10*time.Second:
		return fmt.Sprintf("%.2fs", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		secs := int(math.Round(d.Seconds()))
		return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
	}
}

// FormatRate renders a MiB/s value with two decimals below 10 and one above,
// so slow links keep their signal ("0.22", "8.30", "112.4").
func FormatRate(mibPerSec float64) string {
	if mibPerSec < 10 {
		return fmt.Sprintf("%.2f", mibPerSec)
	}
	return fmt.Sprintf("%.1f", mibPerSec)
}

// FormatBytes renders a byte count with binary units ("16 MiB", "1.5 GiB").
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	for _, suffix := range []string{"KiB", "MiB", "GiB", "TiB"} {
		v /= unit
		if v < unit || suffix == "TiB" {
			if v == math.Trunc(v) {
				return fmt.Sprintf("%d %s", int64(v), suffix)
			}
			return fmt.Sprintf("%.1f %s", v, suffix)
		}
	}
	return fmt.Sprintf("%d B", n)
}

func durationMS(d time.Duration) float64 {
	return math.Round(float64(d)/float64(time.Millisecond)*1000) / 1000
}
