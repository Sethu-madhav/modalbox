// Package bench measures how long the operations a modalbox user waits on take
// against real Modal sandboxes: create, first SSH connect, wake-on-connect from
// paused, interactive round trips, SFTP throughput, pause and terminate.
package bench

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Defaults for Options fields left at their zero value.
const (
	DefaultRuns           = 3
	DefaultConnectSamples = 3
	DefaultExecSamples    = 10
	DefaultRTTSamples     = 20
	DefaultPayloadBytes   = 8 << 20
	DefaultIdle           = 5 * time.Minute
	DefaultWakeGrace      = 30 * time.Second

	// BoxNamePrefix prefixes every box the benchmark creates.
	BoxNamePrefix = "bench-"
)

// Options configures a benchmark. Zero values of the sample counts and Runs
// take the defaults above; PayloadBytes is used as given (0 skips transfers).
type Options struct {
	Profile          types.ProfileName
	GPU              string
	Runtime          types.Runtime
	Image            string
	AppName          string
	IdleSecs         int
	InitScript       string
	DockerLazyScript string

	Runs           int
	ConnectSamples int
	ExecSamples    int
	RTTSamples     int
	PayloadBytes   int64
	Warmup         bool

	// WakeGrace is how long a wake that is already in flight may keep running
	// after the benchmark is interrupted (see runner.wakeContext).
	WakeGrace time.Duration

	// ModalboxVersion is copied into the report.
	ModalboxVersion string
}

func (o Options) withDefaults() Options {
	if strings.TrimSpace(string(o.Profile)) == "" {
		if strings.TrimSpace(o.GPU) != "" {
			o.Profile = types.ProfileGPU
		} else {
			o.Profile = types.ProfileLite
		}
	}
	if o.IdleSecs == 0 {
		o.IdleSecs = int(DefaultIdle / time.Second)
	}
	if o.Runs == 0 {
		o.Runs = DefaultRuns
	}
	if o.ConnectSamples == 0 {
		o.ConnectSamples = DefaultConnectSamples
	}
	if o.ExecSamples == 0 {
		o.ExecSamples = DefaultExecSamples
	}
	if o.RTTSamples == 0 {
		o.RTTSamples = DefaultRTTSamples
	}
	if o.WakeGrace == 0 {
		o.WakeGrace = DefaultWakeGrace
	}
	return o
}

// Validate checks counts and resolves the create options against the profile
// rules (runtime, GPU, idle limits) without touching Modal.
func (o Options) Validate() error {
	o = o.withDefaults()
	if o.Runs < 1 {
		return fmt.Errorf("%w: --runs must be at least 1 (got %d)", types.ErrInvalidConfig, o.Runs)
	}
	if o.ConnectSamples < 1 || o.ExecSamples < 1 || o.RTTSamples < 1 {
		return fmt.Errorf("%w: sample counts must be at least 1", types.ErrInvalidConfig)
	}
	if o.PayloadBytes < 0 {
		return fmt.Errorf("%w: payload size must not be negative", types.ErrInvalidConfig)
	}
	if o.IdleSecs < 0 {
		return fmt.Errorf("%w: idle timeout must be positive", types.ErrInvalidConfig)
	}
	if o.WakeGrace < 0 {
		return fmt.Errorf("%w: wake grace must not be negative", types.ErrInvalidConfig)
	}
	_, err := o.resolveCreateOpts(BoxNamePrefix+"000000", "")
	return err
}

// resolveCreateOpts builds the CreateOpts for one bench box and applies the
// same profile validation and defaults as `modalbox up`.
func (o Options) resolveCreateOpts(name, pubKey string) (types.CreateOpts, error) {
	opts := types.CreateOpts{
		Name:             name,
		Profile:          types.ProfileName(strings.TrimSpace(string(o.Profile))),
		Runtime:          types.Runtime(strings.TrimSpace(string(o.Runtime))),
		GPU:              strings.TrimSpace(o.GPU),
		IdleSecs:         o.IdleSecs,
		SSHPubKey:        pubKey,
		Image:            strings.TrimSpace(o.Image),
		AppName:          o.AppName,
		InitScript:       o.InitScript,
		DockerLazyScript: o.DockerLazyScript,
	}
	resolved, _, err := core.ResolveCreateOpts(opts)
	if err != nil {
		return types.CreateOpts{}, err
	}
	resolved.InitScript = o.InitScript
	resolved.DockerLazyScript = o.DockerLazyScript
	return resolved, nil
}

// ParseSize parses a byte count such as "16MiB", "512KB", "1.5GiB" or "1048576".
// Binary units (KiB, MiB, GiB) are powers of 1024, decimal units (KB, MB, GB)
// powers of 1000; units are case-insensitive and "B" is optional.
func ParseSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("%w: empty size", types.ErrInvalidConfig)
	}
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	numPart, unit := s[:i], strings.ToLower(strings.TrimSpace(s[i:]))
	if numPart == "" {
		return 0, fmt.Errorf("%w: invalid size %q (examples: 8MiB, 512KB, 0)", types.ErrInvalidConfig, raw)
	}
	n, err := strconv.ParseFloat(numPart, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid size %q (examples: 8MiB, 512KB, 0)", types.ErrInvalidConfig, raw)
	}
	var mult float64
	switch unit {
	case "", "b":
		mult = 1
	case "kib":
		mult = 1 << 10
	case "mib":
		mult = 1 << 20
	case "gib":
		mult = 1 << 30
	case "kb":
		mult = 1e3
	case "mb":
		mult = 1e6
	case "gb":
		mult = 1e9
	default:
		return 0, fmt.Errorf("%w: invalid size unit in %q (use B, KiB, MiB, GiB, KB, MB or GB)", types.ErrInvalidConfig, raw)
	}
	v := n * mult
	if v > math.MaxInt64/2 {
		return 0, fmt.Errorf("%w: size %q is too large", types.ErrInvalidConfig, raw)
	}
	if unit == "" || unit == "b" {
		if v != math.Trunc(v) {
			return 0, fmt.Errorf("%w: invalid size %q: byte count must be a whole number", types.ErrInvalidConfig, raw)
		}
	}
	return int64(math.Round(v)), nil
}
