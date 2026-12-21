package types

import (
	"math"
	"testing"
)

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// The hourly figures are Modal's list prices as read on PriceTableDate.
func TestGPUHourlyRateMatchesListPrices(t *testing.T) {
	want := map[string]float64{
		"T4": 0.54, "L4": 0.7416, "A10": 0.99, "A10G": 0.99, "L40S": 1.9908,
		"A100": 2.1888, "A100-40GB": 2.1888, "A100-80GB": 2.6892,
		"RTX-PRO-6000": 3.3912, "H100": 4.2912, "H200": 4.9896,
		"B200": 7.4916, "B300": 8.9892,
		"h100:4": 17.1648, "": 0,
	}
	for spec, rate := range want {
		if got := GPUHourlyRate(spec); !approx(got, rate) {
			t.Errorf("GPUHourlyRate(%q) = %v, want %v", spec, got, rate)
		}
	}
	for _, g := range SupportedGPUs {
		if _, ok := gpuUSDPerSecond[g]; !ok {
			t.Errorf("supported GPU %s has no list price", g)
		}
	}
}

func TestEstimateIncludesReservedCPUAndMemory(t *testing.T) {
	const core, gib = 0.141912, 0.024012
	for _, tc := range []struct {
		box  Box
		want float64
	}{
		{Box{Profile: ProfileDev}, 0.5*core + 0.5*gib},
		{Box{Profile: ProfileLite}, 0.25*core + 0.25*gib},
		// The gpu profile reserves no CPU or memory.
		{Box{Profile: ProfileGPU, GPU: "T4"}, 0.54},
	} {
		tc.box.Status = StatusRunning
		if got := EstimateHourlyRate(&tc.box); math.Abs(got-tc.want) > 1e-6 {
			t.Errorf("%s estimate = %v, want %v", tc.box.Profile, got, tc.want)
		}
	}
}
