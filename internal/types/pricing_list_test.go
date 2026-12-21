package types

import (
	"testing"
	"time"
)

func TestPricingGPUPreferenceLists(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC)
	since := now.Add(-20 * time.Minute)

	unknown := &Box{Profile: ProfileGPU, GPU: "L4,A10G,A100-80GB", Status: StatusRunning, LastActiveAt: since}
	if got := EstimateHourlyRate(unknown); got != 2.6892 {
		t.Fatalf("unknown-grant rate = %v, want 2.6892 (most expensive choice)", got)
	}
	if !EstimateIsUpperBound(unknown) {
		t.Fatalf("expected upper bound for list without granted type")
	}
	if got := FormatBurnEstimate(unknown, now); got != "<=$2.69/hr (up 20m)" {
		t.Fatalf("burn = %q", got)
	}

	granted := &Box{Profile: ProfileGPU, GPU: "L4,A10G,A100-80GB", GPUGranted: "A10G", Status: StatusRunning, LastActiveAt: since}
	if got := EstimateHourlyRate(granted); got != 0.99 {
		t.Fatalf("granted rate = %v, want 0.99", got)
	}
	if EstimateIsUpperBound(granted) {
		t.Fatalf("granted box must not be an upper bound")
	}
	if got := FormatBurnEstimate(granted, now); got != "~$0.99/hr (up 20m)" {
		t.Fatalf("granted burn = %q", got)
	}

	single := &Box{Profile: ProfileGPU, GPU: "H100:2", Status: StatusRunning}
	if EstimateIsUpperBound(single) || EstimateHourlyRate(single) != 8.5824 {
		t.Fatalf("single = %v upper=%v", EstimateHourlyRate(single), EstimateIsUpperBound(single))
	}

	if got := EstimateHourlyRate(&Box{Profile: ProfileGPU, GPU: "L40S", Status: StatusRunning}); got != 1.9908 {
		t.Fatalf("L40S rate = %v", got)
	}

	paused := &Box{Profile: ProfileGPU, GPU: "L4,A10G", Status: StatusPaused}
	if EstimateHourlyRate(paused) != 0 {
		t.Fatalf("paused list box must cost 0")
	}
	if n := CountUpperBoundEstimates([]*Box{unknown, granted, single, paused, nil}); n != 1 {
		t.Fatalf("CountUpperBoundEstimates = %d, want 1", n)
	}
	if got := SplitGPUList(" L4 ,, A10G "); len(got) != 2 || got[0] != "L4" || got[1] != "A10G" {
		t.Fatalf("SplitGPUList = %v", got)
	}
	if (&Box{}).GPUPreferences() != nil {
		t.Fatalf("no GPU should give nil preferences")
	}
}
