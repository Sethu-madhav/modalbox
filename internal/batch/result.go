package batch

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Sandbox tracks one sandbox through create, prepare, work, collect, and
// --after. Create and --after state lives in the embedded fanout.Member.
type Sandbox struct {
	*fanout.Member

	PrepareError string
	// Per-sandbox mode.
	ExitCode     *int
	CommandError string
	DurationMS   int64
	// Ran is whether the command was started.
	Ran bool
	// Items mode.
	ItemsDone   int
	ItemsFailed int
	// Retired is set when the sandbox stopped taking items because it could
	// no longer run commands.
	Retired string

	// TerminationReason is why the sandbox ended, if Modal and not modalbox ended
	// it: a types.TerminationReason, or a newer one as Modal spells it.
	TerminationReason string
	// ReplacedBy is the sandbox that was to continue the work of this one, and
	// Replaces the one whose work this one was to continue.
	ReplacedBy string
	Replaces   string

	Output       string
	CollectNote  string
	CollectError string

	// FromRun is set if an earlier run, which this one continues, had the sandbox
	// and it succeeded there.
	FromRun string

	end              *types.TerminationInfo // what TerminationReason is from
	seenEnd          atomic.Pointer[types.TerminationInfo]
	wantsReplacement bool
	replacement      int // how many sandboxes came before it in its place
}

// sandboxJSON is the JSON form of a Sandbox.
type sandboxJSON struct {
	Index        int     `json:"index"`
	Name         string  `json:"name"`
	SandboxID    string  `json:"sandbox_id,omitempty"`
	Status       string  `json:"status"`
	CreateError  string  `json:"create_error,omitempty"`
	PrepareError string  `json:"prepare_error,omitempty"`
	ExitCode     *int    `json:"exit_code,omitempty"`
	CommandError string  `json:"command_error,omitempty"`
	DurationMS   int64   `json:"duration_ms,omitempty"`
	ItemsDone    int     `json:"items_done,omitempty"`
	ItemsFailed  int     `json:"items_failed,omitempty"`
	Retired      string  `json:"retired,omitempty"`
	Output       string  `json:"output,omitempty"`
	CollectNote  string  `json:"collect_note,omitempty"`
	CollectError string  `json:"collect_error,omitempty"`
	AfterError   string  `json:"after_error,omitempty"`
	RunningSecs  float64 `json:"running_secs"`
	EstUSD       float64 `json:"est_usd"`

	TerminationReason string `json:"termination_reason,omitempty"`
	ReplacedBy        string `json:"replaced_by,omitempty"`
	Replaces          string `json:"replaces,omitempty"`

	Unsaved *fanout.Unsaved `json:"unsaved_output,omitempty"`
	FromRun string          `json:"from_run,omitempty"`
}

func (s *Sandbox) MarshalJSON() ([]byte, error) {
	now := time.Now()
	return json.Marshal(sandboxJSON{
		s.Index, s.Name, s.SandboxID, s.Status, s.CreateError, s.PrepareError, s.ExitCode, s.CommandError,
		s.DurationMS, s.ItemsDone, s.ItemsFailed, s.Retired, s.Output, s.CollectNote, s.CollectError, s.AfterError,
		s.RunningTime(now).Seconds(), s.EstimatedUSD(now),
		s.TerminationReason, s.ReplacedBy, s.Replaces,
		s.Unsaved, s.FromRun,
	})
}

// UnmarshalJSON reads what MarshalJSON wrote, for showing a run from the history.
// It does not restore Box, Opts, the running time or the estimate.
func (s *Sandbox) UnmarshalJSON(data []byte) error {
	var j sandboxJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return err
	}
	*s = Sandbox{
		Member: &fanout.Member{
			Index: j.Index, Name: j.Name, SandboxID: j.SandboxID, Status: j.Status,
			CreateError: j.CreateError, AfterError: j.AfterError, Unsaved: j.Unsaved,
		},
		PrepareError: j.PrepareError,
		ExitCode:     j.ExitCode,
		CommandError: j.CommandError,
		DurationMS:   j.DurationMS,
		Ran:          j.ExitCode != nil || j.DurationMS > 0,
		ItemsDone:    j.ItemsDone,
		ItemsFailed:  j.ItemsFailed,
		Retired:      j.Retired,
		Output:       j.Output,
		CollectNote:  j.CollectNote,
		CollectError: j.CollectError,
		FromRun:      j.FromRun,

		TerminationReason: j.TerminationReason,
		ReplacedBy:        j.ReplacedBy,
		Replaces:          j.Replaces,
	}
	return nil
}

// Result is what a run did. Its JSON form is what `modalbox run --json`
// prints.
//
// If Options.Resume names a run in which everything had succeeded, nothing is
// run: RunID is empty and Count 0, and OK is set.
type Result struct {
	RunID       string `json:"run_id"`
	ParentRunID string `json:"parent_run_id,omitempty"` // the run that this one continues
	// Skipped counts the items, or without items the sandboxes, that had succeeded
	// before. They are in Items or Sandboxes, but not in Count or Estimate.
	Skipped        int               `json:"skipped,omitempty"`
	Mode           string            `json:"mode"`
	Command        []string          `json:"command"`
	Recipe         string            `json:"recipe,omitempty"`   // recipe name
	Prepared       *Prepared         `json:"prepared,omitempty"` // the recipe snapshot the run started from
	From           string            `json:"from,omitempty"`
	Image          string            `json:"image,omitempty"`
	Profile        string            `json:"profile"`
	GPU            string            `json:"gpu,omitempty"`
	Count          int               `json:"count"`
	After          string            `json:"after"`
	MaxRuntimeSecs int               `json:"max_runtime_secs"`
	TimeoutSecs    int               `json:"timeout_secs,omitempty"`
	Retries        int               `json:"retries,omitempty"`
	OutputPath     string            `json:"output_path"`
	CollectDir     string            `json:"collect_dir,omitempty"`
	LogDir         string            `json:"log_dir,omitempty"` // of the saved logs, if any
	Inputs         []Input           `json:"inputs,omitempty"`
	Tags           map[string]string `json:"tags"`
	EstHourlyUSD   float64           `json:"est_hourly_usd"`
	// Estimate covers every sandbox of the run, including the one that
	// prepared the recipe if this run had to.
	Estimate fanout.CostEstimate `json:"cost_estimate"`
	// BilledCostCommand reports what Modal billed for the run.
	BilledCostCommand string   `json:"billed_cost_command"`
	BilledCostNote    string   `json:"billed_cost_note"`
	Interrupted       bool     `json:"interrupted"`
	OK                bool     `json:"ok"`
	Problems          []string `json:"problems,omitempty"`
	// Sandboxes also has the replacements, each after the one it replaces, and
	// those with FromRun, so there can be more than Count.
	Sandboxes []*Sandbox     `json:"sandboxes"`
	Items     []*fanout.Item `json:"items,omitempty"`
}

// recovered reports whether the loss of s did no harm: another sandbox was created
// in its place, whose own entry says how that went, or the items were all done
// without one.
func (res *Result) recovered(s *Sandbox) bool {
	if s.ReplacedBy != "" {
		return true
	}
	if res.Mode != ModeItems || !s.end.ShouldReplaceWorker() {
		return false
	}
	for _, it := range res.Items {
		if it.Status != fanout.ItemDone && it.Status != fanout.ItemFailed {
			return false
		}
	}
	return true
}

// problems lists everything that makes the run exit non-zero.
func (res *Result) problems() []string {
	var problems []string
	if res.Interrupted {
		problems = append(problems, "interrupted")
	}
	if res.Prepared != nil {
		problems = append(problems, res.Prepared.problems()...)
	}
	for _, s := range res.Sandboxes {
		if s.FromRun != "" {
			continue // it was the other run's to report
		}
		if s.CreateError != "" {
			problems = append(problems, fmt.Sprintf("%s: create failed (%s)", s.Name, s.CreateError))
			continue
		}
		recovered := res.recovered(s)
		switch {
		case recovered:
		case s.PrepareError != "":
			problems = append(problems, fmt.Sprintf("%s: prepare failed (%s)", s.Name, s.PrepareError))
		case s.CommandError != "":
			problems = append(problems, fmt.Sprintf("%s: %s", s.Name, s.CommandError))
		case s.ExitCode != nil && *s.ExitCode != 0:
			problems = append(problems, fmt.Sprintf("%s: exit %d", s.Name, *s.ExitCode))
		}
		if s.Retired != "" && !recovered {
			problems = append(problems, fmt.Sprintf("%s: stopped taking items (%s)", s.Name, s.Retired))
		}
		problems = appendMemberAfterProblems(problems, s.Member, s.CollectError, res.After)
	}
	for _, it := range res.Items {
		switch it.Status {
		case fanout.ItemFailed:
			what := "failed"
			if a := it.LastAttempt(); a != nil && a.ExitCode != nil && a.TerminationReason == "" {
				what = fmt.Sprintf("exit %d", *a.ExitCode)
			} else if a != nil && a.Error != "" {
				what = a.Error
			}
			problems = append(problems, fmt.Sprintf("item #%d %q: %s after %s", it.Index, it.Value, what, fanout.Plural(len(it.Attempts), "attempt", "attempts")))
		case fanout.ItemNotRun:
			why := "no sandbox left to run it"
			if a := it.LastAttempt(); a != nil && a.TerminationReason != "" {
				why += "; the last one ended: " + a.Error
			}
			problems = append(problems, fmt.Sprintf("item #%d %q: not run (%s)", it.Index, it.Value, why))
		}
		if it.CollectError != "" {
			problems = append(problems, fmt.Sprintf("item #%d: collect failed (%s)", it.Index, it.CollectError))
		}
	}
	return problems
}

// appendMemberAfterProblems adds what went wrong with a sandbox after its
// command: collecting its output and applying --after.
func appendMemberAfterProblems(problems []string, m *fanout.Member, collectErr, after string) []string {
	if collectErr != "" {
		problems = append(problems, fmt.Sprintf("%s: collect failed (%s)", m.Name, collectErr))
	}
	if m.Unsaved != nil {
		problems = append(problems, m.Unsaved.Problem(m))
	} else if m.LostOutput != nil {
		problems = append(problems, m.LostOutput.LostProblem(m))
	}
	if m.AfterError != "" && m.Unsaved != nil {
		problems = append(problems, fmt.Sprintf("%s: pausing it failed (%s)", m.Name, m.AfterError))
	} else if m.AfterError != "" {
		problems = append(problems, fmt.Sprintf("%s: --after %s failed (%s)", m.Name, after, m.AfterError))
	}
	return problems
}

// commandSummary renders argv on one line for progress output.
func commandSummary(argv []string) string {
	return truncate(strings.Join(strings.Fields(strings.Join(argv, " ")), " "), 120)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
