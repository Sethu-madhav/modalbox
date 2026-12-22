package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// slowCreate blocks the creates of preparation boxes until released.
type slowCreate struct {
	types.LifecycleClient
	started, release chan struct{}
}

func (s slowCreate) Create(ctx context.Context, opts types.CreateOpts) (*types.Box, error) {
	if strings.HasPrefix(opts.Name, "prep-") {
		s.started <- struct{}{}
		<-s.release
	}
	return s.LifecycleClient.Create(ctx, opts)
}

func TestRecipeIsPreparedByOneProcessAtATime(t *testing.T) {
	other := newRecipeRunHarness(t)
	h := newRecipeRunHarness(t) // also sets the state directory both use
	slow := slowCreate{h.rl, make(chan struct{}, 2), make(chan struct{})}
	first := make(chan error, 1)
	deps := h.deps()
	deps.Lifecycle = slow
	go func() { first <- runRecipePrepare(context.Background(), deps, runOptions{Recipe: h.path}) }()
	<-slow.started

	// The first one's box is not on record yet.
	second := make(chan error, 1)
	otherDeps := other.deps()
	otherDeps.Store, otherDeps.Lifecycle = h.st, slow
	go func() { second <- runRecipePrepare(context.Background(), otherDeps, runOptions{Recipe: h.path}) }()
	select {
	case err := <-second:
		if !errors.Is(err, types.ErrBoxExists) || !strings.Contains(err.Error(), "being prepared by another") {
			t.Errorf("second prepare: %v", err)
		}
	case <-slow.started:
		t.Error("a second sandbox is being created")
	case <-time.After(10 * time.Second):
		t.Error("the second prepare hangs")
	}
	close(slow.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if len(h.rl.createOpts) != 1 {
		t.Errorf("%d sandboxes created, want 1", len(h.rl.createOpts))
	}
}

// staleOnce misses the saved snapshot the first time, as if another process
// saved it right after.
type staleOnce struct {
	types.Store
	missed bool
}

func (s *staleOnce) GetSnapshot(ctx context.Context, id string) (*types.Snapshot, error) {
	if !s.missed {
		s.missed = true
		return nil, types.ErrSnapshotNotFound
	}
	return s.Store.GetSnapshot(ctx, id)
}

func TestRecipePreparedMeanwhileIsUsed(t *testing.T) {
	h := newRecipeRunHarness(t)
	if err := runRecipePrepare(context.Background(), h.deps(), runOptions{Recipe: h.path}); err != nil {
		t.Fatal(err)
	}
	deps := h.deps()
	deps.Store = &staleOnce{Store: h.st}
	if err := runRecipePrepare(context.Background(), deps, runOptions{Recipe: h.path}); err != nil {
		t.Fatal(err)
	}
	if h.rl.setups != 1 {
		t.Errorf("setup ran %d times", h.rl.setups)
	}
}
