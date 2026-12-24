package ssh

import (
	"context"
	"io"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type savingLifecycle struct {
	*fakeLifecycle
	st types.Store
}

func (l savingLifecycle) PersistsTo(st types.Store) bool { return l.st == st }

// A connection wakes the box, and another process pauses and wakes it again
// before the connection has recorded its wake.
func TestProxyKeepsTheRecordOfALaterWake(t *testing.T) {
	ctx := context.Background()
	for _, saves := range []bool{true, false} {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.CreateBox(ctx, &types.Box{Name: "b", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusPaused, SnapshotImageID: "im-1"}); err != nil {
			t.Fatal(err)
		}
		fake := &fakeLifecycle{ensureRunningFn: func(ctx context.Context, box *types.Box) (*types.Box, error) {
			woken := *box
			woken.Status, woken.SandboxID = types.StatusRunning, "sb-2"
			if saves {
				if err := st.UpdateBox(ctx, &woken); err != nil {
					return nil, err
				}
			}
			later, err := st.GetBox(ctx, "b")
			if err != nil {
				return nil, err
			}
			later.Status, later.SandboxID = types.StatusRunning, "sb-3"
			return &woken, st.UpdateBox(ctx, later)
		}}
		var lc types.LifecycleClient = fake
		if saves {
			lc = savingLifecycle{fake, st}
		}
		if _, err := resolveAndWakeBox(ctx, "b", st, lc, nil, io.Discard); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetBox(ctx, "b"); err != nil || got.SandboxID != "sb-3" {
			t.Errorf("client saves %v: record = %+v, %v", saves, got, err)
		}
	}
}
