package fanout

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestEstimateCost(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(gpu, granted string, ran time.Duration) *Member {
		m := &Member{SandboxID: "sb-1"}
		m.markStarted(&types.Box{Profile: types.ProfileGPU, GPU: gpu, GPUGranted: granted, Status: types.StatusPaused}, t0)
		if ran > 0 {
			m.EndedAt = t0.Add(ran)
		}
		return m
	}
	rate := types.EstimateHourlyRate(&types.Box{Status: types.StatusRunning, Profile: types.ProfileGPU, GPU: "L4"})
	never := &Member{}

	est := EstimateCost([]*Member{mk("L4", "", 30*time.Minute), mk("L4", "", 0), never}, t0.Add(time.Hour))
	if math.Abs(est.USD-1.5*rate) > 1e-9 || est.SandboxSeconds != 5400 || est.StillRunning != 1 || est.UpperBound {
		t.Errorf("est = %+v (rate %v)", est, rate)
	}
	if s := est.String(); !strings.HasPrefix(s, "~$") || !strings.Contains(s, "not what Modal billed") || !strings.Contains(s, "1 sandbox is still running") {
		t.Errorf("String = %q", s)
	}

	// Unknown type out of a preference list: priced as the dearest, and said so.
	est = EstimateCost([]*Member{mk("L4,H100", "", time.Hour)}, t0)
	if !est.UpperBound || est.USD <= rate || !strings.HasPrefix(est.String(), "up to ~$") {
		t.Errorf("list est = %+v", est)
	}
	est = EstimateCost([]*Member{mk("L4,H100", "L4", time.Hour)}, t0)
	if est.UpperBound || math.Abs(est.USD-rate) > 1e-9 {
		t.Errorf("granted est = %+v", est)
	}
	if note := BilledCostNote([]*Member{{SandboxID: "sx-1"}, {SandboxID: "sb-2"}, nil}); !strings.Contains(note, "1 persistent (sx-) sandbox is not tagged") {
		t.Errorf("note = %q", note)
	}
}

func TestValidateOutputDir(t *testing.T) {
	vols := []types.VolumeMount{{Name: "v", MountPath: "/data"}, {Name: "w", MountPath: "/mnt/x/w"}}
	for dir, want := range map[string]string{
		"/home/dev/out": "",
		"/database":     "",
		"/data":         "Modal Volume v",
		"/data/a":       "Modal Volume v",
		"/mnt/x":        "Modal Volume w",
		"/home/dev/../": "directory of its own",
		"out":           "absolute",
		"/srv/app":      "contains the work directory",
	} {
		err := ValidateOutputDir("--output", dir, "/srv/app/src", vols)
		if (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", dir, err, want)
		}
	}
}
