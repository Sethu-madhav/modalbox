package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func runningBoxes(n int) []*types.Box {
	boxes := make([]*types.Box, n)
	for i := range boxes {
		boxes[i] = &types.Box{Name: fmt.Sprintf("b%02d", i), SandboxID: fmt.Sprintf("sb-%d", i), Status: types.StatusRunning}
	}
	return boxes
}

func paused(b *types.Box) *types.Box {
	cp := *b
	cp.Status = types.StatusPaused
	cp.SnapshotImageID = "im-" + b.Name
	return &cp
}

var quotedBox = regexp.MustCompile(`box "(b\d+)"`)

// boxesIn returns the boxes that text has a line about, in that order.
func boxesIn(text string) []string {
	var names []string
	for _, m := range quotedBox.FindAllStringSubmatch(text, -1) {
		names = append(names, m[1])
	}
	return names
}

// The time in these tests is that of synctest, so nothing really waits.

func TestPauseAllPausesSeveralBoxesAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boxes := runningBoxes(20)
		var out, errOut bytes.Buffer
		var now, most atomic.Int32
		start := time.Now()
		err := pauseAllBoxes(context.Background(), boxes, func(ctx context.Context, b *types.Box) (*types.Box, error) {
			if n := now.Add(1); n > most.Load() {
				most.Store(n)
			}
			defer now.Add(-1)
			// A box that had to wait for others still has all of its time.
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < types.PauseTimeout {
				t.Errorf("%s has %s left when its pause starts", b.Name, time.Until(deadline))
			}
			// Later boxes are faster, so they end in another order.
			i := slices.Index(boxes, b)
			select {
			case <-time.After(types.SnapshotTimeout - time.Duration(i)*time.Second):
				return paused(b), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}, &out, &errOut)
		if err != nil {
			t.Fatal(err)
		}
		if most.Load() != pauseAllConcurrency {
			t.Errorf("%d boxes were paused at once, want %d", most.Load(), pauseAllConcurrency)
		}
		if took := time.Since(start); took > 3*types.SnapshotTimeout {
			t.Errorf("20 boxes took %s", took)
		}
		var want strings.Builder
		for _, b := range boxes {
			fmt.Fprintf(&want, "Paused box %q ($0/hr idle).\n  Snapshot: im-%s\n", b.Name, b.Name)
		}
		want.WriteString("Paused 20 box(es) ($0/hr idle).\n")
		if out.String() != want.String() {
			t.Errorf("output:\n%s\nwant:\n%s", out.String(), want.String())
		}
	})
}

func TestPauseAllWithAPauseThatHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boxes := runningBoxes(12)
		var out, errOut bytes.Buffer
		err := pauseAllBoxes(context.Background(), boxes, func(ctx context.Context, b *types.Box) (*types.Box, error) {
			switch b.Name {
			case "b00":
				<-ctx.Done()
				return nil, ctx.Err()
			case "b02":
				return nil, errors.New("modal 500")
			case "b03":
				return nil, types.PausedNotSavedError(b, errors.New("disk full"))
			}
			time.Sleep(time.Second)
			return paused(b), nil
		}, &out, &errOut)
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, types.ErrPausedNotSaved) || !strings.Contains(err.Error(), "modal 500") {
			t.Errorf("error = %v", err)
		}
		if got := boxesIn(out.String()); len(got) != 9 || !slices.IsSorted(got) || !strings.Contains(out.String(), "Paused 9 box(es)") {
			t.Errorf("output:\n%s", out.String())
		}
		for _, want := range []string{
			"Pausing 12 boxes, up to 8 at a time: b00, b01,",
			"After 30s: 9 of 12 paused; still pausing b00; failed: b02, b03\n",
			// b03 is paused, only its record is not saved.
			"May still be running and billed: b00, b02.",
		} {
			if !strings.Contains(errOut.String(), want) {
				t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
			}
		}
	})
}

func TestPauseAllInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, interrupt := context.WithCancel(context.Background())
		defer interrupt()
		boxes := runningBoxes(12)
		var out, errOut bytes.Buffer
		var mu sync.Mutex
		var begun []string
		time.AfterFunc(time.Minute, interrupt)
		err := pauseAllBoxes(ctx, boxes, func(ctx context.Context, b *types.Box) (*types.Box, error) {
			mu.Lock()
			begun = append(begun, b.Name)
			mu.Unlock()
			if b.Name == "b01" || b.Name == "b04" { // the snapshot exists, so the rest ignores ctx
				time.Sleep(2 * time.Minute)
				return paused(b), nil
			}
			<-ctx.Done()
			return nil, fmt.Errorf("snapshot gpu sandbox %s: %w", b.SandboxID, ctx.Err())
		}, &out, &errOut)
		if !errors.Is(err, context.Canceled) || !errors.Is(err, errPauseNotStarted) {
			t.Errorf("error = %v", err)
		}
		if slices.Sort(begun); !slices.Equal(begun, []string{"b00", "b01", "b02", "b03", "b04", "b05", "b06", "b07"}) {
			t.Errorf("pauses begun: %v", begun)
		}
		if got := boxesIn(out.String()); !slices.Equal(got, []string{"b01", "b04"}) {
			t.Errorf("reported as paused: %v", got)
		}
		if got := boxesIn(errOut.String()); len(got) != 10 || !slices.IsSorted(got) {
			t.Errorf("reported as not paused: %v", got)
		}
		if n := strings.Count(errOut.String(), errPauseNotStarted.Error()); n != 4 {
			t.Errorf("%d boxes reported as not started, want 4:\n%s", n, errOut.String())
		}
		if want := "May still be running and billed: b00, b02, b03, b05, b06, b07, b08, b09, b10, b11."; !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
		}
	})
}

func TestPauseAllThroughAHub(t *testing.T) {
	// So that no SSH connection of the user is looked at.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	boxes := runningBoxes(5)
	var waiting sync.WaitGroup
	waiting.Add(len(boxes))
	all := make(chan struct{})
	go func() { waiting.Wait(); close(all) }()
	giveUp, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(boxes)
			return
		}
		name := strings.Split(r.URL.Path, "/")[4]
		// No pause ends before all have begun.
		waiting.Done()
		select {
		case <-all:
		case <-giveUp.Done():
			t.Errorf("%s is paused alone", name)
		}
		if name == "b03" {
			http.Error(w, `{"error":"no snapshot"}`, http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(paused(&types.Box{Name: name, SandboxID: "sb-1"}))
	}))
	defer hub.Close()

	var out, errOut bytes.Buffer
	err := runPauseAll(context.Background(), &types.Config{HubURL: hub.URL}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "pause b03: ") || !strings.Contains(err.Error(), "no snapshot") {
		t.Errorf("error = %v", err)
	}
	if got := boxesIn(out.String()); !slices.Equal(got, []string{"b00", "b01", "b02", "b04"}) {
		t.Errorf("paused: %v", got)
	}
}
