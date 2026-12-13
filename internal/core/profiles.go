package core

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"modalbox/internal/types"
)

var profileRegistry = map[types.ProfileName]types.Profile{
	types.ProfileDev: {
		Name:          types.ProfileDev,
		Runtime:       types.RuntimeVM,
		DefaultIdle:   types.DefaultDevIdleSecs,
		RequiresGPU:   false,
		Persistent:    true,
		CPUFloor:      0.5,
		MemoryFloorMB: 512,
		Description:   "Full devbox on VM runtime (native Docker, persistent filesystem, burst above floor)",
	},
	types.ProfileLite: {
		Name:          types.ProfileLite,
		Runtime:       types.RuntimeGVisor,
		DefaultIdle:   types.DefaultLiteIdleSecs,
		RequiresGPU:   false,
		Persistent:    true,
		CPUFloor:      0.25,
		MemoryFloorMB: 256,
		Description:   "Lightweight devbox on gVisor runtime (fastest boot, lowest idle RAM, persistent filesystem)",
	},
	types.ProfileGPU: {
		Name:        types.ProfileGPU,
		Runtime:     types.RuntimeGVisor,
		DefaultIdle: types.DefaultGPUIdleSecs,
		MinIdle:     types.MinGPUIdleSecs,
		MaxIdle:     types.MaxGPUIdleSecs,
		RequiresGPU: true,
		Persistent:  false,
		Description: "GPU devbox on gVisor runtime (snapshot-on-pause, $0 idle, strict 300s-600s idle timeout)",
	},
}

// GetProfile returns the definition for the named profile.
func GetProfile(name types.ProfileName) (types.Profile, error) {
	normalized := types.ProfileName(strings.ToLower(strings.TrimSpace(string(name))))
	p, ok := profileRegistry[normalized]
	if !ok {
		return types.Profile{}, fmt.Errorf("%w: unknown profile %q (valid: dev, lite, gpu)", types.ErrInvalidProfile, name)
	}
	return p, nil
}

// ListProfiles returns all supported profiles in canonical display order.
func ListProfiles() []types.Profile {
	return []types.Profile{
		profileRegistry[types.ProfileDev],
		profileRegistry[types.ProfileLite],
		profileRegistry[types.ProfileGPU],
	}
}

// ValidateGPU validates a Modal GPU specification such as "T4", "A100",
// "A100-80GB", or "A100-80GB:2" (case-insensitive).
func ValidateGPU(gpu string) error {
	_, err := normalizeGPU(gpu)
	return err
}

func normalizeGPU(raw string) (string, error) {
	spec := strings.ToUpper(strings.TrimSpace(raw))
	if spec == "" {
		return "", fmt.Errorf("%w: GPU specification is required (supported: %s)", types.ErrInvalidProfile, strings.Join(types.SupportedGPUs, ", "))
	}

	baseAndMem := spec
	if idx := strings.Index(spec, ":"); idx >= 0 {
		if strings.Count(spec, ":") > 1 {
			return "", fmt.Errorf("%w: invalid GPU specification %q", types.ErrInvalidProfile, raw)
		}
		baseAndMem = spec[:idx]
		countStr := spec[idx+1:]
		count, err := strconv.Atoi(countStr)
		if err != nil || count < 1 || count > 8 {
			return "", fmt.Errorf("%w: invalid GPU count in %q (must be 1-8)", types.ErrInvalidProfile, raw)
		}
	}

	family := baseAndMem
	if idx := strings.Index(baseAndMem, "-"); idx >= 0 {
		if strings.Count(baseAndMem, "-") > 1 {
			return "", fmt.Errorf("%w: invalid GPU specification %q", types.ErrInvalidProfile, raw)
		}
		family = baseAndMem[:idx]
		memSuffix := baseAndMem[idx+1:]
		if memSuffix != "40GB" && memSuffix != "80GB" {
			return "", fmt.Errorf("%w: unsupported GPU memory suffix %q in %q (allowed: 40GB, 80GB)", types.ErrInvalidProfile, memSuffix, raw)
		}
	}

	if !isSupportedGPUFamily(family) {
		return "", fmt.Errorf("%w: unsupported GPU %q (supported: %s)", types.ErrInvalidProfile, raw, strings.Join(types.SupportedGPUs, ", "))
	}
	return spec, nil
}

func isSupportedGPUFamily(family string) bool {
	for _, g := range types.SupportedGPUs {
		if family == g {
			return true
		}
	}
	return false
}

// ResolveCreateOpts normalizes, fills defaults for, and strictly validates box creation options.
func ResolveCreateOpts(opts types.CreateOpts) (types.CreateOpts, types.Profile, error) {
	resolved := opts

	resolved.Name = types.NormalizeBoxName(resolved.Name)
	if err := types.ValidateBoxName(resolved.Name); err != nil {
		return types.CreateOpts{}, types.Profile{}, err
	}

	if strings.TrimSpace(string(resolved.Profile)) == "" {
		resolved.Profile = types.ProfileDev
	}
	profile, err := GetProfile(resolved.Profile)
	if err != nil {
		return types.CreateOpts{}, types.Profile{}, err
	}
	resolved.Profile = profile.Name

	runtimeStr := strings.ToLower(strings.TrimSpace(string(resolved.Runtime)))
	if runtimeStr == "" {
		resolved.Runtime = profile.Runtime
	} else {
		resolved.Runtime = types.Runtime(runtimeStr)
	}
	if resolved.Runtime != types.RuntimeVM && resolved.Runtime != types.RuntimeGVisor {
		return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: unsupported runtime %q (valid: vm, gvisor)", types.ErrInvalidProfile, resolved.Runtime)
	}

	// Hard guardrail: GPU sandboxes cannot use VM runtime on Modal.
	if profile.Name == types.ProfileGPU && resolved.Runtime == types.RuntimeVM {
		return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: gpu profile cannot use vm runtime; use gvisor runtime", types.ErrInvalidProfile)
	}

	rawGPU := strings.TrimSpace(resolved.GPU)
	if profile.RequiresGPU {
		if rawGPU == "" {
			return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: --gpu is required for profile %q (supported: %s)", types.ErrInvalidProfile, profile.Name, strings.Join(types.SupportedGPUs, ", "))
		}
		normGPU, err := normalizeGPU(rawGPU)
		if err != nil {
			return types.CreateOpts{}, types.Profile{}, err
		}
		resolved.GPU = normGPU
	} else if rawGPU != "" {
		return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: --gpu is only allowed with --profile gpu (got profile %q)", types.ErrInvalidProfile, profile.Name)
	}

	if resolved.IdleSecs < 0 {
		return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: idle timeout must be positive (got %d)", types.ErrInvalidProfile, resolved.IdleSecs)
	}
	if resolved.IdleSecs == 0 {
		resolved.IdleSecs = profile.DefaultIdle
	}
	if profile.MinIdle > 0 && resolved.IdleSecs < profile.MinIdle {
		return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: idle timeout %ds for %s profile must be between %ds and %ds", types.ErrInvalidProfile, resolved.IdleSecs, profile.Name, profile.MinIdle, profile.MaxIdle)
	}
	if profile.MaxIdle > 0 && resolved.IdleSecs > profile.MaxIdle {
		return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: idle timeout %ds for %s profile must be between %ds and %ds", types.ErrInvalidProfile, resolved.IdleSecs, profile.Name, profile.MinIdle, profile.MaxIdle)
	}

	if resolved.SessionSecs < 0 {
		return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: session timeout must be positive (got %d)", types.ErrInvalidConfig, resolved.SessionSecs)
	}
	if resolved.SessionSecs == 0 {
		resolved.SessionSecs = types.DefaultSessionSecs
	}

	if resolved.EncryptedPort == 0 {
		resolved.EncryptedPort = types.DefaultEncryptedPort
	}
	if resolved.EncryptedPort < 1 || resolved.EncryptedPort > 65535 {
		return types.CreateOpts{}, types.Profile{}, fmt.Errorf("%w: encrypted port %d must be between 1 and 65535", types.ErrInvalidConfig, resolved.EncryptedPort)
	}

	resolved.AppName = strings.TrimSpace(resolved.AppName)
	if resolved.AppName == "" {
		resolved.AppName = types.DefaultAppName
	}

	resolved.AuthToken = strings.TrimSpace(resolved.AuthToken)
	if resolved.AuthToken == "" {
		token, err := generateAuthToken()
		if err != nil {
			return types.CreateOpts{}, types.Profile{}, fmt.Errorf("generate auth token: %w", err)
		}
		resolved.AuthToken = token
	}

	resolved.Services = normalizeStringList(resolved.Services, true)
	resolved.Secrets = normalizeStringList(resolved.Secrets, false)
	resolved.Image = strings.TrimSpace(resolved.Image)
	resolved.SSHPubKey = strings.TrimSpace(resolved.SSHPubKey)

	return resolved, profile, nil
}

func generateAuthToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func normalizeStringList(items []string, lower bool) []string {
	if len(items) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if lower {
			v = strings.ToLower(v)
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
