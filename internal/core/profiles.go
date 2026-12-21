package core

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var profileRegistry = map[types.ProfileName]types.Profile{
	types.ProfileDev: {
		Name:          types.ProfileDev,
		Runtime:       types.RuntimeVM,
		DefaultIdle:   types.DefaultDevIdleSecs,
		RequiresGPU:   false,
		Persistent:    true,
		CPUFloor:      types.DevCPUFloor,
		MemoryFloorMB: types.DevMemoryFloorMB,
		Description:   "Full devbox on VM runtime (native Docker, persistent filesystem, burst above floor)",
	},
	types.ProfileLite: {
		Name:          types.ProfileLite,
		Runtime:       types.RuntimeGVisor,
		DefaultIdle:   types.DefaultLiteIdleSecs,
		RequiresGPU:   false,
		Persistent:    true,
		CPUFloor:      types.LiteCPUFloor,
		MemoryFloorMB: types.LiteMemoryFloorMB,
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

// MaxGPUPreferences caps how many GPU types a preference list may name.
const MaxGPUPreferences = 8

// ValidateGPU validates a Modal GPU specification such as "T4", "A100",
// "A100-80GB", or "A100-80GB:2" (case-insensitive), or an ordered,
// comma-separated preference list of them ("L4,A10G,A100").
func ValidateGPU(gpu string) error {
	_, err := NormalizeGPUList(gpu)
	return err
}

// NormalizeGPUList validates and upper-cases a single GPU specification or an
// ordered, comma-separated preference list, returning the entries in order
// with exact duplicates removed. Each entry uses Modal's GPU string format:
// TYPE[-MEM][:COUNT], e.g. "L4", "A100-80GB", "H100:2".
func NormalizeGPUList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		_, err := normalizeGPU(raw)
		return nil, err
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return nil, fmt.Errorf("%w: empty entry in GPU list %q (use e.g. L4,A10G,A100)", types.ErrInvalidProfile, raw)
		}
		spec, err := normalizeGPU(part)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[spec]; dup {
			continue
		}
		seen[spec] = struct{}{}
		out = append(out, spec)
	}
	if len(out) > MaxGPUPreferences {
		return nil, fmt.Errorf("%w: GPU list %q names %d types (at most %d)", types.ErrInvalidProfile, raw, len(out), MaxGPUPreferences)
	}
	return out, nil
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
		gpus, err := NormalizeGPUList(rawGPU)
		if err != nil {
			return types.CreateOpts{}, types.Profile{}, err
		}
		resolved.GPU = strings.Join(gpus, ",")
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

	extraPorts, err := normalizeExtraPorts(resolved.EncryptedPort, resolved.ExtraPorts)
	if err != nil {
		return types.CreateOpts{}, types.Profile{}, err
	}
	resolved.ExtraPorts = extraPorts

	volumes, err := normalizeVolumes(resolved.Volumes)
	if err != nil {
		return types.CreateOpts{}, types.Profile{}, err
	}
	resolved.Volumes = volumes

	repoURL, err := validateRepoURL(resolved.RepoURL)
	if err != nil {
		return types.CreateOpts{}, types.Profile{}, err
	}
	resolved.RepoURL = repoURL

	envVars, err := validateEnvVars(resolved.EnvVars)
	if err != nil {
		return types.CreateOpts{}, types.Profile{}, err
	}
	resolved.EnvVars = envVars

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

	tags, err := NormalizeUserTags(resolved.Tags)
	if err != nil {
		return types.CreateOpts{}, types.Profile{}, err
	}
	resolved.Tags = tags

	resolved.Services = normalizeStringList(resolved.Services, true)
	resolved.Secrets = normalizeStringList(resolved.Secrets, false)
	resolved.Image = strings.TrimSpace(resolved.Image)
	resolved.SSHPubKey = strings.TrimSpace(resolved.SSHPubKey)

	return resolved, profile, nil
}

func normalizeVolumes(mounts []types.VolumeMount) ([]types.VolumeMount, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	seenPaths := make(map[string]string, len(mounts))
	out := make([]types.VolumeMount, 0, len(mounts))
	for _, m := range mounts {
		vm := types.VolumeMount{
			Name:      strings.TrimSpace(m.Name),
			MountPath: strings.TrimSpace(m.MountPath),
		}
		if err := types.ValidateVolumeMount(vm); err != nil {
			return nil, err
		}
		vm.MountPath = path.Clean(vm.MountPath)
		if existingName, dup := seenPaths[vm.MountPath]; dup {
			if existingName == vm.Name {
				continue
			}
			return nil, fmt.Errorf("%w: duplicate volume mount path %q (volumes %q and %q)", types.ErrInvalidConfig, vm.MountPath, existingName, vm.Name)
		}
		seenPaths[vm.MountPath] = vm.Name
		out = append(out, vm)
	}
	return out, nil
}

func normalizeExtraPorts(primary int, extras []int) ([]int, error) {
	if len(extras) == 0 {
		return nil, nil
	}
	seen := make(map[int]struct{}, len(extras))
	out := make([]int, 0, len(extras))
	for _, p := range extras {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("%w: extra port %d must be between 1 and 65535", types.ErrInvalidConfig, p)
		}
		if p == primary {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Ints(out)
	return out, nil
}

func validateRepoURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("%w: repo URL must not contain newlines or NUL bytes", types.ErrInvalidConfig)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%w: repo URL %q must not start with '-'", types.ErrInvalidConfig, trimmed)
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("%w: repo URL %q must not contain whitespace or control characters", types.ErrInvalidConfig, trimmed)
		}
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "ssh://"):
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("%w: invalid repo URL %q", types.ErrInvalidConfig, trimmed)
		}
	case strings.HasPrefix(trimmed, "git@"):
		rest := strings.TrimPrefix(trimmed, "git@")
		colon := strings.IndexByte(rest, ':')
		if colon <= 0 || colon == len(rest)-1 {
			return "", fmt.Errorf("%w: invalid git@ repo URL %q (expected git@host:path)", types.ErrInvalidConfig, trimmed)
		}
	default:
		return "", fmt.Errorf("%w: repo URL %q must use https://, http://, ssh://, or git@ scheme", types.ErrInvalidConfig, trimmed)
	}
	return trimmed, nil
}

// GenerateAuthToken returns a new random secret (32 bytes from crypto/rand,
// hex-encoded). It is the same generator used for box auth tokens and is also
// used for the hub token created by `modalbox serve`.
func GenerateAuthToken() (string, error) {
	return generateAuthToken()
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
