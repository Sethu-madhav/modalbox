package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func memoryStore(t *testing.T) *SQLiteStore {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestRunRoundTrip(t *testing.T) {
	ctx, st := context.Background(), memoryStore(t)
	start := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	run := &types.RunRecord{
		ID: "abc123", Mode: "items", Status: types.RunStatusRunning, Recipe: "blender", Profile: "gpu", GPU: "L4,T4", From: "ml", Image: "im-1",
		Command: []string{"sh", "-c", "echo {}"}, LogDir: "/logs/abc123", CollectDir: "/out/abc123", SandboxesCount: 2, ItemsTotal: 3, StartedAt: start,
		Spec: &types.RunSpec{
			Mode: "items", Command: []string{"sh", "-c", "echo {}"}, EnvFile: "./.env", Tags: map[string]string{"team": "x"}, Items: []string{"a", "b", "c"},
			Volumes: []types.VolumeMount{{Name: "hf", MountPath: "/cache"}}, Inputs: []types.RunInput{{Local: "in", Remote: "/home/dev/inputs/in"}}, MaxRuntimeSecs: 3600,
		},
	}
	check := func() {
		t.Helper()
		got, err := st.GetRun(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Problems == nil || run.Problems == nil {
			got.Problems = nil
		}
		if !reflect.DeepEqual(got, run) {
			t.Errorf("got  %+v\nwant %+v", got, run)
		}
	}
	if err := st.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	check()
	if err := st.CreateRun(ctx, run); err == nil {
		t.Error("a second run with the same id was accepted")
	}

	run.Status, run.Problems, run.ItemsDone, run.ItemsFailed, run.EstUSD = types.RunStatusFailed, []string{"item #1: exit 1"}, 2, 1, 0.25
	run.ResultJSON, run.FinishedAt, run.ParentRunID = `{"ok":false}`, start.Add(time.Minute), "aaa111"
	if err := st.UpdateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	check()

	if _, err := st.GetRun(ctx, "nope"); !errors.Is(err, types.ErrRunNotFound) {
		t.Errorf("GetRun of an unknown id: %v", err)
	}
	if err := st.UpdateRun(ctx, &types.RunRecord{ID: "nope"}); !errors.Is(err, types.ErrRunNotFound) {
		t.Errorf("UpdateRun of an unknown id: %v", err)
	}
	if err := st.CreateRun(ctx, &types.RunRecord{}); !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("CreateRun without an id: %v", err)
	}
}

func TestListRunsNewestFirst(t *testing.T) {
	ctx, st := context.Background(), memoryStore(t)
	start := time.Date(2026, 12, 24, 10, 0, 5, 0, time.UTC)
	// Within a second, RFC 3339 without trailing zeros does not sort by time.
	for id, after := range map[string]time.Duration{"first": 0, "second": 100 * time.Millisecond, "third": 120 * time.Millisecond, "fourth": time.Second} {
		if err := st.CreateRun(ctx, &types.RunRecord{ID: id, StartedAt: start.Add(after), Spec: &types.RunSpec{}, ResultJSON: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	for limit, want := range map[int]string{0: "[fourth third second first]", -1: "[fourth third second first]", 2: "[fourth third]", 9: "[fourth third second first]"} {
		runs, err := st.ListRuns(ctx, limit)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range runs {
			ids = append(ids, r.ID)
			if r.Spec != nil || r.ResultJSON != "" {
				t.Errorf("%s: the list has the spec or the result", r.ID)
			}
		}
		if fmt.Sprint(ids) != want {
			t.Errorf("limit %d: %v, want %s", limit, ids, want)
		}
	}
}

func TestRunItems(t *testing.T) {
	ctx, st := context.Background(), memoryStore(t)
	for _, i := range []int{10, 2, 0} {
		if err := st.UpsertRunItem(ctx, &types.RunItemRecord{RunID: "r1", Index: i, Value: fmt.Sprint("v", i), Status: "pending"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertRunItem(ctx, &types.RunItemRecord{RunID: "r2", Index: 0, Value: "other", Status: "done"}); err != nil {
		t.Fatal(err)
	}
	want := &types.RunItemRecord{
		RunID: "r1", Index: 2, Value: "v2", Status: "done", AttemptsJSON: `[{"sandbox":"s"}]`, Output: "/out/2", CollectNote: "n", CollectError: "e",
		LogFile: "items/2.log", UpdatedAt: time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC),
	}
	if err := st.UpsertRunItem(ctx, want); err != nil {
		t.Fatal(err)
	}
	items, err := st.ListRunItems(ctx, "r1")
	if err != nil || len(items) != 3 || items[0].Index != 0 || items[1].Index != 2 || items[2].Index != 10 {
		t.Fatalf("items = %+v, %v", items, err)
	}
	if !reflect.DeepEqual(items[1], want) {
		t.Errorf("got  %+v\nwant %+v", items[1], want)
	}
	if items[0].AttemptsJSON != "[]" || items[0].UpdatedAt.IsZero() {
		t.Errorf("defaults: %+v", items[0])
	}
	if err := st.UpsertRunItem(ctx, &types.RunItemRecord{}); !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("an item without a run: %v", err)
	}
}

// Several processes can open a database from before the run history at once.
func TestRunHistoryIsAddedToAnOldDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateBox(ctx, &types.Box{Name: "ml", SandboxID: "sb-1", Status: types.StatusPaused}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP TABLE runs;`, `DROP TABLE run_items;`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			st, err := Open(path)
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			defer st.Close()
			id := fmt.Sprint("run", i)
			if err := st.CreateRun(ctx, &types.RunRecord{ID: id}); err != nil {
				t.Error(err)
			}
			if err := st.UpsertRunItem(ctx, &types.RunItemRecord{RunID: id}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if runs, err := st.ListRuns(ctx, 0); err != nil || len(runs) != 8 {
		t.Errorf("%d runs, %v", len(runs), err)
	}
	if _, err := st.GetBox(ctx, "ml"); err != nil {
		t.Errorf("the box is gone: %v", err)
	}
}
