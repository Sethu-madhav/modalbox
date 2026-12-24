package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func init() {
	closeControlMaster = func(context.Context, string) error { return nil }
}

// newPauseHub returns a hub with one running box.
func newPauseHub(t *testing.T, pause func(ctx context.Context, box *types.Box) (*types.Box, error)) (*Server, *store.SQLiteStore) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateBox(context.Background(), &types.Box{Name: "ml", SandboxID: "sb-1", AuthToken: "1", Status: types.StatusRunning}); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(ServerConfig{Addr: "127.0.0.1:0", Store: st, Lifecycle: &mockLifecycle{pauseF: pause}})
	if err != nil {
		t.Fatal(err)
	}
	return srv, st
}

func requestPause(ctx context.Context, srv *Server) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, newLocalRequest(http.MethodPost, "http://127.0.0.1:4321/api/v1/boxes/ml/pause", nil).WithContext(ctx))
	return rr
}

func TestHubFinishesAPauseWhenTheClientHangsUp(t *testing.T) {
	var closed string
	defer func(old func(context.Context, string) error) { closeControlMaster = old }(closeControlMaster)
	closeControlMaster = func(_ context.Context, host string) error { closed = host; return nil }

	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	srv, st := newPauseHub(t, func(pctx context.Context, box *types.Box) (*types.Box, error) {
		if closed != box.SSHHost() {
			t.Errorf("closed the SSH connection of %q before the pause", closed)
		}
		hangUp()
		if d, ok := pctx.Deadline(); !ok || time.Until(d) < types.SnapshotTimeout {
			t.Errorf("deadline of the pause = %v, %v", d, ok)
		}
		if err := pctx.Err(); err != nil {
			return nil, err
		}
		paused := cloneBox(box)
		paused.Status, paused.SnapshotImageID = types.StatusPaused, "im-1"
		return paused, nil
	})
	if rr := requestPause(ctx, srv); rr.Code != http.StatusOK {
		t.Errorf("status %d: %s", rr.Code, rr.Body)
	}
	got, err := st.GetBox(context.Background(), "ml")
	if err != nil || got.Status != types.StatusPaused || got.SnapshotImageID != "im-1" {
		t.Errorf("record = %+v, %v", got, err)
	}
	if events, err := st.ListEvents(context.Background(), "ml", 10); err != nil || len(events) != 1 || events[0].Event != types.EventPaused {
		t.Errorf("events = %+v, %v", events, err)
	}
}

// The caller of ListenAndServe closes the store when it returns.
func TestHubShutdownWaitsForAPause(t *testing.T) {
	for name, tc := range map[string]struct {
		hasSnapshot bool
		wantErr     bool
	}{
		"which has its snapshot":       {hasSnapshot: true},
		"which waits for its snapshot": {wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			pausing := make(chan struct{})
			srv, st := newPauseHub(t, func(pctx context.Context, box *types.Box) (*types.Box, error) {
				close(pausing)
				<-pctx.Done() // by the shutdown
				if !tc.hasSnapshot {
					return nil, pctx.Err()
				}
				time.Sleep(100 * time.Millisecond) // ending the sandbox
				paused := cloneBox(box)
				paused.Status = types.StatusPaused
				return paused, nil
			})
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			go requestPause(context.Background(), srv)
			<-pausing
			served := make(chan error, 1)
			go func() { served <- srv.ListenAndServe(ctx) }()
			stop()
			var err error
			select {
			case err = <-served:
			case <-time.After(30 * time.Second):
				t.Fatal("the hub does not stop")
			}
			if (err != nil) != tc.wantErr || tc.wantErr && (!errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), `"ml"`)) {
				t.Errorf("error = %v", err)
			}
			if got, err := st.GetBox(context.Background(), "ml"); err != nil || (got.Status == types.StatusPaused) != tc.hasSnapshot {
				t.Errorf("record = %+v, %v", got, err)
			}
			if rr := requestPause(context.Background(), srv); rr.Code != http.StatusServiceUnavailable {
				t.Errorf("a pause after the shutdown: %d", rr.Code)
			}
		})
	}
}

func TestHubNamesPausesItDidNotWaitFor(t *testing.T) {
	var pauses pauseTracker
	_, done, ok := pauses.start(context.Background(), "slow")
	if !ok {
		t.Fatal("refused")
	}
	pauses.stop()
	if err := pauses.wait(time.Millisecond); err == nil || !strings.Contains(err.Error(), "slow") {
		t.Errorf("error = %v", err)
	}
	done(nil)
	if err := pauses.wait(time.Minute); err != nil {
		t.Errorf("error = %v", err)
	}
}
