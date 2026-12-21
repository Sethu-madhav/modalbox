package core

import (
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Estimates are priced from types.ProfileFloor, so it must equal what the
// profiles really request from Modal.
func TestProfileFloorMatchesRegistry(t *testing.T) {
	for _, p := range ListProfiles() {
		cpu, mem := types.ProfileFloor(p.Name)
		if cpu != p.CPUFloor || mem != p.MemoryFloorMB {
			t.Errorf("%s: ProfileFloor = (%v, %d), profile requests (%v, %d)", p.Name, cpu, mem, p.CPUFloor, p.MemoryFloorMB)
		}
	}
}
