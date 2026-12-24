package types

import (
	"slices"
	"strconv"
	"strings"
)

// GPUType is a GPU string modalbox accepts for --gpu.
type GPUType struct {
	Name string
	// MaxCount is the most GPUs of this type one sandbox can have.
	MaxCount int
}

// gpuTypes are the strings in Modal's GPU guide
// (https://modal.com/docs/guide/gpu, read 2026-12-21) with the maximum counts
// it gives, plus A10G. Modal Go SDK v0.12.1 does not validate GPU types: it
// upper-cases the string and lets the server decide.
//
//   - A10G is the older name of the A10. The guide no longer has it, but the
//     SDK's protobuf enum and tests do, so it is sent as given.
//   - "H100!" is an H100 that Modal does not upgrade to an H200. The guide
//     lists the string; that meaning comes from third-party documentation.
//   - "B200+" is a B200 or a B300, billed as a B200.
//   - The guide gives no maximum count for RTX-PRO-6000; 8 is modalbox's guess.
var gpuTypes = []GPUType{
	{"T4", 8},
	{"L4", 8},
	{"A10", 4},
	{"A10G", 4},
	{"L40S", 8},
	{"A100", 8},
	{"A100-40GB", 8},
	{"A100-80GB", 8},
	{"RTX-PRO-6000", 8},
	{"H100", 8},
	{"H100!", 8},
	{"H200", 8},
	{"B200", 8},
	{"B200+", 8},
	{"B300", 8},
}

// SupportedGPUs lists the GPU types allowed for the gpu profile, without counts.
var SupportedGPUs = func() []string {
	names := make([]string, len(gpuTypes))
	for i, g := range gpuTypes {
		names[i] = g.Name
	}
	return names
}()

// GPUHelp describes the values --gpu and the MCP tools' gpu argument accept.
var GPUHelp = "GPU type (" + strings.Join(SupportedGPUs, ", ") + "), with an optional count (A100:2), " +
	"or a comma-separated list in order of preference (L4,A10G,A100) that Modal picks from by availability. " +
	"Modal may run H100 on an H200 and A100 on an 80 GB card at the same price; H100! (quote it in a shell) asks for no upgrade. " +
	"B200+ is a B200 or B300 at the B200 price. B300 needs an image with CUDA 13.1 or newer"

// LookupGPU finds a GPU type by its exact, upper-case name.
func LookupGPU(name string) (GPUType, bool) {
	for _, g := range gpuTypes {
		if g.Name == name {
			return g, true
		}
	}
	return GPUType{}, false
}

// splitGPUCount splits "H100:2" into its type and count (1 when not given).
func splitGPUCount(spec string) (name string, count int) {
	name, rawCount, _ := strings.Cut(strings.ToUpper(strings.TrimSpace(spec)), ":")
	if n, err := strconv.Atoi(rawCount); err == nil && n > 0 {
		return name, n
	}
	return name, 1
}

// GPUNotes returns what a user should know before asking for spec, a GPU type
// or preference list.
func GPUNotes(spec string) []string {
	for _, entry := range SplitGPUList(spec) {
		switch name, _ := splitGPUCount(entry); name {
		case "B300":
			return []string{"B300 needs an image with CUDA 13.1 or newer"}
		case "B200+":
			return []string{"B200+ can be given a B300, which needs an image with CUDA 13.1 or newer"}
		}
	}
	return nil
}

// grantSatisfies reports whether Modal may have granted hardware (as read from
// nvidia-smi) for the request entry. Modal may run an A100 request on an 80 GB
// A100 and an H100 request on an H200 without changing the price. The guide
// says so for "A100"; "A100-40GB" is treated alike, so that an estimate stays an
// upper bound if it is upgraded too.
func grantSatisfies(entry, granted string) bool {
	want, wantCount := splitGPUCount(entry)
	got, gotCount := splitGPUCount(granted)
	if wantCount != gotCount {
		return false
	}
	accepts := []string{want}
	switch want {
	case "A10", "A10G":
		accepts = []string{"A10", "A10G"}
	case "A100", "A100-40GB":
		accepts = []string{"A100", "A100-40GB", "A100-80GB"}
	case "A100-80GB":
		// nvidia-smi does not always give the memory size.
		accepts = []string{"A100", "A100-80GB"}
	case "H100":
		accepts = []string{"H100", "H200"}
	case "H100!":
		accepts = []string{"H100"}
	case "B200+":
		accepts = []string{"B200", "B300"}
	}
	return slices.Contains(accepts, got)
}

// BilledGPU returns the entry of box's GPU request that Modal bills, which can
// differ from the hardware in GPUGranted (see grantSatisfies). When several
// entries of a preference list with different prices could be the one, it
// returns the most expensive of them and exact is false.
func BilledGPU(box *Box) (entry string, exact bool) {
	prefs := box.GPUPreferences()
	if len(prefs) == 0 {
		return "", true
	}
	if len(prefs) == 1 {
		return prefs[0], true
	}
	candidates := prefs
	matched := false
	if granted := strings.TrimSpace(box.GPUGranted); granted != "" {
		var matches []string
		for _, p := range prefs {
			if grantSatisfies(p, granted) {
				matches = append(matches, p)
			}
		}
		if matched = len(matches) > 0; matched {
			candidates = matches
		}
	}
	entry, exact = candidates[0], matched
	for _, c := range candidates[1:] {
		rate, best := GPUHourlyRate(c), GPUHourlyRate(entry)
		if rate != best {
			exact = false
		}
		if rate > best {
			entry = c
		}
	}
	return entry, exact
}
