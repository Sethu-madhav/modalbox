package types

import (
	"context"
	"errors"
	"time"
)

// ErrRunNotFound is returned by RunStore for an id it has no record of.
var ErrRunNotFound = errors.New("run not found")

// RunStatus is the state of a run on record.
type RunStatus string

const (
	// RunStatusRunning is also what a run keeps whose process was killed before
	// it could save the end.
	RunStatusRunning RunStatus = "running"
	RunStatusOK      RunStatus = "ok"
	RunStatusFailed  RunStatus = "failed"
	// RunStatusInterrupted is saved as soon as the run is told to stop.
	RunStatusInterrupted RunStatus = "interrupted"
)

// RunItemCollecting is the status of an item whose command is over for good and
// whose output is still being copied. It exists only on record: an item saved as
// done has its output, unless CollectError is set. The other values are those of
// fanout.Item.
const RunItemCollecting = "collecting"

// RunSpec is what a run was asked to do: enough to show it, and to start it
// again. Paths are as the user gave them; relative ones are below LocalDir.
//
// It never holds the values of environment variables, only the path of the file
// they came from. Secrets are names of Modal secrets.
type RunSpec struct {
	Mode    string   `json:"mode"`
	Command []string `json:"command"`
	// BatchCommand is set when Command came from the recipe's [batch] section.
	BatchCommand bool   `json:"batch_command,omitempty"`
	Recipe       string `json:"recipe,omitempty"` // name or path
	SkipSetup    bool   `json:"skip_setup,omitempty"`
	From         string `json:"from,omitempty"`
	// Image is what the sandboxes really started from: the snapshot of From or of
	// the prepared recipe, or the image asked for. It is empty for the default
	// image and for one that a recipe describes. If set, it pins what From and
	// Recipe meant at the time.
	Image   string            `json:"image,omitempty"`
	Profile string            `json:"profile"`
	GPU     string            `json:"gpu,omitempty"`
	Idle    string            `json:"idle,omitempty"`
	Secrets []string          `json:"secrets,omitempty"`
	Volumes []VolumeMount     `json:"volumes,omitempty"`
	EnvFile string            `json:"env_file,omitempty"`
	Ports   []string          `json:"ports,omitempty"`
	Tags    map[string]string `json:"tags,omitempty"`
	Count   int               `json:"count"`
	// Indexes are the sandboxes that the run creates, if not all Count of them:
	// one that continues a run without items leaves out those that succeeded.
	Indexes  []int      `json:"indexes,omitempty"`
	BaseName string     `json:"base_name"`
	Parallel int        `json:"parallel"`
	Retries  int        `json:"retries,omitempty"`
	Inputs   []RunInput `json:"inputs,omitempty"`
	// CollectBaseDir is --collect; CollectDir is the run's own directory below
	// it, as an absolute path.
	CollectBaseDir string   `json:"collect_base_dir,omitempty"`
	CollectDir     string   `json:"collect_dir,omitempty"`
	OutputPath     string   `json:"output_path"`
	Workdir        string   `json:"workdir"` // in the sandbox
	After          string   `json:"after"`
	TimeoutSecs    int      `json:"timeout_secs,omitempty"`
	MaxRuntimeSecs int      `json:"max_runtime_secs"`
	Items          []string `json:"items,omitempty"`
	// LocalDir is the directory modalbox was started in.
	LocalDir string `json:"local_dir,omitempty"`
}

// RunInput is a local file or directory and where it goes in the sandbox.
type RunInput struct {
	Local  string `json:"local"`
	Remote string `json:"remote"`
}

// RunRecord is one run on record.
type RunRecord struct {
	ID string `json:"run_id"`
	// ParentRunID is the run that this one continues.
	ParentRunID string    `json:"parent_run_id,omitempty"`
	Mode        string    `json:"mode"`
	Status      RunStatus `json:"status"`
	Recipe      string    `json:"recipe,omitempty"` // its name, also if it came from a file
	Profile     string    `json:"profile"`
	GPU         string    `json:"gpu,omitempty"`
	From        string    `json:"from,omitempty"`
	Image       string    `json:"image,omitempty"`
	Command     []string  `json:"command"`
	Spec        *RunSpec  `json:"spec,omitempty"`
	CollectDir  string    `json:"collect_dir,omitempty"` // absolute
	LogDir      string    `json:"log_dir,omitempty"`     // absolute; "" if no logs were saved

	// SandboxesCount is how many the run creates itself.
	SandboxesCount int `json:"sandboxes_count"`
	ItemsTotal     int `json:"items_total,omitempty"`
	// ItemsDone counts items that succeeded and whose output, if it was to be
	// collected, was copied. ItemsFailed counts those that failed in either way.
	ItemsDone   int      `json:"items_done,omitempty"`
	ItemsFailed int      `json:"items_failed,omitempty"`
	EstUSD      float64  `json:"est_usd"`
	Interrupted bool     `json:"interrupted"`
	OK          bool     `json:"ok"`
	Problems    []string `json:"problems,omitempty"`
	// ResultJSON is the batch.Result of a finished run.
	ResultJSON string    `json:"-"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"` // zero until the end is saved
}

// RunItemRecord is one work item of a run on record.
type RunItemRecord struct {
	RunID  string `json:"run_id"`
	Index  int    `json:"index"`
	Value  string `json:"item"`
	Status string `json:"status"`
	// AttemptsJSON is a list of fanout.Attempt.
	AttemptsJSON string    `json:"-"`
	Output       string    `json:"output,omitempty"` // absolute
	CollectNote  string    `json:"collect_note,omitempty"`
	CollectError string    `json:"collect_error,omitempty"`
	LogFile      string    `json:"log_file,omitempty"` // below LogDir, with forward slashes
	UpdatedAt    time.Time `json:"updated_at"`
}

// RunStore is implemented by stores that keep a history of runs. It is separate
// from Store, and optional.
type RunStore interface {
	// CreateRun adds a run. It fails if there is one with the same id.
	CreateRun(ctx context.Context, run *RunRecord) error
	// UpdateRun replaces the record of a run.
	UpdateRun(ctx context.Context, run *RunRecord) error
	GetRun(ctx context.Context, id string) (*RunRecord, error)
	// ListRuns returns the newest limit runs, or all if limit is not positive,
	// newest first. Spec and ResultJSON, which can be large, are left empty.
	ListRuns(ctx context.Context, limit int) ([]*RunRecord, error)
	// UpsertRunItem adds an item or replaces its record.
	UpsertRunItem(ctx context.Context, item *RunItemRecord) error
	// ListRunItems returns the items of a run in their order.
	ListRunItems(ctx context.Context, runID string) ([]*RunItemRecord, error)
}
