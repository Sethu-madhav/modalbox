package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestUpdateBoxOnlyReplacesWhatWasRead(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateBox(ctx, sampleBox("b")); err != nil {
		t.Fatal(err)
	}
	get := func() *types.Box {
		t.Helper()
		box, err := st.GetBox(ctx, "b")
		if err != nil {
			t.Fatal(err)
		}
		return box
	}

	stale, woken := get(), get()
	woken.SandboxID = "sb-2"
	for range 2 { // a box can be saved again
		if err := st.UpdateBox(ctx, woken); err != nil {
			t.Fatal(err)
		}
	}
	stale.Status = types.StatusPaused
	if err := st.UpdateBox(ctx, stale); !errors.Is(err, types.ErrBoxConflict) || errors.Is(err, types.ErrBoxNotFound) {
		t.Errorf("stale update: %v", err)
	}
	if got := get(); got.SandboxID != "sb-2" || got.Status != types.StatusRunning || got.Revision != woken.Revision {
		t.Errorf("record = %+v", got)
	}

	// The name now belongs to another box, also at revision 1.
	first := sampleBox("reused")
	if err := st.CreateBox(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteBox(ctx, "reused"); err != nil {
		t.Fatal(err)
	}
	second := sampleBox("reused")
	second.SandboxID, second.AuthToken = "sb-new", "tok-new"
	if err := st.CreateBox(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateBox(ctx, first); !errors.Is(err, types.ErrBoxNotFound) {
		t.Errorf("update of a removed box: %v", err)
	}
	for _, status := range []types.BoxStatus{first.Status, types.StatusStopped} {
		if err := st.UpdateBoxStatus(ctx, first, status, time.Time{}); !errors.Is(err, types.ErrBoxNotFound) {
			t.Errorf("status %s of a removed box: %v", status, err)
		}
	}
}

func TestUpdateBoxStatusIsOnlyForTheBoxThatWasSeen(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box := sampleBox("b")
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	seen := *box
	later := box.LastActiveAt.Add(time.Hour)

	// Someone saves a snapshot. The activity still counts, the old status does not.
	box.SnapshotImageID = "im-1"
	if err := st.UpdateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateBoxStatus(ctx, &seen, seen.Status, later); err != nil {
		t.Errorf("activity: %v", err)
	}
	if err := st.UpdateBoxStatus(ctx, &seen, types.StatusStopped, later); !errors.Is(err, types.ErrBoxConflict) {
		t.Errorf("stale status: %v", err)
	}
	got, err := st.GetBox(ctx, "b")
	if err != nil || got.Status != types.StatusRunning || got.SnapshotImageID != "im-1" || !got.LastActiveAt.Equal(later) {
		t.Fatalf("record = %+v, %v", got, err)
	}

	// Neither the activity nor a new status gets in the way of an UpdateBox.
	if err := st.UpdateBoxStatus(ctx, got, types.StatusStopped, later); err != nil {
		t.Fatal(err)
	}
	box.Status = types.StatusPaused
	if err := st.UpdateBox(ctx, box); err != nil {
		t.Errorf("update after a new status: %v", err)
	}

	// An exec that ends after the pause does not make the box running again, and
	// after a wake its sandbox is not that of the box.
	if err := st.UpdateBoxStatus(ctx, &seen, types.StatusRunning, later); !errors.Is(err, types.ErrBoxConflict) {
		t.Errorf("activity of a paused box: %v", err)
	}
	box.Status, box.SandboxID = types.StatusRunning, "sb-2"
	if err := st.UpdateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateBoxStatus(ctx, &seen, types.StatusRunning, later); !errors.Is(err, types.ErrBoxConflict) {
		t.Errorf("activity of the old sandbox: %v", err)
	}
	if err := st.UpdateBoxStatus(ctx, nil, types.StatusRunning, later); !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("no box: %v", err)
	}
}

// seedBeforeRevision creates a database as modalbox did before boxes had a
// revision.
func seedBeforeRevision(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE boxes (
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
	exit_snapshot_rejected INTEGER NOT NULL DEFAULT 0
);
INSERT INTO boxes (name, sandbox_id, profile, runtime, gpu, idle_secs, session_secs, encrypted_port, auth_token, status, snapshot_image_id, created_at, last_active_at)
VALUES
	('one', 'sb-1', 'gpu', 'gvisor', 'T4', 600, 86400, 3773, 'tok-1', 'running', '', '2026-06-01T00:00:00Z', '2026-06-01T00:00:00Z'),
	('two', 'sb-2', 'gpu', 'gvisor', 'T4', 600, 86400, 3773, 'tok-2', 'paused', 'im-2', '2026-06-01T00:00:00Z', '2026-06-01T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationGivesOldBoxesARevision(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	seedBeforeRevision(t, path)
	for round := range 2 {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		boxes, err := st.ListBoxes(ctx)
		if err != nil || len(boxes) != 2 || boxes[0].SandboxID != "sb-1" || boxes[1].SnapshotImageID != "im-2" || boxes[1].AuthToken != "tok-2" {
			t.Fatalf("boxes = %+v, %v", boxes, err)
		}
		for _, box := range boxes {
			if want := int64(1 + round); box.Revision != want {
				t.Errorf("revision of %s = %d, want %d", box.Name, box.Revision, want)
			}
			stale := *box
			box.RepoURL = fmt.Sprintf("repo-%d", round)
			if err := st.UpdateBox(ctx, box); err != nil {
				t.Errorf("update %s: %v", box.Name, err)
			}
			if err := st.UpdateBox(ctx, &stale); !errors.Is(err, types.ErrBoxConflict) {
				t.Errorf("stale update of %s: %v", box.Name, err)
			}
			if got, err := st.GetBox(ctx, box.Name); err != nil || got.RepoURL != box.RepoURL {
				t.Errorf("record of %s = %+v, %v", box.Name, got, err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Desktop clients start several processes at once, also right after an update.
func TestSeveralProcessesMigrateAtOnce(t *testing.T) {
	for range 15 {
		path := filepath.Join(t.TempDir(), "state.db")
		seedBeforeRevision(t, path)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, err := Open(path)
				if err != nil {
					t.Error(err)
					return
				}
				defer st.Close()
				if boxes, err := st.ListBoxes(context.Background()); err != nil || len(boxes) != 2 {
					t.Errorf("%d boxes, %v", len(boxes), err)
				}
			}()
		}
		close(start)
		wg.Wait()
	}
}
