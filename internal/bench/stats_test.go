package bench

import (
	"errors"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func msd(v float64) time.Duration { return time.Duration(v * float64(time.Millisecond)) }

func TestSummarize(t *testing.T) {
	tests := []struct {
		name    string
		samples []time.Duration
		want    Summary
	}{
		{name: "empty", samples: nil, want: Summary{}},
		{
			name:    "single sample",
			samples: []time.Duration{msd(42)},
			want:    Summary{N: 1, Min: msd(42), Median: msd(42), P90: msd(42), Max: msd(42), Mean: msd(42)},
		},
		{
			// rank(0.5) = 0.5 -> 10 + 0.5*10; rank(0.9) = 0.9 -> 10 + 0.9*10.
			name:    "two samples interpolate",
			samples: []time.Duration{msd(20), msd(10)},
			want:    Summary{N: 2, Min: msd(10), Median: msd(15), P90: msd(19), Max: msd(20), Mean: msd(15)},
		},
		{
			// rank(0.9) = 0.9*4 = 3.6 -> 4 + 0.6*(100-4) = 61.6.
			name:    "five samples unsorted",
			samples: []time.Duration{msd(3), msd(100), msd(1), msd(4), msd(2)},
			want:    Summary{N: 5, Min: msd(1), Median: msd(3), P90: msd(61.6), Max: msd(100), Mean: msd(22)},
		},
		{
			name:    "ten samples",
			samples: []time.Duration{msd(1), msd(2), msd(3), msd(4), msd(5), msd(6), msd(7), msd(8), msd(9), msd(10)},
			want:    Summary{N: 10, Min: msd(1), Median: msd(5.5), P90: msd(9.1), Max: msd(10), Mean: msd(5.5)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Summarize(tt.samples)
			if got != tt.want {
				t.Errorf("Summarize(%v) = %+v, want %+v", tt.samples, got, tt.want)
			}
		})
	}
}

func TestSummarizeDoesNotReorderInput(t *testing.T) {
	in := []time.Duration{3, 1, 2}
	Summarize(in)
	if in[0] != 3 || in[1] != 1 || in[2] != 2 {
		t.Errorf("input reordered: %v", in)
	}
}

func TestFormatDuration(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{0, "0.00ms"},
		{420 * time.Microsecond, "0.42ms"},
		{4200 * time.Microsecond, "4.2ms"},
		{850 * time.Millisecond, "850ms"},
		{8210 * time.Millisecond, "8.21s"},
		{42500 * time.Millisecond, "42.5s"},
		{72 * time.Second, "1m12s"},
		{125*time.Second + 600*time.Millisecond, "2m06s"},
		{-850 * time.Millisecond, "-850ms"},
	}
	for _, tt := range tests {
		if got := FormatDuration(tt.in); got != tt.want {
			t.Errorf("FormatDuration(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1 KiB"},
		{16 << 20, "16 MiB"},
		{3 << 29, "1.5 GiB"},
	}
	for _, tt := range tests {
		if got := FormatBytes(tt.in); got != tt.want {
			t.Errorf("FormatBytes(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseSize(t *testing.T) {
	good := []struct {
		in   string
		want int64
	}{
		{"0", 0},
		{"1048576", 1048576},
		{"512B", 512},
		{"16MiB", 16 << 20},
		{"16mib", 16 << 20},
		{" 4 KiB ", 4096},
		{"1GiB", 1 << 30},
		{"1.5MiB", 3 << 19},
		{"512KB", 512000},
		{"16MB", 16000000},
		{"2GB", 2000000000},
	}
	for _, tt := range good {
		got, err := ParseSize(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", tt.in, got, err, tt.want)
		}
	}

	bad := []string{"", "MiB", "-1", "16XB", "1.5", "1.2.3MiB", "abc", "16 Mi", "99999999999GiB"}
	for _, in := range bad {
		if got, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) = %d, want error", in, got)
		} else if !errors.Is(err, types.ErrInvalidConfig) {
			t.Errorf("ParseSize(%q) error %v does not wrap ErrInvalidConfig", in, err)
		}
	}
}

func TestOptionsValidate(t *testing.T) {
	tests := []struct {
		name    string
		opts    Options
		wantErr bool
	}{
		{name: "defaults", opts: Options{}},
		{name: "dev profile", opts: Options{Profile: types.ProfileDev}},
		{name: "gpu with idle in range", opts: Options{Profile: types.ProfileGPU, GPU: "T4", IdleSecs: 300}},
		{name: "gpu default bench idle is within limits", opts: Options{Profile: types.ProfileGPU, GPU: "T4"}},
		{name: "gpu implies gpu profile", opts: Options{GPU: "L4"}},
		{name: "gpu idle too short", opts: Options{Profile: types.ProfileGPU, GPU: "T4", IdleSecs: 60}, wantErr: true},
		{name: "gpu implied idle too short", opts: Options{GPU: "L4", IdleSecs: 60}, wantErr: true},
		{name: "gpu without gpu", opts: Options{Profile: types.ProfileGPU}, wantErr: true},
		{name: "gpu flag on explicit lite", opts: Options{Profile: types.ProfileLite, GPU: "T4"}, wantErr: true},
		{name: "gpu flag on explicit dev", opts: Options{Profile: types.ProfileDev, GPU: "T4"}, wantErr: true},
		{name: "bad runtime", opts: Options{Runtime: "docker"}, wantErr: true},
		{name: "unknown profile", opts: Options{Profile: "huge"}, wantErr: true},
		{name: "negative runs", opts: Options{Runs: -1}, wantErr: true},
		{name: "negative payload", opts: Options{PayloadBytes: -1}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.opts.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestOptionsDefaultsAndCreateOpts(t *testing.T) {
	o := Options{}.withDefaults()
	if o.Profile != types.ProfileLite || o.Runs != DefaultRuns || o.ConnectSamples != DefaultConnectSamples ||
		o.ExecSamples != DefaultExecSamples || o.RTTSamples != DefaultRTTSamples || o.IdleSecs != 300 {
		t.Fatalf("unexpected defaults: %+v", o)
	}
	o.InitScript = "init"
	o.DockerLazyScript = "lazy"
	copts, err := o.resolveCreateOpts("bench-abc123", "ssh-ed25519 AAAA test")
	if err != nil {
		t.Fatal(err)
	}
	if copts.Name != "bench-abc123" || copts.Runtime != types.RuntimeGVisor || copts.IdleSecs != 300 ||
		copts.SSHPubKey != "ssh-ed25519 AAAA test" || copts.InitScript != "init" || copts.DockerLazyScript != "lazy" {
		t.Errorf("unexpected create opts: %+v", copts)
	}

	gpuOpts := Options{GPU: "L4"}.withDefaults()
	if gpuOpts.Profile != types.ProfileGPU {
		t.Fatalf("Options{GPU: L4}.withDefaults().Profile = %q, want %q", gpuOpts.Profile, types.ProfileGPU)
	}
	gpuCopts, err := gpuOpts.resolveCreateOpts("bench-gpu001", "ssh-ed25519 AAAA test")
	if err != nil {
		t.Fatalf("resolveCreateOpts(gpu): %v", err)
	}
	if gpuCopts.Profile != types.ProfileGPU || gpuCopts.GPU != "L4" || gpuCopts.Runtime != types.RuntimeGVisor {
		t.Errorf("unexpected gpu create opts: %+v", gpuCopts)
	}
}
