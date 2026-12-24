package bench

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

// SchemaVersion is bumped on any incompatible change to the JSON report.
const SchemaVersion = 1

// Sandbox kinds reported in Mode.Sandbox.
const (
	SandboxPersistent = "persistent" // native Modal persistent sandbox (sx-*)
	SandboxSnapshot   = "snapshot"   // pause = filesystem snapshot, wake = recreate
	SandboxMixed      = "mixed"      // runs disagreed
)

// Report is the benchmark result. Its JSON form is stable and documented:
//
//	schema_version    int      bumped on incompatible changes
//	started_at        RFC 3339 timestamp
//	modalbox_version  string
//	options           what was requested (profile, runtime, gpu, image, idle_secs,
//	                  runs, payload_bytes, warmup, *_samples)
//	mode              sandbox ("persistent", "snapshot", "mixed" or "" when no box
//	                  was created) and multiplexed (ControlMaster used)
//	runs_requested    int
//	runs_completed    int
//	phases            list of PhaseStats in measurement order; sub-phases follow
//	                  their parent and carry its name in "parent"
//	error             present when the benchmark stopped early
type Report struct {
	SchemaVersion   int           `json:"schema_version"`
	StartedAt       time.Time     `json:"started_at"`
	ModalboxVersion string        `json:"modalbox_version"`
	Options         ReportOptions `json:"options"`
	Mode            ReportMode    `json:"mode"`
	RunsRequested   int           `json:"runs_requested"`
	RunsCompleted   int           `json:"runs_completed"`
	Phases          []PhaseStats  `json:"phases"`
	Error           string        `json:"error,omitempty"`
}

// ReportOptions echoes the effective benchmark options.
type ReportOptions struct {
	Profile        string `json:"profile"`
	Runtime        string `json:"runtime"`
	GPU            string `json:"gpu,omitempty"`
	Image          string `json:"image,omitempty"`
	IdleSecs       int    `json:"idle_secs"`
	Runs           int    `json:"runs"`
	PayloadBytes   int64  `json:"payload_bytes"`
	Warmup         bool   `json:"warmup"`
	ConnectSamples int    `json:"connect_samples"`
	ExecSamples    int    `json:"exec_samples"`
	RTTSamples     int    `json:"rtt_samples"`
}

// ReportMode describes how the boxes behaved.
type ReportMode struct {
	Sandbox     string `json:"sandbox"`
	Multiplexed bool   `json:"multiplexed"`
}

// PhaseStats summarises one phase (Parent == "") or sub-phase. Depth is 0 for
// phases, 1 for their sub-phases and 2 for sub-phases nested inside another
// sub-phase (the ensure.* steps inside proxy.wake). All times are milliseconds.
type PhaseStats struct {
	Name      string    `json:"name"`
	Parent    string    `json:"parent"`
	Depth     int       `json:"depth"`
	N         int       `json:"n"`
	MinMS     float64   `json:"min_ms"`
	MedianMS  float64   `json:"median_ms"`
	P90MS     float64   `json:"p90_ms"`
	MaxMS     float64   `json:"max_ms"`
	MeanMS    float64   `json:"mean_ms"`
	SamplesMS []float64 `json:"samples_ms"`
	// Bytes and MiBPerSec are set on transfer phases; MiBPerSec is the payload
	// size divided by the median duration.
	Bytes     int64   `json:"bytes,omitempty"`
	MiBPerSec float64 `json:"mib_per_sec,omitempty"`
}

// Find returns the stats for name under parent, or nil.
func (r *Report) Find(parent, name string) *PhaseStats {
	if r == nil {
		return nil
	}
	for i := range r.Phases {
		if r.Phases[i].Parent == parent && r.Phases[i].Name == name {
			return &r.Phases[i]
		}
	}
	return nil
}

func ms(v float64) time.Duration {
	return time.Duration(v * float64(time.Millisecond))
}

// RenderJSON writes the report as indented JSON.
func RenderJSON(w io.Writer, r *Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// RenderTable writes a human-readable report.
func RenderTable(w io.Writer, r *Report) error {
	sandbox := r.Mode.Sandbox
	switch sandbox {
	case SandboxPersistent:
		sandbox = "native persistent sandbox (sx-)"
	case SandboxSnapshot:
		sandbox = "snapshot-backed (pause snapshots, wake recreates)"
	case "":
		sandbox = "unknown (no box created)"
	}
	payload := "skipped"
	if r.Options.PayloadBytes > 0 {
		payload = FormatBytes(r.Options.PayloadBytes)
	}
	mux := "yes (ssh ControlMaster)"
	if !r.Mode.Multiplexed {
		mux = "no (ssh.rtt and sftp use their own connections; ssh.exec skipped)"
	}
	profile := r.Options.Profile
	if r.Options.GPU != "" {
		profile += " (gpu " + r.Options.GPU + ")"
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, "modalbox-bench  %s  (modalbox %s)\n", r.StartedAt.UTC().Format(time.RFC3339), r.ModalboxVersion)
	fmt.Fprintf(&b, "  profile:      %s\n", profile)
	fmt.Fprintf(&b, "  runtime:      %s\n", r.Options.Runtime)
	fmt.Fprintf(&b, "  sandbox:      %s\n", sandbox)
	fmt.Fprintf(&b, "  runs:         %d/%d completed\n", r.RunsCompleted, r.RunsRequested)
	fmt.Fprintf(&b, "  payload:      %s\n", payload)
	fmt.Fprintf(&b, "  multiplexing: %s\n\n", mux)

	rows, hidden := tableRows(r.Phases)
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PHASE\tN\tMEDIAN\tP90\tMIN\tMAX\tMIB/S")
	for _, p := range rows {
		name := strings.Repeat("  ", p.Depth) + p.Name
		rate := ""
		if p.MiBPerSec > 0 {
			rate = FormatRate(p.MiBPerSec)
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n", name, p.N,
			FormatDuration(ms(p.MedianMS)), FormatDuration(ms(p.P90MS)),
			FormatDuration(ms(p.MinMS)), FormatDuration(ms(p.MaxMS)), rate)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	switch hidden {
	case 0:
	case 1:
		fmt.Fprintf(&b, "1 sub-phase under 1ms omitted (shown with --json)\n")
	default:
		fmt.Fprintf(&b, "%d sub-phases under 1ms omitted (shown with --json)\n", hidden)
	}
	if r.Error != "" {
		fmt.Fprintf(&b, "\nstopped early: %s\n", r.Error)
	}

	// tabwriter pads empty trailing cells; no line should end in whitespace.
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	_, err := io.WriteString(w, strings.Join(lines, "\n")+"\n")
	return err
}

// tableMinSubPhaseMS hides sub-phases that never reached 1ms (lazily resolved
// SDK handles such as create.tunnels or ensure.get_sandbox) from the table.
const tableMinSubPhaseMS = 1.0

// tableRows returns the rows the table shows and how many sub-phases it hid.
// Top-level phases always show; a sub-phase whose max is under 1ms is hidden
// unless one of its own deeper sub-phases (the rows right after it) shows.
func tableRows(phases []PhaseStats) ([]PhaseStats, int) {
	keep := make([]bool, len(phases))
	for i := len(phases) - 1; i >= 0; i-- {
		p := phases[i]
		if p.Depth == 0 || p.MaxMS >= tableMinSubPhaseMS {
			keep[i] = true
			continue
		}
		for j := i + 1; j < len(phases) && phases[j].Depth > p.Depth; j++ {
			if keep[j] {
				keep[i] = true
				break
			}
		}
	}
	rows := make([]PhaseStats, 0, len(phases))
	hidden := 0
	for i, p := range phases {
		if keep[i] {
			rows = append(rows, p)
		} else {
			hidden++
		}
	}
	return rows, hidden
}
