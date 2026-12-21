package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// imageBackend adds deletable images to fakeBackend: creating a sandbox from an
// image in gone fails the way modalSDKBackend.CreateSandbox does.
type imageBackend struct {
	*fakeBackend
	gone      map[string]bool
	deleted   []string
	deleteErr error
}

func newImageBackend() *imageBackend {
	return &imageBackend{fakeBackend: newFakeBackend(), gone: map[string]bool{}}
}

func (b *imageBackend) CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error) {
	if id := req.Image.ImageID; b.gone[id] {
		return nil, fmt.Errorf("load modal image %q: %w", id, modal.NotFoundError{Exception: fmt.Sprintf("Image '%s' not found", id)})
	}
	return b.fakeBackend.CreateSandbox(ctx, req)
}

func (b *imageBackend) DeleteImage(_ context.Context, id string) error {
	if b.deleteErr != nil {
		return b.deleteErr
	}
	if b.gone[id] {
		return modal.NotFoundError{Exception: "Image '" + id + "' not found"}
	}
	b.gone[id] = true
	b.deleted = append(b.deleted, id)
	return nil
}

func createGPUBox(t *testing.T, client *ModalClient, st types.Store, name string) *types.Box {
	t.Helper()
	box, err := client.Create(context.Background(), types.CreateOpts{Name: name, Profile: types.ProfileGPU, GPU: "T4"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := st.CreateBox(context.Background(), box); err != nil {
		t.Fatalf("CreateBox: %v", err)
	}
	return box
}

func mustGetBox(t *testing.T, st types.Store, name string) *types.Box {
	t.Helper()
	box, err := st.GetBox(context.Background(), name)
	if err != nil {
		t.Fatalf("GetBox(%s): %v", name, err)
	}
	return box
}

func exitByItself(sb *fakeSandbox, exitSnapshotID string) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.terminated = true
	sb.exitSnapshotID = exitSnapshotID
}

func TestPauseSnapshotIsKeptAndPreferredOverExitSnapshot(t *testing.T) {
	ctx := context.Background()
	fb := newImageBackend()
	client, st := newStoreClient(t, fb)
	box := createGPUBox(t, client, st, "ml")

	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	sb := fb.sandboxes[box.SandboxID]
	if sb.lastSnapTTL != modal.NoExpiryTTL {
		t.Errorf("pause snapshot TTL = %v, want NoExpiryTTL", sb.lastSnapTTL)
	}
	stored := mustGetBox(t, st, "ml")
	info := stored.SnapshotInfo
	if info == nil || !info.NoExpiry || info.Kind != types.ImageKindPause || info.CreatedAt.IsZero() || !stored.SnapshotIsFinal() {
		t.Fatalf("stored snapshot info = %+v", info)
	}
	if w := types.BoxSnapshotWarning(stored, time.Now().AddDate(2, 0, 0)); w != "" {
		t.Errorf("permanent snapshot warned: %s", w)
	}

	// Terminate also makes Modal take an exit snapshot, which expires.
	exitByItself(sb, "im-exit")
	woken, err := client.EnsureRunning(ctx, paused)
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if woken.SnapshotImageID != paused.SnapshotImageID || woken.SourceImageID != paused.SnapshotImageID {
		t.Errorf("woke from %q (source %q), want pause snapshot %q", woken.SnapshotImageID, woken.SourceImageID, paused.SnapshotImageID)
	}
	if woken.SnapshotIsFinal() {
		t.Error("the snapshot of a running box must not count as its final state")
	}

	// The new sandbox idles out: its exit snapshot is newer than the old image.
	exitByItself(fb.sandboxes[woken.SandboxID], "im-exit-2")
	again, err := client.EnsureRunning(ctx, woken)
	if err != nil {
		t.Fatalf("EnsureRunning after idle exit: %v", err)
	}
	if again.SnapshotImageID != "im-exit-2" {
		t.Errorf("woke from %q, want im-exit-2", again.SnapshotImageID)
	}
}

func TestRefreshStatusRecordsExitSnapshot(t *testing.T) {
	ctx := context.Background()
	fb := newImageBackend()
	client, st := newStoreClient(t, fb)
	box := createGPUBox(t, client, st, "ml")
	exitByItself(fb.sandboxes[box.SandboxID], "im-exit")

	status, err := client.RefreshStatus(ctx, box)
	if err != nil || status != types.StatusPaused {
		t.Fatalf("RefreshStatus = (%q, %v), want paused", status, err)
	}
	stored := mustGetBox(t, st, "ml")
	if stored.SnapshotImageID != "im-exit" || !stored.SnapshotIsFinal() {
		t.Fatalf("exit snapshot not adopted: image=%q info=%+v", stored.SnapshotImageID, stored.SnapshotInfo)
	}
	info := stored.SnapshotInfo
	if !info.CreatedAt.IsZero() || !info.ExpiresAt.Equal(stored.LastActiveAt.Add(types.ModalDefaultImageTTL)) {
		t.Errorf("exit snapshot info = %+v, want unknown creation and earliest expiry", info)
	}

	// A paused box keeps its permanent pause snapshot.
	other := createGPUBox(t, client, st, "render")
	paused, err := client.Pause(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	exitByItself(fb.sandboxes[other.SandboxID], "im-exit-of-paused")
	if _, err := client.RefreshStatus(ctx, paused); err != nil {
		t.Fatal(err)
	}
	if got := mustGetBox(t, st, "render").SnapshotImageID; got != paused.SnapshotImageID {
		t.Errorf("refresh replaced the pause snapshot with %q", got)
	}
}

func TestWakeWithMissingImage(t *testing.T) {
	ctx := context.Background()

	t.Run("expired", func(t *testing.T) {
		fb := newImageBackend()
		client, st := newStoreClient(t, fb)
		box := createGPUBox(t, client, st, "ml")
		paused, err := client.Pause(ctx, box)
		if err != nil {
			t.Fatal(err)
		}
		fb.gone[paused.SnapshotImageID] = true
		_, err = client.EnsureRunning(ctx, paused)
		if !errors.Is(err, types.ErrSnapshotExpired) {
			t.Fatalf("EnsureRunning error = %v, want ErrSnapshotExpired", err)
		}
		for _, want := range []string{"snapshot expired", `box "ml" cannot be recovered`, paused.SnapshotImageID, "modalbox rm ml"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
	})

	t.Run("recovered from the exit snapshot", func(t *testing.T) {
		fb := newImageBackend()
		client, st := newStoreClient(t, fb)
		box := createGPUBox(t, client, st, "ml")
		paused, err := client.Pause(ctx, box)
		if err != nil {
			t.Fatal(err)
		}
		fb.gone[paused.SnapshotImageID] = true
		exitByItself(fb.sandboxes[box.SandboxID], "im-exit")
		woken, err := client.EnsureRunning(ctx, paused)
		if err != nil || woken.SnapshotImageID != "im-exit" || woken.SourceImageID != "im-exit" {
			t.Fatalf("EnsureRunning = (%+v, %v), want a box started from im-exit", woken, err)
		}
	})

	t.Run("exit snapshot expired but an older image is known", func(t *testing.T) {
		fb := newImageBackend()
		client, st := newStoreClient(t, fb)
		box := createGPUBox(t, client, st, "ml")
		box.SnapshotImageID = "im-older"
		if err := st.UpdateBox(ctx, box); err != nil {
			t.Fatal(err)
		}
		exitByItself(fb.sandboxes[box.SandboxID], "im-exit")
		fb.gone["im-exit"] = true
		_, err := client.EnsureRunning(ctx, box)
		if !errors.Is(err, types.ErrSnapshotExpired) || !strings.Contains(err.Error(), "--from im-older") {
			t.Fatalf("EnsureRunning error = %v, want pointer to im-older", err)
		}
		if got := mustGetBox(t, st, "ml").SnapshotImageID; got != "im-older" {
			t.Errorf("box points at %q, want im-older kept", got)
		}
	})

	t.Run("another missing resource is not blamed on the snapshot", func(t *testing.T) {
		fb := newImageBackend()
		client, st := newStoreClient(t, fb)
		box := createGPUBox(t, client, st, "ml")
		paused, err := client.Pause(ctx, box)
		if err != nil {
			t.Fatal(err)
		}
		fb.createErrs = []error{fmt.Errorf("resolve modal secret %q: %w", "hf", modal.NotFoundError{Exception: "Secret 'hf' not found"})}
		if _, err := client.EnsureRunning(ctx, paused); err == nil || errors.Is(err, types.ErrSnapshotExpired) {
			t.Fatalf("EnsureRunning error = %v, want the secret error", err)
		}
	})

	t.Run("create from a missing image", func(t *testing.T) {
		fb := newImageBackend()
		fb.gone["im-base"] = true
		client, _ := newStoreClient(t, fb)
		_, err := client.Create(ctx, types.CreateOpts{Name: "clone", Profile: types.ProfileGPU, GPU: "T4", Image: "im-base"})
		if !errors.Is(err, types.ErrSnapshotExpired) {
			t.Fatalf("Create error = %v, want ErrSnapshotExpired", err)
		}
	})
}

func TestSnapshotWithTTL(t *testing.T) {
	ctx := context.Background()
	fb := newImageBackend()
	client, st := newStoreClient(t, fb)
	box := createGPUBox(t, client, st, "ml")

	if _, err := client.SnapshotWithTTL(ctx, box, 1500*time.Millisecond); !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("fractional TTL error = %v, want ErrInvalidConfig", err)
	}
	id, err := client.SnapshotWithTTL(ctx, box, 48*time.Hour)
	if err != nil {
		t.Fatalf("SnapshotWithTTL: %v", err)
	}
	if got := fb.sandboxes[box.SandboxID].lastSnapTTL; got != 48*time.Hour {
		t.Errorf("TTL sent = %v, want 48h", got)
	}
	if got := mustGetBox(t, st, "ml").SnapshotImageID; got != "" {
		t.Errorf("box adopted expiring image %q", got)
	}
	if err := st.CreateSnapshot(ctx, &types.Snapshot{ID: "base", ImageID: id}); err != nil {
		t.Fatal(err)
	}
	snap, err := st.GetSnapshot(ctx, "base")
	if err != nil || snap.ImageInfo == nil || !snap.ImageInfo.ExpiresAt.Equal(snap.ImageInfo.CreatedAt.Add(48*time.Hour)) {
		t.Fatalf("saved snapshot = (%+v, %v), want a 48h expiry", snap, err)
	}

	if _, err := client.Snapshot(ctx, box); err != nil {
		t.Fatal(err)
	}
	if got := fb.sandboxes[box.SandboxID].lastSnapTTL; got != modal.NoExpiryTTL {
		t.Errorf("default snapshot TTL = %v, want NoExpiryTTL", got)
	}

	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SnapshotWithTTL(ctx, paused, time.Hour); !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("TTL on a paused box: error = %v, want ErrInvalidConfig", err)
	}
}

func TestDeleteImage(t *testing.T) {
	ctx := context.Background()
	fb := newImageBackend()
	client, _ := newStoreClient(t, fb)
	if err := client.DeleteImage(ctx, "ubuntu:24.04"); !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("DeleteImage(tag) = %v, want ErrInvalidConfig", err)
	}
	for i := range 2 { // the second time the image is already gone
		if err := client.DeleteImage(ctx, "im-a"); err != nil {
			t.Errorf("DeleteImage #%d = %v", i+1, err)
		}
	}
	fb.deleteErr = errors.New("unavailable")
	if err := client.DeleteImage(ctx, "im-b"); err == nil {
		t.Error("DeleteImage hid a backend failure")
	}
}
