package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modalbox/internal/types"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const defaultEventLimit = 50

// Compile-time check that SQLiteStore implements types.Store.
var _ types.Store = (*SQLiteStore)(nil)

// SQLiteStore persists modalbox boxes and lifecycle events in a local SQLite database.
type SQLiteStore struct {
	db *sql.DB
}

// Open opens (or creates) a SQLite database at dbPath, applies recommended
// pragmas, and runs idempotent schema migrations. Use ":memory:" for an
// ephemeral in-memory database.
func Open(dbPath string) (*SQLiteStore, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("%w: database path is required", types.ErrInvalidConfig)
	}

	isMemory := isMemoryDSN(dbPath)
	filePath := sqliteFilePath(dbPath)
	if !isMemory && filePath != "" {
		dir := filepath.Dir(filePath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create sqlite directory %s: %w", dir, err)
			}
		}
		if f, err := os.OpenFile(filePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600); err == nil {
			_ = f.Close()
		} else if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("create sqlite file %s: %w", filePath, err)
		}
	}

	openDSN := sqliteOpenDSN(dbPath, isMemory)
	db, err := sql.Open("sqlite", openDSN)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}

	// Serialize SQLite access through a single connection to keep :memory:
	// databases alive across queries and avoid SQLITE_BUSY under concurrent
	// writes.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := retryOnSQLiteBusy(func() error { return db.Ping() }); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %s: %w", dbPath, err)
	}

	if err := retryOnSQLiteBusy(func() error { return applyPragmas(db, isMemory) }); err != nil {
		_ = db.Close()
		return nil, err
	}

	s := &SQLiteStore{db: db}
	if err := retryOnSQLiteBusy(func() error { return s.migrate() }); err != nil {
		_ = db.Close()
		return nil, err
	}

	if !isMemory && filePath != "" {
		if err := os.Chmod(filePath, 0o600); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("chmod sqlite db %s: %w", filePath, err)
		}
		_ = os.Chmod(filePath+"-wal", 0o600)
		_ = os.Chmod(filePath+"-shm", 0o600)
	}

	return s, nil
}

func isMemoryDSN(dsn string) bool {
	lower := strings.ToLower(strings.TrimSpace(dsn))
	return lower == ":memory:" ||
		strings.HasPrefix(lower, "file::memory:") ||
		strings.Contains(lower, "mode=memory")
}

func sqliteFilePath(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	if isMemoryDSN(trimmed) {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "file:") {
		pathPart := trimmed[len("file:"):]
		if idx := strings.IndexByte(pathPart, '?'); idx >= 0 {
			pathPart = pathPart[:idx]
		}
		return strings.TrimSpace(pathPart)
	}
	return trimmed
}

func sqliteOpenDSN(dbPath string, isMemory bool) string {
	trimmed := strings.TrimSpace(dbPath)
	if isMemory {
		return trimmed
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "file:") {
		if strings.Contains(strings.ToLower(trimmed), "busy_timeout") {
			return trimmed
		}
		sep := "?"
		if strings.Contains(trimmed, "?") {
			sep = "&"
		}
		return trimmed + sep + "_pragma=busy_timeout(5000)"
	}
	// Encode plain filesystem paths as a SQLite file URI with busy_timeout set
	// at connection-open time so Ping() and WAL setup never race with busy_timeout=0.
	escaped := (&url.URL{Path: trimmed}).EscapedPath()
	return "file:" + escaped + "?_pragma=busy_timeout(5000)"
}

func retryOnSQLiteBusy(fn func() error) error {
	deadline := time.Now().Add(5 * time.Second)
	delay := 10 * time.Millisecond
	for {
		err := fn()
		if err == nil || !isBusyError(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(delay)
		if delay < 100*time.Millisecond {
			delay *= 2
		}
	}
}

func isBusyError(err error) bool {
	if err == nil {
		return false
	}
	var sqlErr *sqlite.Error
	if errors.As(err, &sqlErr) {
		code := sqlErr.Code()
		if code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED || code == sqlite3.SQLITE_BUSY_SNAPSHOT || code == sqlite3.SQLITE_BUSY_RECOVERY {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "database is locked")
}

func applyPragmas(db *sql.DB, isMemory bool) error {
	// Configure busy_timeout BEFORE journal_mode=WAL so concurrent process
	// opens wait instead of failing with SQLITE_BUSY during WAL setup.
	if _, err := db.Exec(`PRAGMA busy_timeout=5000;`); err != nil {
		return fmt.Errorf("apply sqlite pragma %q: %w", `PRAGMA busy_timeout=5000;`, err)
	}
	if !isMemory {
		if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
			return fmt.Errorf("enable sqlite WAL mode: %w", err)
		}
	}
	pragmas := []string{
		`PRAGMA foreign_keys=ON;`,
		`PRAGMA synchronous=NORMAL;`,
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return fmt.Errorf("apply sqlite pragma %q: %w", p, err)
		}
	}
	return nil
}

func (s *SQLiteStore) migrate() error {
	const createBoxesSQL = `
CREATE TABLE IF NOT EXISTS boxes (
	name TEXT PRIMARY KEY,
	sandbox_id TEXT NOT NULL,
	profile TEXT NOT NULL,
	runtime TEXT NOT NULL,
	gpu TEXT NOT NULL DEFAULT '',
	idle_secs INTEGER NOT NULL,
	session_secs INTEGER NOT NULL,
	encrypted_port INTEGER NOT NULL,
	tunnel_url TEXT NOT NULL DEFAULT '',
	auth_token TEXT NOT NULL DEFAULT '',
	services_json TEXT NOT NULL DEFAULT '[]',
	secrets_json TEXT NOT NULL DEFAULT '[]',
	status TEXT NOT NULL,
	snapshot_image_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	last_active_at TEXT NOT NULL
);`

	if _, err := s.db.Exec(createBoxesSQL); err != nil {
		return fmt.Errorf("create boxes table: %w", err)
	}

	hasSnapshotCol, err := s.tableHasColumn("boxes", "snapshot_image_id")
	if err != nil {
		return err
	}
	if !hasSnapshotCol {
		if _, err := s.db.Exec(`ALTER TABLE boxes ADD COLUMN snapshot_image_id TEXT NOT NULL DEFAULT '';`); err != nil {
			return fmt.Errorf("add snapshot_image_id column to boxes: %w", err)
		}
	}

	hasSecretsCol, err := s.tableHasColumn("boxes", "secrets_json")
	if err != nil {
		return err
	}
	if !hasSecretsCol {
		if _, err := s.db.Exec(`ALTER TABLE boxes ADD COLUMN secrets_json TEXT NOT NULL DEFAULT '[]';`); err != nil {
			return fmt.Errorf("add secrets_json column to boxes: %w", err)
		}
	}

	const createEventsSQL = `
CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	box_name TEXT NOT NULL,
	event TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);`

	if _, err := s.db.Exec(createEventsSQL); err != nil {
		return fmt.Errorf("create events table: %w", err)
	}

	const createEventsIndexSQL = `
CREATE INDEX IF NOT EXISTS idx_events_box_name_created_at
	ON events (box_name, created_at DESC);`

	if _, err := s.db.Exec(createEventsIndexSQL); err != nil {
		return fmt.Errorf("create events index: %w", err)
	}

	return nil
}

func (s *SQLiteStore) tableHasColumn(table, column string) (bool, error) {
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s);`, table))
	if err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); err != nil {
			return false, fmt.Errorf("scan table_info for %s: %w", table, err)
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate table_info for %s: %w", table, err)
	}
	return false, nil
}

// CreateBox inserts a new box record. Returns types.ErrBoxExists on primary key conflict.
func (s *SQLiteStore) CreateBox(ctx context.Context, box *types.Box) error {
	if box == nil {
		return fmt.Errorf("%w: box must not be nil", types.ErrInvalidConfig)
	}
	if strings.TrimSpace(box.Name) == "" {
		return fmt.Errorf("%w: box name must not be empty", types.ErrInvalidConfig)
	}

	now := time.Now().UTC()
	createdAt := box.CreatedAt.UTC()
	if box.CreatedAt.IsZero() {
		createdAt = now
	}
	lastActiveAt := box.LastActiveAt.UTC()
	if box.LastActiveAt.IsZero() {
		lastActiveAt = createdAt
	}

	servicesJSON, err := marshalStringSlice("services", box.Services)
	if err != nil {
		return err
	}
	secretsJSON, err := marshalStringSlice("secrets", box.Secrets)
	if err != nil {
		return err
	}

	const query = `
INSERT INTO boxes (
	name, sandbox_id, profile, runtime, gpu,
	idle_secs, session_secs, encrypted_port, tunnel_url, auth_token,
	services_json, secrets_json, status, snapshot_image_id, created_at, last_active_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`

	_, err = s.db.ExecContext(
		ctx,
		query,
		box.Name,
		box.SandboxID,
		string(box.Profile),
		string(box.Runtime),
		box.GPU,
		box.IdleSecs,
		box.SessionSecs,
		box.EncryptedPort,
		box.TunnelURL,
		box.AuthToken,
		servicesJSON,
		secretsJSON,
		string(box.Status),
		box.SnapshotImageID,
		formatTime(createdAt),
		formatTime(lastActiveAt),
	)
	if err != nil {
		if isUniqueConstraintError(err) {
			return fmt.Errorf("%w: %s", types.ErrBoxExists, box.Name)
		}
		return fmt.Errorf("insert box %q: %w", box.Name, err)
	}
	return nil
}

// GetBox retrieves a single box by name. Returns types.ErrBoxNotFound when missing.
func (s *SQLiteStore) GetBox(ctx context.Context, name string) (*types.Box, error) {
	const query = `
SELECT
	name, sandbox_id, profile, runtime, gpu,
	idle_secs, session_secs, encrypted_port, tunnel_url, auth_token,
	services_json, secrets_json, status, snapshot_image_id, created_at, last_active_at
FROM boxes
WHERE name = ?;`

	row := s.db.QueryRowContext(ctx, query, name)
	box, err := scanBox(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", types.ErrBoxNotFound, name)
		}
		return nil, fmt.Errorf("get box %q: %w", name, err)
	}
	return box, nil
}

// ListBoxes returns all boxes ordered alphabetically by name.
func (s *SQLiteStore) ListBoxes(ctx context.Context) ([]*types.Box, error) {
	const query = `
SELECT
	name, sandbox_id, profile, runtime, gpu,
	idle_secs, session_secs, encrypted_port, tunnel_url, auth_token,
	services_json, secrets_json, status, snapshot_image_id, created_at, last_active_at
FROM boxes
ORDER BY name ASC;`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list boxes: %w", err)
	}
	defer rows.Close()

	boxes := make([]*types.Box, 0)
	for rows.Next() {
		box, err := scanBox(rows)
		if err != nil {
			return nil, fmt.Errorf("scan box: %w", err)
		}
		boxes = append(boxes, box)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate boxes: %w", err)
	}
	return boxes, nil
}

// UpdateBox updates all mutable fields of an existing box. Returns types.ErrBoxNotFound if missing.
func (s *SQLiteStore) UpdateBox(ctx context.Context, box *types.Box) error {
	if box == nil {
		return fmt.Errorf("%w: box must not be nil", types.ErrInvalidConfig)
	}

	servicesJSON, err := marshalStringSlice("services", box.Services)
	if err != nil {
		return err
	}
	secretsJSON, err := marshalStringSlice("secrets", box.Secrets)
	if err != nil {
		return err
	}

	createdAt := box.CreatedAt.UTC()
	if box.CreatedAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	lastActiveAt := box.LastActiveAt.UTC()
	if box.LastActiveAt.IsZero() {
		lastActiveAt = time.Now().UTC()
	}

	const query = `
UPDATE boxes SET
	sandbox_id = ?,
	profile = ?,
	runtime = ?,
	gpu = ?,
	idle_secs = ?,
	session_secs = ?,
	encrypted_port = ?,
	tunnel_url = ?,
	auth_token = ?,
	services_json = ?,
	secrets_json = ?,
	status = ?,
	snapshot_image_id = ?,
	created_at = ?,
	last_active_at = ?
WHERE name = ?;`

	res, err := s.db.ExecContext(
		ctx,
		query,
		box.SandboxID,
		string(box.Profile),
		string(box.Runtime),
		box.GPU,
		box.IdleSecs,
		box.SessionSecs,
		box.EncryptedPort,
		box.TunnelURL,
		box.AuthToken,
		servicesJSON,
		secretsJSON,
		string(box.Status),
		box.SnapshotImageID,
		formatTime(createdAt),
		formatTime(lastActiveAt),
		box.Name,
	)
	if err != nil {
		return fmt.Errorf("update box %q: %w", box.Name, err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check updated rows for %q: %w", box.Name, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", types.ErrBoxNotFound, box.Name)
	}
	return nil
}

// UpdateBoxStatus updates a box's status and last_active_at timestamp.
// Returns types.ErrBoxNotFound if no box matches name.
func (s *SQLiteStore) UpdateBoxStatus(ctx context.Context, name string, status types.BoxStatus, lastActive time.Time) error {
	if lastActive.IsZero() {
		lastActive = time.Now().UTC()
	}

	const query = `UPDATE boxes SET status = ?, last_active_at = ? WHERE name = ?;`
	res, err := s.db.ExecContext(ctx, query, string(status), formatTime(lastActive), name)
	if err != nil {
		return fmt.Errorf("update status for box %q: %w", name, err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check updated status rows for %q: %w", name, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", types.ErrBoxNotFound, name)
	}
	return nil
}

// DeleteBox removes a box by name. Returns types.ErrBoxNotFound if missing.
func (s *SQLiteStore) DeleteBox(ctx context.Context, name string) error {
	const query = `DELETE FROM boxes WHERE name = ?;`
	res, err := s.db.ExecContext(ctx, query, name)
	if err != nil {
		return fmt.Errorf("delete box %q: %w", name, err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted rows for %q: %w", name, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", types.ErrBoxNotFound, name)
	}
	return nil
}

// LogEvent appends an audit lifecycle event for boxName.
func (s *SQLiteStore) LogEvent(ctx context.Context, boxName string, event types.EventType, detail string) error {
	const query = `INSERT INTO events (box_name, event, detail, created_at) VALUES (?, ?, ?, ?);`
	_, err := s.db.ExecContext(ctx, query, boxName, string(event), detail, formatTime(time.Now().UTC()))
	if err != nil {
		return fmt.Errorf("log event %q for %q: %w", event, boxName, err)
	}
	return nil
}

// ListEvents returns lifecycle events ordered newest first.
// When boxName is non-empty, events are filtered to that box.
// When limit <= 0, defaults to 50.
func (s *SQLiteStore) ListEvents(ctx context.Context, boxName string, limit int) ([]*types.Event, error) {
	if limit <= 0 {
		limit = defaultEventLimit
	}

	var (
		rows *sql.Rows
		err  error
	)

	if boxName != "" {
		const query = `
SELECT id, box_name, event, detail, created_at
FROM events
WHERE box_name = ?
ORDER BY created_at DESC, id DESC
LIMIT ?;`
		rows, err = s.db.QueryContext(ctx, query, boxName, limit)
	} else {
		const query = `
SELECT id, box_name, event, detail, created_at
FROM events
ORDER BY created_at DESC, id DESC
LIMIT ?;`
		rows, err = s.db.QueryContext(ctx, query, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()

	events := make([]*types.Event, 0)
	for rows.Next() {
		var (
			ev        types.Event
			eventStr  string
			createdAt string
		)
		if err := rows.Scan(&ev.ID, &ev.BoxName, &eventStr, &ev.Detail, &createdAt); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		ev.Event = types.EventType(eventStr)
		ts, err := parseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse event created_at %q: %w", createdAt, err)
		}
		ev.CreatedAt = ts
		events = append(events, &ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate events: %w", err)
	}
	return events, nil
}

// Close closes the underlying SQLite database connection.
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanBox(r rowScanner) (*types.Box, error) {
	var (
		box          types.Box
		profileStr   string
		runtimeStr   string
		servicesJSON string
		secretsJSON  string
		statusStr    string
		createdAtStr string
		lastActStr   string
	)

	err := r.Scan(
		&box.Name,
		&box.SandboxID,
		&profileStr,
		&runtimeStr,
		&box.GPU,
		&box.IdleSecs,
		&box.SessionSecs,
		&box.EncryptedPort,
		&box.TunnelURL,
		&box.AuthToken,
		&servicesJSON,
		&secretsJSON,
		&statusStr,
		&box.SnapshotImageID,
		&createdAtStr,
		&lastActStr,
	)
	if err != nil {
		return nil, err
	}

	box.Profile = types.ProfileName(profileStr)
	box.Runtime = types.Runtime(runtimeStr)
	box.Status = types.BoxStatus(statusStr)

	services, err := unmarshalStringSlice(servicesJSON)
	if err != nil {
		return nil, fmt.Errorf("decode services_json for %q: %w", box.Name, err)
	}
	box.Services = services

	secrets, err := unmarshalStringSlice(secretsJSON)
	if err != nil {
		return nil, fmt.Errorf("decode secrets_json for %q: %w", box.Name, err)
	}
	box.Secrets = secrets

	createdAt, err := parseTime(createdAtStr)
	if err != nil {
		return nil, fmt.Errorf("parse created_at for %q: %w", box.Name, err)
	}
	box.CreatedAt = createdAt

	lastActiveAt, err := parseTime(lastActStr)
	if err != nil {
		return nil, fmt.Errorf("parse last_active_at for %q: %w", box.Name, err)
	}
	box.LastActiveAt = lastActiveAt

	return &box, nil
}

func marshalStringSlice(field string, items []string) (string, error) {
	if items == nil {
		items = []string{}
	}
	data, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("marshal %s: %w", field, err)
	}
	return string(data), nil
}

func unmarshalStringSlice(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return []string{}, nil
	}
	var items []string
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, err
	}
	if items == nil {
		return []string{}, nil
	}
	return items, nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC(), nil
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC(), nil
	}
	if ts, err := time.Parse("2006-01-02 15:04:05", raw); err == nil {
		return ts.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q", raw)
}

func isUniqueConstraintError(err error) bool {
	var sqErr *sqlite.Error
	if errors.As(err, &sqErr) {
		switch sqErr.Code() {
		case sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY, sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT:
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "primary key constraint failed")
}
