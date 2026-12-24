package fanout

import (
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Tag keys the fan-out commands put on their sandboxes, next to the system
// tags core adds.
const (
	TagRun    = core.TagRun
	TagRecipe = core.TagRecipe
)

const runIDLength = 6

// NewRunID returns a short random lowercase id.
func NewRunID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, runIDLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	for i, b := range buf {
		buf[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(buf), nil
}

// CostNote labels every CostEstimate.
const CostNote = "List-price estimate from how long each sandbox existed as seen from this machine; not what Modal billed. Leaves out CPU and memory used above the profile floor."

// CostEstimate is a list-price estimate for a set of sandboxes.
type CostEstimate struct {
	USD float64 `json:"usd"`
	// UpperBound is set when a sandbox asked for a GPU preference list and
	// which entry Modal bills is not certain, so the most expensive possible
	// one was priced.
	UpperBound bool `json:"upper_bound"`
	// SandboxSeconds is the running time summed over all sandboxes.
	SandboxSeconds float64 `json:"sandbox_seconds"`
	// StillRunning counts sandboxes that had not been paused or removed when
	// the estimate was made; they keep adding to the cost.
	StillRunning int    `json:"still_running"`
	Note         string `json:"note"`
}

// RunningTime is how long the member's sandbox has existed: from when its
// create returned until it was paused or removed (or now).
func (m *Member) RunningTime(now time.Time) time.Duration {
	if m.StartedAt.IsZero() {
		return 0
	}
	if !m.EndedAt.IsZero() {
		now = m.EndedAt
	}
	return max(now.Sub(m.StartedAt), 0)
}

// EstimatedUSD is RunningTime at the member's list-price rate.
func (m *Member) EstimatedUSD(now time.Time) float64 {
	return m.HourlyUSD * m.RunningTime(now).Hours()
}

// EstimateCost sums the estimated cost of members at now.
func EstimateCost(members []*Member, now time.Time) CostEstimate {
	est := CostEstimate{Note: CostNote}
	for _, m := range members {
		if m == nil || m.StartedAt.IsZero() {
			continue
		}
		est.USD += m.EstimatedUSD(now)
		est.SandboxSeconds += m.RunningTime(now).Seconds()
		est.UpperBound = est.UpperBound || m.UpperBound
		if m.EndedAt.IsZero() {
			est.StillRunning++
		}
	}
	return est
}

// String renders the estimate for a summary line, labelled as an estimate.
func (e CostEstimate) String() string {
	prefix := "~"
	if e.UpperBound {
		prefix = "up to ~"
	}
	s := fmt.Sprintf("%s%s at list price for %s of sandbox time (an estimate, not what Modal billed; leaves out CPU/memory above the profile floor)",
		prefix, FormatUSD(e.USD), FormatDuration(time.Duration(e.SandboxSeconds*float64(time.Second))))
	if e.StillRunning > 0 {
		s += fmt.Sprintf("; %s still running and adding to it", Plural(e.StillRunning, "sandbox is", "sandboxes are"))
	}
	return s
}

// FormatUSD renders an estimated amount, with more digits for small ones.
func FormatUSD(v float64) string {
	if v > 0 && v < 0.1 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

// BilledCostCommand is the command that reports what Modal billed for the
// sandboxes tagged key=value.
func BilledCostCommand(key, value string) string {
	return fmt.Sprintf("modalbox cost --filter %s=%s", key, value)
}

// BilledCostNote is what to know before running BilledCostCommand: how soon
// Modal reports usage is not documented, and sandboxes without tags are missing:
// persistent ones, which modalbox does not tag, and those whose tags Modal rejected.
func BilledCostNote(members []*Member) string {
	note := "Modal does not document how soon recent usage appears there"
	persistent, rejected := 0, 0
	for _, m := range members {
		switch {
		case m == nil:
		case strings.HasPrefix(m.SandboxID, "sx-"):
			persistent++
		case m.TagsRejected:
			rejected++
		}
	}
	if persistent > 0 {
		note += fmt.Sprintf("; %s not tagged and will be missing from it", Plural(persistent, "persistent (sx-) sandbox is", "persistent (sx-) sandboxes are"))
	}
	if rejected > 0 {
		note += fmt.Sprintf("; Modal rejected the tags of %s, so that cost is missing from it too and appears as \"(untagged)\" in plain `modalbox cost`", Plural(rejected, "sandbox", "sandboxes"))
	}
	return note
}

// markStarted records the start of the billed time and the rate.
func (m *Member) markStarted(box *types.Box, now time.Time) {
	running := *box
	running.Status = types.StatusRunning
	m.StartedAt = now
	m.HourlyUSD = types.EstimateHourlyRate(&running)
	m.UpperBound = types.EstimateIsUpperBound(&running)
	m.TagsRejected = box.TagsRejected
}
