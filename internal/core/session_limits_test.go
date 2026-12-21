package core

import (
	"context"
	"strings"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newStoreClient(t *testing.T, fb sandboxBackend) (*ModalClient, *store.SQLiteStore) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	client, err := NewModalClient(&types.Config{},
		WithCredentials(&Credentials{TokenID: "ak-test", TokenSecret: "as-test", Source: "env"}),
		WithStore(st), WithLockDir(t.TempDir()), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient: %v", err)
	}
	t.Cleanup(client.Close)
	return client, st
}

func TestPersistentCreateRecordsRequestedSessionLimits(t *testing.T) {
	rejectOptions := modal.InvalidError{Exception: "unknown experimental option: persistent_sandbox_session_timeout"}
	noPersistent := modal.InvalidError{Exception: "Persistent Sandboxes are not available for this workspace yet."}
	for _, tc := range []struct {
		name              string
		errs              []error
		idle, session     int
		wantPrefix        string
		wantWarningLogged bool
	}{
		{"options accepted", nil, 1800, 7200, "sx-", false},
		{"options rejected", []error{rejectOptions}, 300, 3600, "sx-", true},
		// V1 sandboxes take the limits as ordinary create parameters.
		{"options rejected, then V1 fallback", []error{rejectOptions, noPersistent}, 1800, 7200, "sb-", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fb := newFakeBackend()
			fb.createErrs = tc.errs
			client, st := newStoreClient(t, fb)
			box, err := client.Create(ctx, types.CreateOpts{Name: "api", Profile: types.ProfileDev, IdleSecs: 1800, SessionSecs: 7200})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if !strings.HasPrefix(box.SandboxID, tc.wantPrefix) || box.IdleSecs != tc.idle || box.SessionSecs != tc.session {
				t.Errorf("box = %s idle=%d session=%d, want %s* idle=%d session=%d", box.SandboxID, box.IdleSecs, box.SessionSecs, tc.wantPrefix, tc.idle, tc.session)
			}
			events, err := st.ListEvents(ctx, "api", 10)
			if err != nil {
				t.Fatal(err)
			}
			logged := len(events) == 1 && events[0].Event == types.EventWarning && strings.Contains(events[0].Detail, "requested 1800s and 7200s")
			if logged != tc.wantWarningLogged {
				t.Errorf("events = %+v, want warning logged = %v", events, tc.wantWarningLogged)
			}
		})
	}
}

func TestTagsRejectedPhaseTimesTheRejectedAttempt(t *testing.T) {
	const delay = 30 * time.Millisecond
	fb := newFakeBackend()
	fb.createDelay = delay
	fb.createErrs = []error{modal.InvalidError{Exception: "tag value is not allowed"}}
	client, _ := newStoreClient(t, fb)

	rec := timing.NewRecorder()
	ctx := timing.WithRecorder(context.Background(), rec)
	if _, err := client.Create(ctx, types.CreateOpts{Name: "g", Profile: types.ProfileGPU, GPU: "T4"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, p := range rec.Phases() {
		if p.Name == "create.tags_rejected" {
			if p.Duration() < delay {
				t.Fatalf("create.tags_rejected = %v, want at least %v", p.Duration(), delay)
			}
			return
		}
	}
	t.Fatalf("no create.tags_rejected phase in %+v", rec.Phases())
}
