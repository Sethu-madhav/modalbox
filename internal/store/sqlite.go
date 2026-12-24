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

	"github.com/Sethu-madhav/modalbox/internal/types"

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
	extra_ports_json TEXT NOT NULL DEFAULT '[]',
	tunnel_url TEXT NOT NULL DEFAULT '',
	tunnel_urls_json TEXT NOT NULL DEFAULT '{}',
	auth_token TEXT NOT NULL DEFAULT '',
	services_json TEXT NOT NULL DEFAULT '[]',
	secrets_json TEXT NOT NULL DEFAULT '[]',
	volumes_json TEXT NOT NULL DEFAULT '[]',
	repo_url TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	snapshot_image_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	last_active_at TEXT NOT NULL,
	gpu_granted TEXT NOT NULL DEFAULT '',
	tags_json TEXT NOT NULL DEFAULT '{}',
	source_image_id TEXT NOT NULL DEFAULT '',
	tags_rejected INTEGER NOT NULL DEFAULT 0,
	exit_snapshot_rejected INTEGER NOT NULL DEFAULT 0,
	revision INTEGER NOT NULL DEFAULT 1
);`

	if _, err := s.db.Exec(createBoxesSQL); err != nil {
		return fmt.Errorf("create boxes table: %w", err)
	}

	boxColumns := []struct {
		name string
		ddl  string
	}{
		{"snapshot_image_id", `ALTER TABLE boxes ADD COLUMN snapshot_image_id TEXT NOT NULL DEFAULT '';`},
		{"secrets_json", `ALTER TABLE boxes ADD COLUMN secrets_json TEXT NOT NULL DEFAULT '[]';`},
		{"extra_ports_json", `ALTER TABLE boxes ADD COLUMN extra_ports_json TEXT NOT NULL DEFAULT '[]';`},
		{"tunnel_urls_json", `ALTER TABLE boxes ADD COLUMN tunnel_urls_json TEXT NOT NULL DEFAULT '{}';`},
		{"volumes_json", `ALTER TABLE boxes ADD COLUMN volumes_json TEXT NOT NULL DEFAULT '[]';`},
		{"repo_url", `ALTER TABLE boxes ADD COLUMN repo_url TEXT NOT NULL DEFAULT '';`},
		{"gpu_granted", `ALTER TABLE boxes ADD COLUMN gpu_granted TEXT NOT NULL DEFAULT '';`},
		{"tags_json", `ALTER TABLE boxes ADD COLUMN tags_json TEXT NOT NULL DEFAULT '{}';`},
		{"source_image_id", `ALTER TABLE boxes ADD COLUMN source_image_id TEXT NOT NULL DEFAULT '';`},
		{"tags_rejected", `ALTER TABLE boxes ADD COLUMN tags_rejected INTEGER NOT NULL DEFAULT 0;`},
		{"exit_snapshot_rejected", `ALTER TABLE boxes ADD COLUMN exit_snapshot_rejected INTEGER NOT NULL DEFAULT 0;`},
		{"revision", `ALTER TABLE boxes ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;`},
	}
	for _, col := range boxColumns {
		if err := s.addColumn("boxes", col.name, col.ddl); err != nil {
			return err
		}
	}

	const createSnapshotsSQL = `
CREATE TABLE IF NOT EXISTS snapshots (
	id TEXT PRIMARY KEY,
	image_id TEXT NOT NULL,
	box_name TEXT NOT NULL DEFAULT '',
	note TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);`

	if _, err := s.db.Exec(createSnapshotsSQL); err != nil {
		return fmt.Errorf("create snapshots table: %w", err)
	}

	const createSnapshotsIndexSQL = `
CREATE INDEX IF NOT EXISTS idx_snapshots_box_name_created_at
	ON snapshots (box_name, created_at DESC);`

	if _, err := s.db.Exec(createSnapshotsIndexSQL); err != nil {
		return fmt.Errorf("create snapshots index: %w", err)
	}

	if _, err := s.db.Exec(createSnapshotImagesSQL); err != nil {
		return fmt.Errorf("create snapshot_images table: %w", err)
	}
	for _, col := range snapshotImageColumns {
		if err := s.addColumn("snapshot_images", col.name, col.ddl); err != nil {
			return err
		}
	}

	if err := s.migrateRuns(); err != nil {
		return err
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

// addColumn runs ddl unless table already has the column. Several processes can
// open an old database at once, so another one may add the column first.
func (s *SQLiteStore) addColumn(table, column, ddl string) error {
	if has, err := s.tableHasColumn(table, column); err != nil || has {
		return err
	}
	if _, err := s.db.Exec(ddl); err != nil {
		if has, checkErr := s.tableHasColumn(table, column); checkErr == nil && has {
			return nil
		}
		return fmt.Errorf("add %s column to %s: %w", column, table, err)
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
	extraPortsJSON, err := marshalIntSlice("extra_ports", box.ExtraPorts)
	if err != nil {
		return err
	}
	tunnelURLsJSON, err := marshalTunnelURLs(box.TunnelURLs)
	if err != nil {
		return err
	}
	volumesJSON, err := marshalVolumes(box.Volumes)
	if err != nil {
		return err
	}
	tagsJSON, err := marshalTags(box.Tags)
	if err != nil {
		return err
	}

	const query = `
INSERT INTO boxes (
	name, sandbox_id, profile, runtime, gpu,
	idle_secs, session_secs, encrypted_port, extra_ports_json,
	tunnel_url, tunnel_urls_json, auth_token,
	services_json, secrets_json, volumes_json, repo_url,
	status, snapshot_image_id, created_at, last_active_at,
	gpu_granted, tags_json, source_image_id,
	tags_rejected, exit_snapshot_rejected, revision
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`

	const initialRevision int64 = 1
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
		extraPortsJSON,
		box.TunnelURL,
		tunnelURLsJSON,
		box.AuthToken,
		servicesJSON,
		secretsJSON,
		volumesJSON,
		box.RepoURL,
		string(box.Status),
		box.SnapshotImageID,
		formatTime(createdAt),
		formatTime(lastActiveAt),
		box.GPUGranted,
		tagsJSON,
		box.SourceImageID,
		box.TagsRejected,
		box.ExitSnapshotRejected,
		initialRevision,
	)
	if err != nil {
		if isUniqueConstraintError(err) {
			return fmt.Errorf("%w: %s", types.ErrBoxExists, box.Name)
		}
		return fmt.Errorf("insert box %q: %w", box.Name, err)
	}
	box.Revision = initialRevision
	return nil
}

// GetBox retrieves a single box by name. Returns types.ErrBoxNotFound when missing.
func (s *SQLiteStore) GetBox(ctx context.Context, name string) (*types.Box, error) {
	const query = `
SELECT
	name, sandbox_id, profile, runtime, gpu,
	idle_secs, session_secs, encrypted_port, extra_ports_json,
	tunnel_url, tunnel_urls_json, auth_token,
	services_json, secrets_json, volumes_json, repo_url,
	status, snapshot_image_id, created_at, last_active_at,
	gpu_granted, tags_json, source_image_id,
	tags_rejected, exit_snapshot_rejected, revision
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
	if err := s.fillSnapshotInfo(ctx, box); err != nil {
		return nil, err
	}
	return box, nil
}

// ListBoxes returns all boxes ordered alphabetically by name.
func (s *SQLiteStore) ListBoxes(ctx context.Context) ([]*types.Box, error) {
	const query = `
SELECT
	name, sandbox_id, profile, runtime, gpu,
	idle_secs, session_secs, encrypted_port, extra_ports_json,
	tunnel_url, tunnel_urls_json, auth_token,
	services_json, secrets_json, volumes_json, repo_url,
	status, snapshot_image_id, created_at, last_active_at,
	gpu_granted, tags_json, source_image_id,
	tags_rejected, exit_snapshot_rejected, revision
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
	if err := s.fillSnapshotInfo(ctx, boxes...); err != nil {
		return nil, err
	}
	return boxes, nil
}

// UpdateBox implements types.Store. On success it advances box.Revision, so box
// can be changed and saved again.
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
	extraPortsJSON, err := marshalIntSlice("extra_ports", box.ExtraPorts)
	if err != nil {
		return err
	}
	tunnelURLsJSON, err := marshalTunnelURLs(box.TunnelURLs)
	if err != nil {
		return err
	}
	volumesJSON, err := marshalVolumes(box.Volumes)
	if err != nil {
		return err
	}
	tagsJSON, err := marshalTags(box.Tags)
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
	extra_ports_json = ?,
	tunnel_url = ?,
	tunnel_urls_json = ?,
	auth_token = ?,
	services_json = ?,
	secrets_json = ?,
	volumes_json = ?,
	repo_url = ?,
	status = ?,
	snapshot_image_id = ?,
	created_at = ?,
	last_active_at = ?,
	gpu_granted = ?,
	tags_json = ?,
	source_image_id = ?,
	tags_rejected = ?,
	exit_snapshot_rejected = ?,
	revision = revision + 1
WHERE name = ? AND revision = ? AND ` + sameBoxSQL + `;`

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
		extraPortsJSON,
		box.TunnelURL,
		tunnelURLsJSON,
		box.AuthToken,
		servicesJSON,
		secretsJSON,
		volumesJSON,
		box.RepoURL,
		string(box.Status),
		box.SnapshotImageID,
		formatTime(createdAt),
		formatTime(lastActiveAt),
		box.GPUGranted,
		tagsJSON,
		box.SourceImageID,
		box.TagsRejected,
		box.ExitSnapshotRejected,
		box.Name,
		box.Revision,
		box.SandboxID, box.AuthToken, box.AuthToken, formatTime(createdAt),
	)
	if err != nil {
		return fmt.Errorf("update box %q: %w", box.Name, err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check updated rows for %q: %w", box.Name, err)
	}
	if affected == 0 {
		return s.changedBoxError(ctx, box)
	}
	box.Revision++
	return nil
}

// sameBoxSQL is types.Box.SameBox for a row of boxes. Its parameters are the
// sandbox ID, the auth token twice, and the creation time.
const sameBoxSQL = `(
	(sandbox_id <> '' AND sandbox_id = ?) OR
	CASE WHEN auth_token <> '' AND ? <> '' THEN auth_token = ? ELSE created_at = ? END
)`

// changedBoxError says why an update of box matched no row.
func (s *SQLiteStore) changedBoxError(ctx context.Context, box *types.Box) error {
	cur, err := s.GetBox(ctx, box.Name)
	switch {
	case err != nil:
		return err
	case !cur.SameBox(box):
		return fmt.Errorf("%w: %s", types.ErrBoxNotFound, box.Name)
	}
	return fmt.Errorf("%w: %s (read at revision %d with sandbox %q and status %s, now %d with %q and %s)", types.ErrBoxConflict,
		box.Name, box.Revision, box.SandboxID, box.Status, cur.Revision, cur.SandboxID, cur.Status)
}

// UpdateBoxStatus implements types.Store. It does not advance the revision:
// callers hold no lock, and a pause or wake that is under way must still be able
// to save its result. If only the activity is new, the revision may also have
// advanced, since a snapshot saved meanwhile does not make that wrong.
func (s *SQLiteStore) UpdateBoxStatus(ctx context.Context, box *types.Box, status types.BoxStatus, lastActive time.Time) error {
	if box == nil || strings.TrimSpace(box.Name) == "" {
		return fmt.Errorf("%w: box and box name are required", types.ErrInvalidConfig)
	}
	if lastActive.IsZero() {
		lastActive = time.Now().UTC()
	}

	unchanged, seen := "revision = ?", any(box.Revision)
	if status == box.Status {
		unchanged, seen = "status = ?", string(box.Status)
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE boxes SET status = ?, last_active_at = ?
WHERE name = ? AND sandbox_id = ? AND `+unchanged+` AND `+sameBoxSQL+`;`,
		string(status), formatTime(lastActive),
		box.Name, box.SandboxID, seen,
		box.SandboxID, box.AuthToken, box.AuthToken, formatTime(box.CreatedAt))
	if err != nil {
		return fmt.Errorf("update status for box %q: %w", box.Name, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check updated status rows for %q: %w", box.Name, err)
	}
	if affected == 0 {
		return s.changedBoxError(ctx, box)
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

// CreateSnapshot persists a reusable snapshot record. Returns types.ErrSnapshotExists on primary key conflict.
func (s *SQLiteStore) CreateSnapshot(ctx context.Context, snap *types.Snapshot) error {
	if snap == nil {
		return fmt.Errorf("%w: snapshot must not be nil", types.ErrInvalidConfig)
	}
	id := strings.TrimSpace(snap.ID)
	imageID := strings.TrimSpace(snap.ImageID)
	if id == "" {
		id = imageID
	}
	if id == "" || imageID == "" {
		return fmt.Errorf("%w: snapshot id and image_id are required", types.ErrInvalidConfig)
	}
	createdAt := snap.CreatedAt.UTC()
	if snap.CreatedAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	const query = `
INSERT INTO snapshots (id, image_id, box_name, note, created_at)
VALUES (?, ?, ?, ?, ?);`
	if _, err := s.db.ExecContext(ctx, query, id, imageID, strings.TrimSpace(snap.BoxName), strings.TrimSpace(snap.Note), formatTime(createdAt)); err != nil {
		if isUniqueConstraintError(err) {
			return fmt.Errorf("%w: %s", types.ErrSnapshotExists, id)
		}
		return fmt.Errorf("insert snapshot %q: %w", id, err)
	}
	return nil
}

// GetSnapshot retrieves a snapshot by its ID or Modal image_id. Returns types.ErrSnapshotNotFound if missing.
func (s *SQLiteStore) GetSnapshot(ctx context.Context, idOrImageID string) (*types.Snapshot, error) {
	key := strings.TrimSpace(idOrImageID)
	if key == "" {
		return nil, fmt.Errorf("%w: empty snapshot key", types.ErrSnapshotNotFound)
	}
	const query = `
SELECT id, image_id, box_name, note, created_at
FROM snapshots
WHERE id = ? OR image_id = ?
ORDER BY CASE WHEN id = ? THEN 0 ELSE 1 END, created_at DESC
LIMIT 1;`

	var (
		snap      types.Snapshot
		createdAt string
	)
	err := s.db.QueryRowContext(ctx, query, key, key, key).Scan(
		&snap.ID,
		&snap.ImageID,
		&snap.BoxName,
		&snap.Note,
		&createdAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", types.ErrSnapshotNotFound, key)
		}
		return nil, fmt.Errorf("get snapshot %q: %w", key, err)
	}
	ts, err := parseTime(createdAt)
	if err != nil {
		return nil, fmt.Errorf("parse snapshot created_at %q: %w", createdAt, err)
	}
	snap.CreatedAt = ts
	if err := s.fillImageInfo(ctx, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

// ListSnapshots returns saved snapshots ordered newest first. When boxName is non-empty, filters to that box.
func (s *SQLiteStore) ListSnapshots(ctx context.Context, boxName string) ([]*types.Snapshot, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(boxName) != "" {
		const query = `
SELECT id, image_id, box_name, note, created_at
FROM snapshots
WHERE box_name = ?
ORDER BY created_at DESC, id ASC;`
		rows, err = s.db.QueryContext(ctx, query, strings.TrimSpace(boxName))
	} else {
		const query = `
SELECT id, image_id, box_name, note, created_at
FROM snapshots
ORDER BY created_at DESC, id ASC;`
		rows, err = s.db.QueryContext(ctx, query)
	}
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	defer rows.Close()

	snaps := make([]*types.Snapshot, 0)
	for rows.Next() {
		var (
			snap      types.Snapshot
			createdAt string
		)
		if err := rows.Scan(&snap.ID, &snap.ImageID, &snap.BoxName, &snap.Note, &createdAt); err != nil {
			return nil, fmt.Errorf("scan snapshot: %w", err)
		}
		ts, err := parseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse snapshot created_at %q: %w", createdAt, err)
		}
		snap.CreatedAt = ts
		snaps = append(snaps, &snap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate snapshots: %w", err)
	}
	if err := s.fillImageInfo(ctx, snaps...); err != nil {
		return nil, err
	}
	return snaps, nil
}

// DeleteSnapshot removes the snapshot with the given ID or, when no snapshot has
// that ID, those with that image_id. Returns types.ErrSnapshotNotFound if missing.
func (s *SQLiteStore) DeleteSnapshot(ctx context.Context, id string) error {
	key := strings.TrimSpace(id)
	const query = `
DELETE FROM snapshots
WHERE id = ?1
	OR (image_id = ?1 AND NOT EXISTS (SELECT 1 FROM snapshots WHERE id = ?1));`
	res, err := s.db.ExecContext(ctx, query, key)
	if err != nil {
		return fmt.Errorf("delete snapshot %q: %w", key, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted snapshot rows for %q: %w", key, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", types.ErrSnapshotNotFound, key)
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
		box            types.Box
		profileStr     string
		runtimeStr     string
		extraPortsJSON string
		tunnelURLsJSON string
		servicesJSON   string
		secretsJSON    string
		volumesJSON    string
		statusStr      string
		createdAtStr   string
		lastActStr     string
		tagsJSON       string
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
		&extraPortsJSON,
		&box.TunnelURL,
		&tunnelURLsJSON,
		&box.AuthToken,
		&servicesJSON,
		&secretsJSON,
		&volumesJSON,
		&box.RepoURL,
		&statusStr,
		&box.SnapshotImageID,
		&createdAtStr,
		&lastActStr,
		&box.GPUGranted,
		&tagsJSON,
		&box.SourceImageID,
		&box.TagsRejected,
		&box.ExitSnapshotRejected,
		&box.Revision,
	)
	if err != nil {
		return nil, err
	}

	box.Profile = types.ProfileName(profileStr)
	box.Runtime = types.Runtime(runtimeStr)
	box.Status = types.BoxStatus(statusStr)

	extraPorts, err := unmarshalIntSlice(extraPortsJSON)
	if err != nil {
		return nil, fmt.Errorf("decode extra_ports_json for %q: %w", box.Name, err)
	}
	box.ExtraPorts = extraPorts

	tunnelURLs, err := unmarshalTunnelURLs(tunnelURLsJSON)
	if err != nil {
		return nil, fmt.Errorf("decode tunnel_urls_json for %q: %w", box.Name, err)
	}
	box.TunnelURLs = tunnelURLs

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

	volumes, err := unmarshalVolumes(volumesJSON)
	if err != nil {
		return nil, fmt.Errorf("decode volumes_json for %q: %w", box.Name, err)
	}
	box.Volumes = volumes

	tags, err := unmarshalTags(tagsJSON)
	if err != nil {
		return nil, fmt.Errorf("decode tags_json for %q: %w", box.Name, err)
	}
	box.Tags = tags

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

func marshalIntSlice(field string, items []int) (string, error) {
	if items == nil {
		items = []int{}
	}
	data, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("marshal %s: %w", field, err)
	}
	return string(data), nil
}

func unmarshalIntSlice(raw string) ([]int, error) {
	if strings.TrimSpace(raw) == "" {
		return []int{}, nil
	}
	var items []int
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, err
	}
	if items == nil {
		return []int{}, nil
	}
	return items, nil
}

func marshalTunnelURLs(urls map[int]string) (string, error) {
	if urls == nil {
		urls = map[int]string{}
	}
	data, err := json.Marshal(urls)
	if err != nil {
		return "", fmt.Errorf("marshal tunnel_urls: %w", err)
	}
	return string(data), nil
}

func unmarshalTunnelURLs(raw string) (map[int]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[int]string{}, nil
	}
	var urls map[int]string
	if err := json.Unmarshal([]byte(raw), &urls); err != nil {
		return nil, err
	}
	if urls == nil {
		return map[int]string{}, nil
	}
	return urls, nil
}

func marshalVolumes(vols []types.VolumeMount) (string, error) {
	if vols == nil {
		vols = []types.VolumeMount{}
	}
	data, err := json.Marshal(vols)
	if err != nil {
		return "", fmt.Errorf("marshal volumes: %w", err)
	}
	return string(data), nil
}

func unmarshalVolumes(raw string) ([]types.VolumeMount, error) {
	if strings.TrimSpace(raw) == "" {
		return []types.VolumeMount{}, nil
	}
	var vols []types.VolumeMount
	if err := json.Unmarshal([]byte(raw), &vols); err != nil {
		return nil, err
	}
	if vols == nil {
		return []types.VolumeMount{}, nil
	}
	return vols, nil
}

// marshalTags stores tags as a JSON object ("{}" when empty).
func marshalTags(tags map[string]string) (string, error) {
	if tags == nil {
		tags = map[string]string{}
	}
	data, err := json.Marshal(tags)
	if err != nil {
		return "", fmt.Errorf("marshal tags: %w", err)
	}
	return string(data), nil
}

// unmarshalTags returns nil for an empty object so untagged boxes keep
// omitting "tags" in JSON output.
func unmarshalTags(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var tags map[string]string
	if err := json.Unmarshal([]byte(raw), &tags); err != nil {
		return nil, err
	}
	if len(tags) == 0 {
		return nil, nil
	}
	return tags, nil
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
