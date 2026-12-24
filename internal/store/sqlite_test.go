package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func sampleBox(name string) *types.Box {
	now := time.Date(2026, 6, 15, 10, 30, 45, 123456789, time.UTC)
	return &types.Box{
		Name:            name,
		SandboxID:       "sx-" + name,
		Profile:         types.ProfileDev,
		Runtime:         types.RuntimeVM,
		GPU:             "",
		IdleSecs:        types.DefaultDevIdleSecs,
		SessionSecs:     types.DefaultSessionSecs,
		EncryptedPort:   types.DefaultEncryptedPort,
		TunnelURL:       "https://" + name + ".modal.host",
		AuthToken:       "tok-" + name,
		Services:        []string{"t3", "code"},
		Secrets:         []string{"anthropic-key", "github-token"},
		Status:          types.StatusRunning,
		SnapshotImageID: "",
		CreatedAt:       now,
		LastActiveAt:    now.Add(5 * time.Minute),
	}
}

func TestSQLiteStoreCRUD(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) error = %v", err)
	}
	defer st.Close()

	// Create boxes out of alphabetical order to verify ListBoxes sorting.
	boxB := sampleBox("beta")
	boxA := sampleBox("alpha")
	boxA.Profile = types.ProfileGPU
	boxA.Runtime = types.RuntimeGVisor
	boxA.SandboxID = "sb-alpha"
	boxA.GPU = "A100-80GB:2"
	boxA.SnapshotImageID = "im-snap-1"
	boxA.Services = []string{}
	boxA.Secrets = nil

	if err := st.CreateBox(ctx, boxB); err != nil {
		t.Fatalf("CreateBox(beta) error = %v", err)
	}
	if err := st.CreateBox(ctx, boxA); err != nil {
		t.Fatalf("CreateBox(alpha) error = %v", err)
	}

	// Duplicate CreateBox returns types.ErrBoxExists.
	if err := st.CreateBox(ctx, boxB); !errors.Is(err, types.ErrBoxExists) {
		t.Fatalf("duplicate CreateBox error = %v, want %v", err, types.ErrBoxExists)
	}

	// GetBox round-trips all fields including RFC3339Nano timestamps and SnapshotImageID.
	got, err := st.GetBox(ctx, "alpha")
	if err != nil {
		t.Fatalf("GetBox(alpha) error = %v", err)
	}
	if got.Name != boxA.Name || got.SandboxID != boxA.SandboxID || got.Profile != boxA.Profile ||
		got.Runtime != boxA.Runtime || got.GPU != boxA.GPU || got.IdleSecs != boxA.IdleSecs ||
		got.SessionSecs != boxA.SessionSecs || got.EncryptedPort != boxA.EncryptedPort ||
		got.TunnelURL != boxA.TunnelURL || got.AuthToken != boxA.AuthToken ||
		got.Status != boxA.Status || got.SnapshotImageID != boxA.SnapshotImageID {
		t.Fatalf("GetBox(alpha) mismatch:\ngot  %+v\nwant %+v", got, boxA)
	}
	if !got.CreatedAt.Equal(boxA.CreatedAt) || !got.LastActiveAt.Equal(boxA.LastActiveAt) {
		t.Fatalf("timestamp round-trip mismatch: got (%v, %v), want (%v, %v)",
			got.CreatedAt, got.LastActiveAt, boxA.CreatedAt, boxA.LastActiveAt)
	}
	if len(got.Services) != 0 {
		t.Fatalf("alpha services = %v, want empty", got.Services)
	}
	if got.Secrets == nil || len(got.Secrets) != 0 {
		t.Fatalf("alpha secrets = %#v, want non-nil empty slice", got.Secrets)
	}

	gotB, err := st.GetBox(ctx, "beta")
	if err != nil {
		t.Fatalf("GetBox(beta) error = %v", err)
	}
	if len(gotB.Services) != 2 || gotB.Services[0] != "t3" || gotB.Services[1] != "code" {
		t.Fatalf("beta services = %v, want [t3 code]", gotB.Services)
	}
	if !reflect.DeepEqual(gotB.Secrets, []string{"anthropic-key", "github-token"}) {
		t.Fatalf("beta secrets = %#v, want [anthropic-key github-token]", gotB.Secrets)
	}

	// GetBox missing returns ErrBoxNotFound.
	if _, err := st.GetBox(ctx, "nonexistent"); !errors.Is(err, types.ErrBoxNotFound) {
		t.Fatalf("GetBox(nonexistent) error = %v, want %v", err, types.ErrBoxNotFound)
	}

	// ListBoxes returns boxes ordered by name ASC.
	list, err := st.ListBoxes(ctx)
	if err != nil {
		t.Fatalf("ListBoxes error = %v", err)
	}
	if len(list) != 2 || list[0].Name != "alpha" || list[1].Name != "beta" {
		t.Fatalf("ListBoxes order = %v, want [alpha beta]", list)
	}
	if list[0].Secrets == nil || len(list[0].Secrets) != 0 {
		t.Fatalf("ListBoxes alpha secrets = %#v, want non-nil empty slice", list[0].Secrets)
	}
	if !reflect.DeepEqual(list[1].Secrets, []string{"anthropic-key", "github-token"}) {
		t.Fatalf("ListBoxes beta secrets = %#v, want [anthropic-key github-token]", list[1].Secrets)
	}

	// UpdateBox updates fields and returns ErrBoxNotFound on missing box.
	gotB.Status = types.StatusPaused
	gotB.TunnelURL = "https://beta-new.modal.host"
	gotB.SnapshotImageID = "im-beta-snap"
	gotB.Services = []string{"t3"}
	gotB.Secrets = []string{"hf-token"}
	if err := st.UpdateBox(ctx, gotB); err != nil {
		t.Fatalf("UpdateBox(beta) error = %v", err)
	}
	reloadedB, err := st.GetBox(ctx, "beta")
	if err != nil {
		t.Fatalf("GetBox(beta) after update error = %v", err)
	}
	if reloadedB.Status != types.StatusPaused || reloadedB.TunnelURL != "https://beta-new.modal.host" ||
		reloadedB.SnapshotImageID != "im-beta-snap" || len(reloadedB.Services) != 1 || reloadedB.Services[0] != "t3" ||
		!reflect.DeepEqual(reloadedB.Secrets, []string{"hf-token"}) {
		t.Fatalf("UpdateBox did not persist fields: %+v", reloadedB)
	}

	// Clearing Secrets via UpdateBox persists empty slice cleanly.
	gotB.Secrets = nil
	if err := st.UpdateBox(ctx, gotB); err != nil {
		t.Fatalf("UpdateBox(beta clear secrets) error = %v", err)
	}
	reloadedB, err = st.GetBox(ctx, "beta")
	if err != nil {
		t.Fatalf("GetBox(beta) after clearing secrets error = %v", err)
	}
	if reloadedB.Secrets == nil || len(reloadedB.Secrets) != 0 {
		t.Fatalf("beta secrets after clear = %#v, want non-nil empty slice", reloadedB.Secrets)
	}

	missing := sampleBox("ghost")
	if err := st.UpdateBox(ctx, missing); !errors.Is(err, types.ErrBoxNotFound) {
		t.Fatalf("UpdateBox(ghost) error = %v, want %v", err, types.ErrBoxNotFound)
	}

	// UpdateBoxStatus updates status and last_active_at.
	newActive := time.Date(2026, 7, 1, 12, 0, 0, 987654321, time.UTC)
	if err := st.UpdateBoxStatus(ctx, reloadedB, types.StatusRunning, newActive); err != nil {
		t.Fatalf("UpdateBoxStatus(beta) error = %v", err)
	}
	reloadedB, err = st.GetBox(ctx, "beta")
	if err != nil {
		t.Fatalf("GetBox(beta) after status update error = %v", err)
	}
	if reloadedB.Status != types.StatusRunning || !reloadedB.LastActiveAt.Equal(newActive) {
		t.Fatalf("UpdateBoxStatus mismatch: status=%s lastActive=%v", reloadedB.Status, reloadedB.LastActiveAt)
	}
	if err := st.UpdateBoxStatus(ctx, missing, types.StatusPaused, newActive); !errors.Is(err, types.ErrBoxNotFound) {
		t.Fatalf("UpdateBoxStatus(ghost) error = %v, want %v", err, types.ErrBoxNotFound)
	}

	// DeleteBox deletes existing and returns ErrBoxNotFound for missing.
	if err := st.DeleteBox(ctx, "beta"); err != nil {
		t.Fatalf("DeleteBox(beta) error = %v", err)
	}
	if _, err := st.GetBox(ctx, "beta"); !errors.Is(err, types.ErrBoxNotFound) {
		t.Fatalf("GetBox(beta) after delete error = %v, want %v", err, types.ErrBoxNotFound)
	}
	if err := st.DeleteBox(ctx, "beta"); !errors.Is(err, types.ErrBoxNotFound) {
		t.Fatalf("second DeleteBox(beta) error = %v, want %v", err, types.ErrBoxNotFound)
	}
}

func TestSQLiteStoreEvents(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open error = %v", err)
	}
	defer st.Close()

	if err := st.LogEvent(ctx, "api", types.EventCreated, "created dev box"); err != nil {
		t.Fatalf("LogEvent 1 error = %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := st.LogEvent(ctx, "web", types.EventCreated, "created lite box"); err != nil {
		t.Fatalf("LogEvent 2 error = %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := st.LogEvent(ctx, "api", types.EventPaused, "idle pause"); err != nil {
		t.Fatalf("LogEvent 3 error = %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := st.LogEvent(ctx, "api", types.EventWoken, "ssh wake"); err != nil {
		t.Fatalf("LogEvent 4 error = %v", err)
	}

	// Filter by boxName, newest first.
	apiEvents, err := st.ListEvents(ctx, "api", 10)
	if err != nil {
		t.Fatalf("ListEvents(api) error = %v", err)
	}
	if len(apiEvents) != 3 {
		t.Fatalf("len(apiEvents) = %d, want 3", len(apiEvents))
	}
	if apiEvents[0].Event != types.EventWoken || apiEvents[1].Event != types.EventPaused || apiEvents[2].Event != types.EventCreated {
		t.Fatalf("unexpected api event order: %+v", apiEvents)
	}

	// Limit respected.
	limited, err := st.ListEvents(ctx, "api", 2)
	if err != nil {
		t.Fatalf("ListEvents(api, 2) error = %v", err)
	}
	if len(limited) != 2 || limited[0].Event != types.EventWoken || limited[1].Event != types.EventPaused {
		t.Fatalf("limited events = %+v", limited)
	}

	// All boxes with default limit (<= 0).
	allEvents, err := st.ListEvents(ctx, "", 0)
	if err != nil {
		t.Fatalf("ListEvents(all) error = %v", err)
	}
	if len(allEvents) != 4 {
		t.Fatalf("len(allEvents) = %d, want 4", len(allEvents))
	}
	if allEvents[0].BoxName != "api" || allEvents[0].Event != types.EventWoken {
		t.Fatalf("newest event = %+v, want api woken", allEvents[0])
	}
	if allEvents[3].BoxName != "api" || allEvents[3].Event != types.EventCreated {
		t.Fatalf("oldest event = %+v, want api created", allEvents[3])
	}
}

func TestSQLiteStoreFileWALAndMigrationIdempotency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nested", "state.db")

	// Simulate a legacy database created BEFORE snapshot_image_id existed.
	if err := func() error {
		st, err := Open(dbPath)
		if err != nil {
			return err
		}
		defer st.Close()

		// Verify WAL journal mode is active on file-backed DB.
		var mode string
		if err := st.db.QueryRow(`PRAGMA journal_mode;`).Scan(&mode); err != nil {
			return err
		}
		if mode != "wal" {
			t.Fatalf("journal_mode = %q, want %q", mode, "wal")
		}

		// Verify foreign_keys is ON.
		var fk int
		if err := st.db.QueryRow(`PRAGMA foreign_keys;`).Scan(&fk); err != nil {
			return err
		}
		if fk != 1 {
			t.Fatalf("foreign_keys = %d, want 1", fk)
		}
		return nil
	}(); err != nil {
		t.Fatalf("initial Open error = %v", err)
	}

	// Create a separate DB manually without snapshot_image_id to test ALTER TABLE migration.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatalf("raw sql.Open error = %v", err)
	}
	_, err = rawDB.Exec(`
CREATE TABLE boxes (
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
	status TEXT NOT NULL,
	created_at TEXT NOT NULL,
	last_active_at TEXT NOT NULL
);
INSERT INTO boxes VALUES (
	'legacy', 'sb-legacy', 'gpu', 'gvisor', 'T4',
	600, 86400, 3773, 'https://legacy.modal.host', 'tok',
	'[]', 'running', '2026-06-01T00:00:00Z', '2026-06-01T00:00:00Z'
);`)
	if err != nil {
		rawDB.Close()
		t.Fatalf("seed legacy table error = %v", err)
	}
	rawDB.Close()

	// First Open should add snapshot_image_id seamlessly.
	migrated, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("Open(legacy) migration error = %v", err)
	}
	box, err := migrated.GetBox(ctx, "legacy")
	if err != nil {
		migrated.Close()
		t.Fatalf("GetBox(legacy) error = %v", err)
	}
	if box.SnapshotImageID != "" {
		migrated.Close()
		t.Fatalf("migrated SnapshotImageID = %q, want empty", box.SnapshotImageID)
	}
	box.SnapshotImageID = "im-snap-migrated"
	if err := migrated.UpdateBox(ctx, box); err != nil {
		migrated.Close()
		t.Fatalf("UpdateBox(legacy) error = %v", err)
	}
	migrated.Close()

	// Re-opening must be idempotent and retain data.
	reopened, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("second Open(legacy) error = %v", err)
	}
	defer reopened.Close()

	box2, err := reopened.GetBox(ctx, "legacy")
	if err != nil {
		t.Fatalf("GetBox(legacy) after reopen error = %v", err)
	}
	if box2.SnapshotImageID != "im-snap-migrated" {
		t.Fatalf("SnapshotImageID after reopen = %q, want im-snap-migrated", box2.SnapshotImageID)
	}
}

func TestSQLiteStoreConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error = %v", err)
	}
	defer st.Close()

	const workers = 12
	const opsPerWorker = 10

	var wg sync.WaitGroup
	errCh := make(chan error, workers*opsPerWorker*4)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("box-%02d", id)
			box := sampleBox(name)
			if err := st.CreateBox(ctx, box); err != nil {
				errCh <- fmt.Errorf("create %s: %w", name, err)
				return
			}
			for i := 0; i < opsPerWorker; i++ {
				status := types.StatusPaused
				if i%2 == 0 {
					status = types.StatusRunning
				}
				if err := st.UpdateBoxStatus(ctx, box, status, time.Now().UTC()); err != nil {
					errCh <- fmt.Errorf("update status %s: %w", name, err)
				}
				box.Status = status
				if err := st.LogEvent(ctx, name, types.EventWoken, fmt.Sprintf("iter-%d", i)); err != nil {
					errCh <- fmt.Errorf("log event %s: %w", name, err)
				}
				if _, err := st.GetBox(ctx, name); err != nil {
					errCh <- fmt.Errorf("get %s: %w", name, err)
				}
				if _, err := st.ListBoxes(ctx); err != nil {
					errCh <- fmt.Errorf("list boxes: %w", err)
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent sqlite operation failed: %v", err)
	}

	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		t.Fatalf("final ListBoxes error = %v", err)
	}
	if len(boxes) != workers {
		t.Fatalf("len(boxes) = %d, want %d", len(boxes), workers)
	}

	events, err := st.ListEvents(ctx, "", workers*opsPerWorker+10)
	if err != nil {
		t.Fatalf("final ListEvents error = %v", err)
	}
	if len(events) != workers*opsPerWorker {
		t.Fatalf("len(events) = %d, want %d", len(events), workers*opsPerWorker)
	}
}

func TestSQLiteStoreFilePermissions0600(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(new) error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat(%s) error = %v", dbPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("new state.db permissions = %04o, want 0600", perm)
	}

	// Simulate an existing state.db with overly broad 0644 permissions and verify
	// Open tightens it back to 0600.
	if err := os.Chmod(dbPath, 0o644); err != nil {
		t.Fatalf("Chmod(0644) error = %v", err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(existing 0644) error = %v", err)
	}
	defer st2.Close()

	info2, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat(%s) after reopen error = %v", dbPath, err)
	}
	if perm := info2.Mode().Perm(); perm != 0o600 {
		t.Fatalf("reopened state.db permissions = %04o, want 0600", perm)
	}
}

func TestSQLiteStoreLegacyMigrationWithoutSecretsJSON(t *testing.T) {
	ctx := context.Background()
	legacyPath := filepath.Join(t.TempDir(), "legacy-no-secrets.db")

	// Seed a database that already has snapshot_image_id but predates secrets_json.
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatalf("raw sql.Open error = %v", err)
	}
	_, err = rawDB.Exec(`
CREATE TABLE boxes (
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
	status TEXT NOT NULL,
	snapshot_image_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	last_active_at TEXT NOT NULL
);
INSERT INTO boxes VALUES (
	'train', 'sb-legacy-gpu', 'gpu', 'gvisor', 'A100',
	600, 86400, 3773, 'https://train.modal.host', 'tok-secret',
	'["t3"]', 'paused', 'im-snap-existing', '2026-06-01T00:00:00Z', '2026-06-01T01:00:00Z'
);`)
	if err != nil {
		rawDB.Close()
		t.Fatalf("seed legacy table error = %v", err)
	}
	rawDB.Close()

	st, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("Open(legacy-no-secrets) error = %v", err)
	}

	got, err := st.GetBox(ctx, "train")
	if err != nil {
		st.Close()
		t.Fatalf("GetBox(train) error = %v", err)
	}
	if got.SandboxID != "sb-legacy-gpu" || got.SnapshotImageID != "im-snap-existing" ||
		got.AuthToken != "tok-secret" || !reflect.DeepEqual(got.Services, []string{"t3"}) {
		st.Close()
		t.Fatalf("existing row data corrupted by migration: %+v", got)
	}
	if got.Secrets == nil || len(got.Secrets) != 0 {
		st.Close()
		t.Fatalf("migrated Secrets = %#v, want non-nil empty slice", got.Secrets)
	}

	// Update Secrets on migrated row and confirm persistence across idempotent reopen.
	got.Secrets = []string{"hf-token", "wandb-key"}
	if err := st.UpdateBox(ctx, got); err != nil {
		st.Close()
		t.Fatalf("UpdateBox(train) error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	reopened, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("reopen migrated DB error = %v", err)
	}
	defer reopened.Close()

	reloaded, err := reopened.GetBox(ctx, "train")
	if err != nil {
		t.Fatalf("GetBox(train) after reopen error = %v", err)
	}
	if !reflect.DeepEqual(reloaded.Secrets, []string{"hf-token", "wandb-key"}) {
		t.Fatalf("reloaded Secrets = %#v, want [hf-token wandb-key]", reloaded.Secrets)
	}

	listed, err := reopened.ListBoxes(ctx)
	if err != nil {
		t.Fatalf("ListBoxes after reopen error = %v", err)
	}
	if len(listed) != 1 || !reflect.DeepEqual(listed[0].Secrets, []string{"hf-token", "wandb-key"}) {
		t.Fatalf("ListBoxes after reopen = %+v", listed)
	}
}

func TestSQLiteStoreConcurrentProcessOpens(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent-open.db")

	const openers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, openers)

	for i := 0; i < openers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			st, err := Open(dbPath)
			if err != nil {
				errCh <- fmt.Errorf("opener %d Open: %w", id, err)
				return
			}
			defer st.Close()
			if err := st.CreateBox(ctx, sampleBox(fmt.Sprintf("open-%02d", id))); err != nil {
				errCh <- fmt.Errorf("opener %d CreateBox: %w", id, err)
			}
		}(i)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent Open failed: %v", err)
	}
}

func TestSQLiteStoreVolumesPortsRepoAndSnapshots(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) error = %v", err)
	}
	defer st.Close()

	box := sampleBox("ml-dev")
	box.ExtraPorts = []int{3000, 8000}
	box.TunnelURLs = map[int]string{
		3773: "https://t3.modal.host",
		3000: "https://app.modal.host",
		8000: "https://api.modal.host",
	}
	box.Volumes = []types.VolumeMount{
		{Name: "hf-cache", MountPath: "/home/dev/.cache/huggingface"},
		{Name: "datasets", MountPath: "/data"},
	}
	box.RepoURL = "https://github.com/example/ml-repo.git"

	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("CreateBox error = %v", err)
	}

	got, err := st.GetBox(ctx, "ml-dev")
	if err != nil {
		t.Fatalf("GetBox error = %v", err)
	}
	if !reflect.DeepEqual(got.ExtraPorts, []int{3000, 8000}) {
		t.Fatalf("ExtraPorts = %v, want [3000 8000]", got.ExtraPorts)
	}
	if !reflect.DeepEqual(got.TunnelURLs, box.TunnelURLs) {
		t.Fatalf("TunnelURLs = %v, want %v", got.TunnelURLs, box.TunnelURLs)
	}
	if !reflect.DeepEqual(got.Volumes, box.Volumes) {
		t.Fatalf("Volumes = %+v, want %+v", got.Volumes, box.Volumes)
	}
	if got.RepoURL != box.RepoURL {
		t.Fatalf("RepoURL = %q, want %q", got.RepoURL, box.RepoURL)
	}

	// Snapshot CRUD
	snap1 := &types.Snapshot{
		ID:      "cuda-base",
		ImageID: "im-cuda111",
		BoxName: "ml-dev",
		Note:    "pytorch + deps installed",
	}
	snap2 := &types.Snapshot{
		ID:      "im-other222",
		ImageID: "im-other222",
		BoxName: "other-box",
	}
	if err := st.CreateSnapshot(ctx, snap1); err != nil {
		t.Fatalf("CreateSnapshot(1) error = %v", err)
	}
	if err := st.CreateSnapshot(ctx, snap1); !errors.Is(err, types.ErrSnapshotExists) {
		t.Fatalf("duplicate CreateSnapshot error = %v, want ErrSnapshotExists", err)
	}
	if err := st.CreateSnapshot(ctx, snap2); err != nil {
		t.Fatalf("CreateSnapshot(2) error = %v", err)
	}

	byID, err := st.GetSnapshot(ctx, "cuda-base")
	if err != nil || byID.ImageID != "im-cuda111" || byID.Note != "pytorch + deps installed" {
		t.Fatalf("GetSnapshot by id = %+v, err=%v", byID, err)
	}
	byImageID, err := st.GetSnapshot(ctx, "im-cuda111")
	if err != nil || byImageID.ID != "cuda-base" {
		t.Fatalf("GetSnapshot by image_id = %+v, err=%v", byImageID, err)
	}

	allSnaps, err := st.ListSnapshots(ctx, "")
	if err != nil || len(allSnaps) != 2 {
		t.Fatalf("ListSnapshots('') len=%d, err=%v", len(allSnaps), err)
	}
	boxSnaps, err := st.ListSnapshots(ctx, "ml-dev")
	if err != nil || len(boxSnaps) != 1 || boxSnaps[0].ID != "cuda-base" {
		t.Fatalf("ListSnapshots('ml-dev') = %+v, err=%v", boxSnaps, err)
	}

	if err := st.DeleteSnapshot(ctx, "cuda-base"); err != nil {
		t.Fatalf("DeleteSnapshot error = %v", err)
	}
	if _, err := st.GetSnapshot(ctx, "cuda-base"); !errors.Is(err, types.ErrSnapshotNotFound) {
		t.Fatalf("GetSnapshot after delete err = %v, want ErrSnapshotNotFound", err)
	}
}
