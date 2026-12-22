package types

import "testing"

func TestBilledGPU(t *testing.T) {
	for _, tc := range []struct {
		gpu, granted, billed string
		upperBound           bool
	}{
		{"H100", "", "H100", false},
		{"H100", "H200", "H100", false}, // upgraded single request
		{"H100,L4", "H200", "H100", false},
		{"A100,H100", "A100-80GB", "A100", false},
		{"B200+,H100", "B300", "B200+", false},
		{"L4,A10", "A10G", "A10", false},
		{"A10,A10G", "A10G", "A10", false}, // two entries, one price
		{"H100:2,H200", "H200", "H200", false},
		{"H100!,H200", "H200", "H200", false},
		// Upgraded H100, or the H200 entry itself.
		{"H100,H200", "H200", "H200", true},
		{"H200,H100", "H200", "H200", true},
		{"A100,A100-80GB", "A100-80GB", "A100-80GB", true},
		{"A100-40GB,A100-80GB", "A100", "A100-80GB", true},
		// Unknown, or not explained by any entry.
		{"L4,A10G", "", "A10G", true},
		{"T4,L4", "H100", "L4", true},
	} {
		box := &Box{Status: StatusRunning, Profile: ProfileGPU, GPU: tc.gpu, GPUGranted: tc.granted}
		if billed, _ := BilledGPU(box); billed != tc.billed || EstimateIsUpperBound(box) != tc.upperBound {
			t.Errorf("%s granted %q: billed as %s, upper bound %v; want %s, %v", tc.gpu, tc.granted, billed, EstimateIsUpperBound(box), tc.billed, tc.upperBound)
		}
		if got, want := EstimateHourlyRate(box), GPUHourlyRate(tc.billed); got != want {
			t.Errorf("%s granted %q: rate %v, want %v", tc.gpu, tc.granted, got, want)
		}
	}
}

func TestGPUNotes(t *testing.T) {
	for spec, want := range map[string]int{"": 0, "B200,H100": 0, "b300:2": 1, "L4,B200+": 1, "B300,B200+": 1} {
		if got := GPUNotes(spec); len(got) != want {
			t.Errorf("GPUNotes(%q) = %v, want %d", spec, got, want)
		}
	}
}
