package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestBoxGPUGrantedAndTagsRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open error = %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Second)
	box := &types.Box{
		Name: "render", SandboxID: "sb-1", Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor,
		GPU: "L4,A10G", GPUGranted: "A10G", Tags: map[string]string{"run": "r1", "team": "vfx"},
		IdleSecs: 600, SessionSecs: 86400, EncryptedPort: 3773, Status: types.StatusRunning,
		CreatedAt: now, LastActiveAt: now,
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("CreateBox error = %v", err)
	}
	got, err := st.GetBox(ctx, "render")
	if err != nil {
		t.Fatalf("GetBox error = %v", err)
	}
	if got.GPU != "L4,A10G" || got.GPUGranted != "A10G" || !reflect.DeepEqual(got.Tags, box.Tags) {
		t.Fatalf("round trip = gpu %q granted %q tags %v", got.GPU, got.GPUGranted, got.Tags)
	}

	got.GPUGranted = ""
	got.Tags = nil
	if err := st.UpdateBox(ctx, got); err != nil {
		t.Fatalf("UpdateBox error = %v", err)
	}
	list, err := st.ListBoxes(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListBoxes = %v, %v", list, err)
	}
	if list[0].GPUGranted != "" || list[0].Tags != nil {
		t.Fatalf("after update = granted %q tags %v", list[0].GPUGranted, list[0].Tags)
	}
	// Untagged boxes keep omitting "tags" and "gpu_granted" in JSON.
	data, _ := json.Marshal(list[0])
	if strings.Contains(string(data), `"tags"`) || strings.Contains(string(data), `"gpu_granted"`) {
		t.Fatalf("untagged box JSON has new fields: %s", data)
	}
}

func TestMigrationAddsGPUGrantedAndTagsColumns(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pre-tags.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	_, err = raw.Exec(`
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
	last_active_at TEXT NOT NULL
);
INSERT INTO boxes (name, sandbox_id, profile, runtime, gpu, idle_secs, session_secs, encrypted_port, status, created_at, last_active_at)
VALUES ('old', 'sb-old', 'gpu', 'gvisor', 'T4', 600, 86400, 3773, 'paused', '2026-06-01T00:00:00Z', '2026-06-01T00:00:00Z');`)
	raw.Close()
	if err != nil {
		t.Fatalf("seed error = %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(pre-tags) error = %v", err)
	}
	defer st.Close()
	box, err := st.GetBox(ctx, "old")
	if err != nil {
		t.Fatalf("GetBox error = %v", err)
	}
	if box.GPU != "T4" || box.GPUGranted != "" || box.Tags != nil {
		t.Fatalf("migrated box = gpu %q granted %q tags %v", box.GPU, box.GPUGranted, box.Tags)
	}
	box.Tags = map[string]string{"k": "v"}
	if err := st.UpdateBox(ctx, box); err != nil {
		t.Fatalf("UpdateBox error = %v", err)
	}
	again, _ := st.GetBox(ctx, "old")
	if again.Tags["k"] != "v" {
		t.Fatalf("tags after update = %v", again.Tags)
	}
}
