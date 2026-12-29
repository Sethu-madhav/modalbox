package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// hookInventory hands each terminate to a function.
type hookInventory struct {
	fakeInventory
	terminate func(ctx context.Context, id string) error
}

func (h *hookInventory) TerminateSandbox(ctx context.Context, id string) error {
	return h.terminate(ctx, id)
}

// orphans returns n orphans, the oldest first, as reap sorts them.
func orphans(n int, now time.Time) []core.ManagedSandbox {
	var out []core.ManagedSandbox
	for i := range n {
		out = append(out, tagged(fmt.Sprintf("sb-%02d", i), fmt.Sprintf("box-%02d", i), "mac", now.Add(-time.Hour*time.Duration(100-i))))
	}
	return out
}

func reapIDs(rs []reapResult) []string {
	ids := []string{}
	for _, r := range rs {
		ids = append(ids, r.SandboxID)
	}
	return ids
}

func reapJSON(t *testing.T, ctx context.Context, inv core.SandboxInventory, st types.Store, opts reapOptions, now time.Time) (reapOutput, string, error) {
	t.Helper()
	opts.OlderThan, opts.LocalHost, opts.Yes = core.DefaultReapMinAge, "mac", true
	var out, errOut bytes.Buffer
	runErr := runReap(ctx, inv, st, "modalbox", opts, now, true, &out, &errOut)
	var result reapOutput
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("%v in:\n%s", err, out.String())
	}
	return result, errOut.String(), runErr
}

func TestReapTerminatesSeveralAtOnce(t *testing.T) {
	now := time.Now()
	const n = 20
	var mu sync.Mutex
	inFlight, highest := 0, 0
	full := make(chan struct{})
	open := sync.OnceFunc(func() { close(full) })
	inv := &hookInventory{fakeInventory: fakeInventory{sandboxes: orphans(n, now)}}
	inv.terminate = func(_ context.Context, id string) error {
		mu.Lock()
		inFlight++
		highest = max(highest, inFlight)
		if inFlight == core.ParallelCalls {
			open()
		}
		mu.Unlock()
		defer func() { mu.Lock(); inFlight--; mu.Unlock() }()
		select {
		case <-full:
		case <-time.After(20 * time.Second):
			open() // one timeout is enough
			return errors.New("the others never started")
		}
		if id == "sb-03" || id == "sb-11" {
			return errors.New("modal said no to " + id)
		}
		return nil
	}
	got, stderr, err := reapJSON(t, context.Background(), inv, newReapStore(t), reapOptions{}, now)
	if highest != core.ParallelCalls {
		t.Errorf("%d terminates at once, want %d", highest, core.ParallelCalls)
	}
	var want []string
	for i := range n {
		if i != 3 && i != 11 {
			want = append(want, fmt.Sprintf("sb-%02d", i))
		}
	}
	if ids := reapIDs(got.Terminated); !reflect.DeepEqual(ids, want) {
		t.Errorf("terminated %v, want %v", ids, want)
	}
	if ids := reapIDs(got.Failed); !reflect.DeepEqual(ids, []string{"sb-03", "sb-11"}) || got.Failed[0].Error != "modal said no to sb-03" {
		t.Errorf("failed = %+v", got.Failed)
	}
	if want := "Error terminating sb-03: modal said no to sb-03\nError terminating sb-11: modal said no to sb-11\n"; stderr != want {
		t.Errorf("stderr = %q, want %q", stderr, want)
	}
	if err == nil || err.Error() != "modal said no to sb-03\nmodal said no to sb-11" {
		t.Errorf("error = %v", err)
	}
}

func TestReapInterrupted(t *testing.T) {
	now := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inv := &hookInventory{fakeInventory: fakeInventory{sandboxes: orphans(20, now)}}
	var mu sync.Mutex
	started := map[string]bool{}
	inv.terminate = func(ctx context.Context, id string) error {
		mu.Lock()
		started[id] = true
		if len(started) == core.ParallelCalls {
			cancel()
		}
		mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Second):
			cancel() // the others never started
		}
		switch id {
		case "sb-00": // ended just in time
			return nil
		case "sb-01": // cancelled before the request
			return fmt.Errorf("read tags: %w", status.Error(codes.Canceled, "context canceled"))
		case "sb-02": // failed by itself
			return errors.New("modal said no")
		}
		return fmt.Errorf("%w: %w", core.ErrEndUnknown, status.Error(codes.Canceled, "context canceled"))
	}
	got, _, err := reapJSON(t, ctx, inv, newReapStore(t), reapOptions{}, now)
	if len(started) != core.ParallelCalls {
		t.Errorf("%d terminates started, want none after the interrupt", len(started))
	}
	if ids := reapIDs(got.Terminated); !reflect.DeepEqual(ids, []string{"sb-00"}) {
		t.Errorf("terminated %v", ids)
	}
	if len(got.Failed) != 19 || err == nil {
		t.Fatalf("%d failed, error %v", len(got.Failed), err)
	}
	for _, f := range got.Failed {
		want := f.SandboxID + " was not terminated"
		switch {
		case f.SandboxID == "sb-02":
			want = "modal said no"
		case f.SandboxID != "sb-01" && started[f.SandboxID]:
			want = f.SandboxID + " may or may not have ended"
		}
		if !strings.Contains(f.Error, want) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %q, want %q, also in:\n%v", f.SandboxID, f.Error, want, err)
		}
	}
}

// One terminate that never returns must not keep the others waiting.
func TestReapTerminatesTheOthersWhileOneHangs(t *testing.T) {
	now := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inv := &hookInventory{fakeInventory: fakeInventory{sandboxes: orphans(20, now)}}
	var mu sync.Mutex
	ended := 0
	inv.terminate = func(ctx context.Context, id string) error {
		if id == "sb-00" {
			select {
			case <-ctx.Done():
				return fmt.Errorf("%w: %w", core.ErrEndUnknown, ctx.Err())
			case <-time.After(20 * time.Second):
				return errors.New("the others never ended")
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if ended++; ended == 19 {
			cancel()
		}
		return nil
	}
	got, _, err := reapJSON(t, ctx, inv, newReapStore(t), reapOptions{}, now)
	if len(got.Terminated) != 19 || len(got.Failed) != 1 || err == nil || !strings.Contains(err.Error(), "sb-00 may or may not have ended") {
		t.Errorf("terminated %v, failed %+v, error %v", reapIDs(got.Terminated), got.Failed, err)
	}
}

// Two leftovers of one box: looking whether the box is in progress takes its
// locks for a moment, which must not look like a wake to the other check.
func TestReapChecksOneSandboxAtATime(t *testing.T) {
	now := time.Now()
	const n = 30
	sandboxes := orphans(n, now)
	for i := range sandboxes {
		sandboxes[i].Tags[core.TagBox] = "same"
	}
	var mu sync.Mutex
	planned, held := 0, false
	inProgress := func(string) bool {
		mu.Lock()
		if planned++; planned <= n { // while making the plan
			mu.Unlock()
			return false
		}
		if held {
			mu.Unlock()
			return true
		}
		held = true
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		held = false
		mu.Unlock()
		return false
	}
	inv := &hookInventory{fakeInventory: fakeInventory{sandboxes: sandboxes}, terminate: func(context.Context, string) error { return nil }}
	got, _, err := reapJSON(t, context.Background(), inv, newReapStore(t), reapOptions{InProgress: inProgress}, now)
	if err != nil || len(got.Terminated) != n {
		t.Errorf("terminated %d of %d, skipped %+v, error %v", len(got.Terminated), n, got.Skipped, err)
	}
}

type brokenStore struct {
	types.Store
	calls int
}

func (b *brokenStore) ListBoxes(ctx context.Context) ([]*types.Box, error) {
	if b.calls++; b.calls > 1 {
		return nil, errors.New("disk full")
	}
	return b.Store.ListBoxes(ctx)
}

func TestReapNamesSandboxesItCouldNotCheck(t *testing.T) {
	now := time.Now()
	inv := &hookInventory{fakeInventory: fakeInventory{sandboxes: orphans(2, now)}, terminate: func(_ context.Context, id string) error {
		t.Errorf("terminated %s without knowing who uses it", id)
		return nil
	}}
	got, _, err := reapJSON(t, context.Background(), inv, &brokenStore{Store: newReapStore(t)}, reapOptions{}, now)
	if len(got.Failed) != 2 || got.Failed[0].Error != "disk full" {
		t.Errorf("failed = %+v", got.Failed)
	}
	if err == nil || !strings.Contains(err.Error(), "sb-00") || !strings.Contains(err.Error(), "sb-01") {
		t.Errorf("error %v does not name the sandboxes", err)
	}
}
