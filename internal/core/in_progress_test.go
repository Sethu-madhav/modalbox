package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

type hookedBackend struct {
	*fakeBackend
	onCreate func() error
}

func (b hookedBackend) CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error) {
	if err := b.onCreate(); err != nil {
		return nil, err
	}
	return b.fakeBackend.CreateSandbox(ctx, req)
}

func TestReapSeesCreatesInOtherProcesses(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	client := func(b sandboxBackend) *ModalClient {
		c, err := NewModalClient(nil, WithLockDir(dir), withBackend(b))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	reaper := client(newFakeBackend())
	created := time.Now().Add(-time.Hour)
	terminable := func(box string) bool {
		sb := ManagedSandbox{SandboxID: "sb-new", Tags: buildSandboxTags(box, types.ProfileGPU, "L4", nil, created)}
		plan := PlanReap([]ManagedSandbox{sb}, nil, ReapOptions{OlderThan: DefaultReapMinAge, LocalHost: LocalHostTag(), InProgress: reaper.BoxInProgress})
		if len(plan.Orphans) != 1 {
			t.Fatalf("plan = %+v", plan)
		}
		return plan.Orphans[0].Terminable
	}

	var createErr error
	creator := client(hookedBackend{newFakeBackend(), func() error {
		if terminable("a") {
			t.Error("reap would terminate a sandbox that is being created")
		}
		if !terminable("other") {
			t.Error("an unrelated orphan is kept")
		}
		return createErr
	}})
	opts := types.CreateOpts{Name: "a", Profile: types.ProfileGPU, GPU: "L4"}
	createErr = errors.New("no capacity")
	if _, err := creator.Create(ctx, opts); err == nil {
		t.Fatal("create should fail")
	}
	if !terminable("a") {
		t.Error("a failed create still counts as in progress")
	}
	createErr = nil
	if _, err := creator.Create(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if terminable("a") {
		t.Error("reap would terminate a sandbox whose box is about to be recorded")
	}
	// The mark does not keep anyone from creating the box again.
	if _, err := client(newFakeBackend()).Create(ctx, opts); err != nil {
		t.Fatal(err)
	}

	// A wake holds the box's lock until the new sandbox is recorded.
	release, err := creator.lockBox(ctx, "w")
	if err != nil {
		t.Fatal(err)
	}
	if terminable("w") {
		t.Error("reap would terminate the sandbox of a box that is being woken")
	}
	release()
	if !terminable("w") {
		t.Error("a woken box still counts as in progress")
	}
}
