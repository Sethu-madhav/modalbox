package core

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestSnapshotTimeLimits(t *testing.T) {
	for ttl, want := range map[time.Duration]time.Duration{0: modal.NoExpiryTTL, modal.NoExpiryTTL: modal.NoExpiryTTL, time.Hour: time.Hour} {
		// The SDK reads a zero Timeout as 55 seconds.
		if p := snapshotParams(ttl); p.TTL != want || p.Timeout < 10*time.Minute {
			t.Errorf("snapshotParams(%s) = %+v", ttl, p)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond) // the snapshot
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	hub := NewHubClient(srv.URL, "")
	if hub.pauseClient.Timeout <= types.SnapshotTimeout {
		t.Errorf("the hub client gives up a pause after %s", hub.pauseClient.Timeout)
	}
	hub.actionClient.Timeout = 50 * time.Millisecond
	if _, err := hub.PauseBox(context.Background(), "b"); err != nil && errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a pause is given up as early as other actions: %v", err)
	}
}

// A box can be locked for as long as a snapshot takes, so waiting for it has to
// respect the caller's deadline, inside a process and across processes.
func TestWaitingForABusyBoxEndsWithTheContext(t *testing.T) {
	dir := t.TempDir()
	newClient := func() *ModalClient {
		c, err := NewModalClient(nil, WithLockDir(dir), withBackend(newFakeBackend()))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	holder := newClient()
	release, err := holder.lockBox(context.Background(), "b")
	if err != nil {
		t.Fatal(err)
	}
	box := &types.Box{Name: "b", SandboxID: "sb-1", Profile: types.ProfileGPU}
	other := newClient()
	for name, c := range map[string]*ModalClient{"same process": holder, "other process": other} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		if _, err := c.Pause(ctx, box); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: Pause error = %v", name, err)
		}
		cancel()
	}
	release()
	again, err := other.lockBox(context.Background(), "b")
	if err != nil {
		t.Fatalf("lock not usable after a wait that was given up: %v", err)
	}
	again()
}
