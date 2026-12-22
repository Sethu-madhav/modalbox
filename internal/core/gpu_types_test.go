package core

import (
	"errors"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestGPUTypesAndCounts(t *testing.T) {
	for in, want := range map[string]string{
		"a10": "A10", "A10:4": "A10:4", "A10G:4": "A10G:4", "rtx-pro-6000": "RTX-PRO-6000",
		"H100!": "H100!", "h100!:2": "H100!:2", "B200+": "B200+", "B300:8": "B300:8", "A100-40GB:02": "A100-40GB:2",
	} {
		got, err := normalizeGPU(in)
		if err != nil || got != want {
			t.Errorf("normalizeGPU(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"T4-80GB", "H100-80GB", "L4-40GB", "A100!", "H200+", "H100+", "B200!", "RTX-PRO-6000-80GB", "RTX",
		"A10:5", "A10G:8", "T4:9", "L4:+2", "L4:", "H100:2!",
	} {
		if got, err := normalizeGPU(in); !errors.Is(err, types.ErrInvalidProfile) {
			t.Errorf("normalizeGPU(%q) = (%q, %v), want ErrInvalidProfile", in, got, err)
		}
	}
	for in, want := range map[string]string{
		"NVIDIA RTX PRO 6000 Blackwell Server Edition\n": "RTX-PRO-6000",
		"NVIDIA RTX 6000 Ada Generation\n":               "",
		"NVIDIA B300\nNVIDIA B300\n":                     "B300:2",
		"NVIDIA H200 NVL\n":                              "H200",
	} {
		if got := grantedGPUFromNvidiaSMI(in); got != want {
			t.Errorf("grantedGPUFromNvidiaSMI(%q) = %q, want %q", in, got, want)
		}
	}
}
