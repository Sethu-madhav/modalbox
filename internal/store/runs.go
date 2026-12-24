package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var _ types.RunStore = (*SQLiteStore)(nil)

const createRunsSQL = `
CREATE TABLE IF NOT EXISTS runs (
	id TEXT PRIMARY KEY,
	parent_run_id TEXT NOT NULL DEFAULT '',
	mode TEXT NOT NULL,
	status TEXT NOT NULL,
	recipe TEXT NOT NULL DEFAULT '',
	profile TEXT NOT NULL DEFAULT '',
	gpu TEXT NOT NULL DEFAULT '',
	from_source TEXT NOT NULL DEFAULT '',
	image TEXT NOT NULL DEFAULT '',
	command_json TEXT NOT NULL DEFAULT '[]',
	spec_json TEXT NOT NULL DEFAULT '',
	collect_dir TEXT NOT NULL DEFAULT '',
	log_dir TEXT NOT NULL DEFAULT '',
	sandboxes_count INTEGER NOT NULL DEFAULT 0,
	items_total INTEGER NOT NULL DEFAULT 0,
	items_done INTEGER NOT NULL DEFAULT 0,
	items_failed INTEGER NOT NULL DEFAULT 0,
	est_usd REAL NOT NULL DEFAULT 0,
	interrupted INTEGER NOT NULL DEFAULT 0,
	ok INTEGER NOT NULL DEFAULT 0,
	problems_json TEXT NOT NULL DEFAULT '[]',
	result_json TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL,
	finished_at TEXT NOT NULL DEFAULT ''
);`

const createRunItemsSQL = `
CREATE TABLE IF NOT EXISTS run_items (
	run_id TEXT NOT NULL,
	item_index INTEGER NOT NULL,
	value TEXT NOT NULL,
	status TEXT NOT NULL,
	attempts_json TEXT NOT NULL DEFAULT '[]',
	output TEXT NOT NULL DEFAULT '',
	collect_note TEXT NOT NULL DEFAULT '',
	collect_error TEXT NOT NULL DEFAULT '',
	log_file TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, item_index)
);`

// runColumns and runItemColumns are for columns added after the tables first
// existed. There are none yet. A new one also goes into the CREATE TABLE.
var (
	runColumns     []struct{ name, ddl string }
	runItemColumns []struct{ name, ddl string }
)

var runIndexesSQL = []string{
	`CREATE INDEX IF NOT EXISTS idx_runs_started_at ON runs (started_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_run_items_run_id ON run_items (run_id, item_index);`,
}

// migrateRuns creates the tables of the run history.
func (s *SQLiteStore) migrateRuns() error {
	for _, table := range []struct {
		name, ddl string
		columns   []struct{ name, ddl string }
	}{
		{"runs", createRunsSQL, runColumns},
		{"run_items", createRunItemsSQL, runItemColumns},
	} {
		if _, err := s.db.Exec(table.ddl); err != nil {
			return fmt.Errorf("create %s table: %w", table.name, err)
		}
		for _, col := range table.columns {
			if err := s.addColumn(table.name, col.name, col.ddl); err != nil {
				return err
			}
		}
	}
	for _, ddl := range runIndexesSQL {
		if _, err := s.db.Exec(ddl); err != nil {
			return fmt.Errorf("create run history index: %w", err)
		}
	}
	return nil
}

// sortableTime is formatTime with a fixed number of digits, so that the order of
// the strings is the order in time.
func sortableTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
}

func checkRun(run *types.RunRecord) error {
	if run == nil || strings.TrimSpace(run.ID) == "" {
		return fmt.Errorf("%w: run ID is required", types.ErrInvalidConfig)
	}
	return nil
}

// runColumnNames are all columns but the id, in the order of runValues.
var runColumnNames = []string{
	"parent_run_id", "mode", "status", "recipe", "profile", "gpu", "from_source", "image", "command_json", "spec_json",
	"collect_dir", "log_dir", "sandboxes_count", "items_total", "items_done", "items_failed", "est_usd", "interrupted", "ok",
	"problems_json", "result_json", "started_at", "finished_at",
}

func runValues(run *types.RunRecord) ([]any, error) {
	command, err := marshalStringSlice("command", run.Command)
	if err != nil {
		return nil, err
	}
	problems, err := marshalStringSlice("problems", run.Problems)
	if err != nil {
		return nil, err
	}
	spec := ""
	if run.Spec != nil {
		data, err := json.Marshal(run.Spec)
		if err != nil {
			return nil, fmt.Errorf("marshal spec: %w", err)
		}
		spec = string(data)
	}
	return []any{
		run.ParentRunID, run.Mode, string(run.Status), run.Recipe, run.Profile, run.GPU, run.From, run.Image, command, spec,
		run.CollectDir, run.LogDir, run.SandboxesCount, run.ItemsTotal, run.ItemsDone, run.ItemsFailed, run.EstUSD, run.Interrupted, run.OK,
		problems, run.ResultJSON, sortableTime(run.StartedAt), formatOptionalTime(run.FinishedAt),
	}, nil
}

// CreateRun implements types.RunStore. A zero StartedAt becomes now.
func (s *SQLiteStore) CreateRun(ctx context.Context, run *types.RunRecord) error {
	if err := checkRun(run); err != nil {
		return err
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = time.Now().UTC()
	}
	values, err := runValues(run)
	if err != nil {
		return fmt.Errorf("create run %s: %w", run.ID, err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO runs (id, `+strings.Join(runColumnNames, ", ")+`)
VALUES (?`+strings.Repeat(", ?", len(runColumnNames))+`);`, append([]any{run.ID}, values...)...)
	switch {
	case err == nil:
		return nil
	case isUniqueConstraintError(err):
		return fmt.Errorf("run %s already exists", run.ID)
	}
	return fmt.Errorf("create run %s: %w", run.ID, err)
}

// UpdateRun implements types.RunStore.
func (s *SQLiteStore) UpdateRun(ctx context.Context, run *types.RunRecord) error {
	if err := checkRun(run); err != nil {
		return err
	}
	values, err := runValues(run)
	if err != nil {
		return fmt.Errorf("update run %s: %w", run.ID, err)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET `+strings.Join(runColumnNames, " = ?, ")+` = ? WHERE id = ?;`, append(values, run.ID)...)
	if err != nil {
		return fmt.Errorf("update run %s: %w", run.ID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("update run %s: %w", run.ID, err)
	} else if n == 0 {
		return fmt.Errorf("%w: %s", types.ErrRunNotFound, run.ID)
	}
	return nil
}

func selectRunSQL(spec, result string) string {
	cols := strings.Join(runColumnNames, ", ")
	cols = strings.Replace(cols, "spec_json", spec, 1)
	cols = strings.Replace(cols, "result_json", result, 1)
	return `SELECT id, ` + cols + ` FROM runs `
}

// GetRun implements types.RunStore.
func (s *SQLiteStore) GetRun(ctx context.Context, id string) (*types.RunRecord, error) {
	run, err := scanRun(s.db.QueryRowContext(ctx, selectRunSQL("spec_json", "result_json")+`WHERE id = ?;`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", types.ErrRunNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("get run %s: %w", id, err)
	}
	return run, nil
}

// ListRuns implements types.RunStore.
func (s *SQLiteStore) ListRuns(ctx context.Context, limit int) ([]*types.RunRecord, error) {
	if limit <= 0 {
		limit = -1 // none, for SQLite
	}
	rows, err := s.db.QueryContext(ctx, selectRunSQL("''", "''")+`ORDER BY started_at DESC, rowid DESC LIMIT ?;`, limit)
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	defer rows.Close()
	var out []*types.RunRecord
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func scanRun(r rowScanner) (*types.RunRecord, error) {
	var run types.RunRecord
	var command, spec, problems, started, finished string
	if err := r.Scan(&run.ID, &run.ParentRunID, &run.Mode, &run.Status, &run.Recipe, &run.Profile, &run.GPU, &run.From, &run.Image, &command, &spec,
		&run.CollectDir, &run.LogDir, &run.SandboxesCount, &run.ItemsTotal, &run.ItemsDone, &run.ItemsFailed, &run.EstUSD, &run.Interrupted, &run.OK,
		&problems, &run.ResultJSON, &started, &finished); err != nil {
		return nil, err
	}
	var err error
	if run.Command, err = unmarshalStringSlice(command); err != nil {
		return nil, fmt.Errorf("decode command_json of run %s: %w", run.ID, err)
	}
	if run.Problems, err = unmarshalStringSlice(problems); err != nil {
		return nil, fmt.Errorf("decode problems_json of run %s: %w", run.ID, err)
	}
	if spec != "" {
		if err := json.Unmarshal([]byte(spec), &run.Spec); err != nil {
			return nil, fmt.Errorf("decode spec_json of run %s: %w", run.ID, err)
		}
	}
	if run.StartedAt, err = parseTime(started); err != nil {
		return nil, fmt.Errorf("parse started_at of run %s: %w", run.ID, err)
	}
	if run.FinishedAt, err = parseTime(finished); err != nil {
		return nil, fmt.Errorf("parse finished_at of run %s: %w", run.ID, err)
	}
	return &run, nil
}

// UpsertRunItem implements types.RunStore. A zero UpdatedAt becomes now.
func (s *SQLiteStore) UpsertRunItem(ctx context.Context, item *types.RunItemRecord) error {
	if item == nil || strings.TrimSpace(item.RunID) == "" {
		return fmt.Errorf("%w: run ID of an item is required", types.ErrInvalidConfig)
	}
	attempts, updated := item.AttemptsJSON, item.UpdatedAt
	if attempts == "" {
		attempts = "[]"
	}
	if updated.IsZero() {
		updated = time.Now()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO run_items (run_id, item_index, value, status, attempts_json, output, collect_note, collect_error, log_file, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (run_id, item_index) DO UPDATE SET
	value = excluded.value, status = excluded.status, attempts_json = excluded.attempts_json, output = excluded.output,
	collect_note = excluded.collect_note, collect_error = excluded.collect_error, log_file = excluded.log_file, updated_at = excluded.updated_at;`,
		item.RunID, item.Index, item.Value, item.Status, attempts, item.Output, item.CollectNote, item.CollectError, item.LogFile, formatTime(updated))
	if err != nil {
		return fmt.Errorf("save item #%d of run %s: %w", item.Index, item.RunID, err)
	}
	return nil
}

// ListRunItems implements types.RunStore.
func (s *SQLiteStore) ListRunItems(ctx context.Context, runID string) ([]*types.RunItemRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT run_id, item_index, value, status, attempts_json, output, collect_note, collect_error, log_file, updated_at
FROM run_items WHERE run_id = ? ORDER BY item_index ASC;`, runID)
	if err != nil {
		return nil, fmt.Errorf("list items of run %s: %w", runID, err)
	}
	defer rows.Close()
	var out []*types.RunItemRecord
	for rows.Next() {
		var it types.RunItemRecord
		var updated string
		if err := rows.Scan(&it.RunID, &it.Index, &it.Value, &it.Status, &it.AttemptsJSON, &it.Output, &it.CollectNote, &it.CollectError, &it.LogFile, &updated); err != nil {
			return nil, fmt.Errorf("scan item of run %s: %w", runID, err)
		}
		if it.UpdatedAt, err = parseTime(updated); err != nil {
			return nil, fmt.Errorf("parse updated_at of item #%d of run %s: %w", it.Index, runID, err)
		}
		out = append(out, &it)
	}
	return out, rows.Err()
}
