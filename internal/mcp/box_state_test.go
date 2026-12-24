package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type persistingLifecycle struct {
	*mockLifecycle
	st types.Store
}

func (l persistingLifecycle) PersistsTo(st types.Store) bool { return l.st == st }

// Runs wrap the client, which must not hide that it saves the boxes itself.
func TestRunsKnowThatTheClientSavesBoxes(t *testing.T) {
	st := newMemStore()
	deps := batch.Deps{Store: st, Lifecycle: persistingLifecycle{&mockLifecycle{}, st}}
	trackBoxes(&deps)
	if !types.PersistsTo(deps.Lifecycle, st) || types.PersistsTo(deps.Lifecycle, newMemStore()) {
		t.Error("the wrapped client answers PersistsTo differently")
	}
	deps = batch.Deps{Store: st, Lifecycle: &mockLifecycle{}}
	trackBoxes(&deps)
	if types.PersistsTo(deps.Lifecycle, st) {
		t.Error("a client that saves nothing claims to")
	}
}

func TestMCPStatusRecordsAndReportsTheLatestState(t *testing.T) {
	ctx := context.Background()
	for _, wokenMeanwhile := range []bool{false, true} {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.CreateBox(ctx, &types.Box{Name: "b", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusRunning}); err != nil {
			t.Fatal(err)
		}
		lc := &mockLifecycle{refreshF: func(box *types.Box) types.BoxStatus {
			if wokenMeanwhile {
				woken := cloneBox(box)
				woken.SandboxID = "sb-2"
				if err := st.UpdateBox(ctx, woken); err != nil {
					t.Error(err)
				}
			}
			return types.StatusStopped
		}}
		want, sandbox := types.StatusStopped, "sb-1"
		if wokenMeanwhile {
			want, sandbox = types.StatusRunning, "sb-2"
		}
		res := NewServer(st, lc, nil).callTool(ctx, "modalbox_status", json.RawMessage(`{"name":"b"}`))
		if res.IsError || !strings.Contains(res.Content[0].Text, sandbox) {
			t.Errorf("answer = %+v", res)
		}
		if got, err := st.GetBox(ctx, "b"); err != nil || got.Status != want || got.SandboxID != sandbox {
			t.Errorf("record = %+v, %v; want %s", got, err, want)
		}
	}
}
