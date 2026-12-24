package core

import (
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Estimates are priced from types.ProfileFloor, so it must equal what the
// profiles really request from Modal.
func TestProfileFloorMatchesRegistry(t *testing.T) {
	for _, name := range []types.ProfileName{types.ProfileDev, types.ProfileLite, types.ProfileGPU} {
		p, err := GetProfile(name)
		if err != nil {
			t.Fatal(err)
		}
		cpu, mem := types.ProfileFloor(p.Name)
		if cpu != p.CPUFloor || mem != p.MemoryFloorMB {
			t.Errorf("%s: ProfileFloor = (%v, %d), profile requests (%v, %d)", p.Name, cpu, mem, p.CPUFloor, p.MemoryFloorMB)
		}
	}
}
