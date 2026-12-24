package core

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestGetAndListProfiles(t *testing.T) {
	profiles := ListProfiles()
	if len(profiles) != 3 {
		t.Fatalf("len(ListProfiles()) = %d, want 3", len(profiles))
	}
	if profiles[0].Name != types.ProfileDev || profiles[1].Name != types.ProfileLite || profiles[2].Name != types.ProfileGPU {
		t.Fatalf("unexpected profile order: %+v", profiles)
	}

	dev, err := GetProfile("DEV")
	if err != nil {
		t.Fatalf("GetProfile(DEV) error = %v", err)
	}
	if dev.Runtime != types.RuntimeVM || !dev.Persistent || dev.DefaultIdle != 1800 || dev.CPUFloor != 0.5 || dev.MemoryFloorMB != 512 {
		t.Fatalf("unexpected dev profile: %+v", dev)
	}

	lite, err := GetProfile(types.ProfileLite)
	if err != nil {
		t.Fatalf("GetProfile(lite) error = %v", err)
	}
	if lite.Runtime != types.RuntimeGVisor || !lite.Persistent || lite.DefaultIdle != 1800 || lite.CPUFloor != 0.25 || lite.MemoryFloorMB != 256 {
		t.Fatalf("unexpected lite profile: %+v", lite)
	}

	gpu, err := GetProfile(types.ProfileGPU)
	if err != nil {
		t.Fatalf("GetProfile(gpu) error = %v", err)
	}
	if gpu.Runtime != types.RuntimeGVisor || gpu.Persistent || !gpu.RequiresGPU || gpu.DefaultIdle != 600 || gpu.MinIdle != 300 || gpu.MaxIdle != 600 {
		t.Fatalf("unexpected gpu profile: %+v", gpu)
	}

	if _, err := GetProfile("ultra"); !errors.Is(err, types.ErrInvalidProfile) {
		t.Fatalf("GetProfile(ultra) error = %v, want %v", err, types.ErrInvalidProfile)
	}
}

func TestValidateGPU(t *testing.T) {
	valid := []string{
		"T4", "t4", "L4", "A10G", "a10g:2", "A100", "A100-40GB", "a100-80gb:2",
		"H100", "H100:4", "H200", "B200:8",
	}
	for _, g := range valid {
		if err := ValidateGPU(g); err != nil {
			t.Errorf("ValidateGPU(%q) unexpected error = %v", g, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"RTX4090",
		"V100",
		"A100:0",
		"A100:-1",
		"A100:9",
		"A100:abc",
		"A100-16GB",
		"A100-80GB:2:3",
		"A100-40GB-80GB",
	}
	for _, g := range invalid {
		if err := ValidateGPU(g); !errors.Is(err, types.ErrInvalidProfile) {
			t.Errorf("ValidateGPU(%q) error = %v, want %v", g, err, types.ErrInvalidProfile)
		}
	}
}

func TestResolveCreateOptsDefaultsAndGuardrails(t *testing.T) {
	// Default profile -> dev
	resolved, prof, err := ResolveCreateOpts(types.CreateOpts{
		Name:     "modalbox-API",
		Services: []string{"T3", "t3", " code "},
		Secrets:  []string{" openai ", "openai", "gh"},
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts(default) error = %v", err)
	}
	if resolved.Name != "api" {
		t.Fatalf("resolved.Name = %q, want api", resolved.Name)
	}
	if resolved.Profile != types.ProfileDev || prof.Name != types.ProfileDev {
		t.Fatalf("profile = %q, want dev", resolved.Profile)
	}
	if resolved.Runtime != types.RuntimeVM {
		t.Fatalf("runtime = %q, want vm", resolved.Runtime)
	}
	if resolved.IdleSecs != types.DefaultDevIdleSecs || resolved.SessionSecs != types.DefaultSessionSecs ||
		resolved.EncryptedPort != 0 || resolved.AppName != types.DefaultAppName {
		t.Fatalf("unexpected defaults: %+v", resolved)
	}
	if resolved.AllPorts() != nil {
		t.Fatalf("default AllPorts() = %v, want nil", resolved.AllPorts())
	}
	if len(resolved.AuthToken) != 64 {
		t.Fatalf("len(AuthToken) = %d, want 64 hex chars", len(resolved.AuthToken))
	}
	if len(resolved.Services) != 2 || resolved.Services[0] != "t3" || resolved.Services[1] != "code" {
		t.Fatalf("services = %v, want [t3 code]", resolved.Services)
	}
	if len(resolved.Secrets) != 2 || resolved.Secrets[0] != "openai" || resolved.Secrets[1] != "gh" {
		t.Fatalf("secrets = %v, want [openai gh]", resolved.Secrets)
	}

	// Lite profile
	liteOpts, liteProf, err := ResolveCreateOpts(types.CreateOpts{
		Name:    "web",
		Profile: types.ProfileLite,
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts(lite) error = %v", err)
	}
	if liteOpts.Runtime != types.RuntimeGVisor || !liteProf.Persistent || liteOpts.IdleSecs != 1800 {
		t.Fatalf("unexpected lite resolved: %+v / %+v", liteOpts, liteProf)
	}

	// Valid GPU profile (min and max idle bounds)
	gpuOpts, gpuProf, err := ResolveCreateOpts(types.CreateOpts{
		Name:     "train",
		Profile:  types.ProfileGPU,
		GPU:      "a100-80gb:2",
		IdleSecs: 300,
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts(gpu valid 300s) error = %v", err)
	}
	if gpuOpts.GPU != "A100-80GB:2" || gpuOpts.Runtime != types.RuntimeGVisor || gpuProf.Persistent {
		t.Fatalf("unexpected gpu resolved: %+v / %+v", gpuOpts, gpuProf)
	}

	gpuMax, _, err := ResolveCreateOpts(types.CreateOpts{
		Name:     "train2",
		Profile:  types.ProfileGPU,
		GPU:      "H100",
		IdleSecs: 600,
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts(gpu valid 600s) error = %v", err)
	}
	if gpuMax.IdleSecs != 600 {
		t.Fatalf("gpuMax.IdleSecs = %d, want 600", gpuMax.IdleSecs)
	}

	// GPU default idle is 600s.
	gpuDefault, _, err := ResolveCreateOpts(types.CreateOpts{
		Name:    "train3",
		Profile: types.ProfileGPU,
		GPU:     "T4",
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts(gpu default idle) error = %v", err)
	}
	if gpuDefault.IdleSecs != 600 {
		t.Fatalf("gpuDefault.IdleSecs = %d, want 600", gpuDefault.IdleSecs)
	}

	// Guardrail failure cases.
	errorCases := []struct {
		name    string
		opts    types.CreateOpts
		wantErr error
	}{
		{
			name:    "invalid box name",
			opts:    types.CreateOpts{Name: "-bad-"},
			wantErr: types.ErrInvalidConfig,
		},
		{
			name: "hard reject gpu + vm runtime",
			opts: types.CreateOpts{
				Name:    "gpu-vm",
				Profile: types.ProfileGPU,
				Runtime: types.RuntimeVM,
				GPU:     "T4",
			},
			wantErr: types.ErrInvalidProfile,
		},
		{
			name: "gpu missing --gpu flag",
			opts: types.CreateOpts{
				Name:    "gpu-nogpu",
				Profile: types.ProfileGPU,
			},
			wantErr: types.ErrInvalidProfile,
		},
		{
			name: "gpu unsupported model",
			opts: types.CreateOpts{
				Name:    "gpu-bad",
				Profile: types.ProfileGPU,
				GPU:     "K80",
			},
			wantErr: types.ErrInvalidProfile,
		},
		{
			name: "gpu idle below 300s",
			opts: types.CreateOpts{
				Name:     "gpu-short",
				Profile:  types.ProfileGPU,
				GPU:      "T4",
				IdleSecs: 299,
			},
			wantErr: types.ErrInvalidProfile,
		},
		{
			name: "gpu idle above 600s",
			opts: types.CreateOpts{
				Name:     "gpu-long",
				Profile:  types.ProfileGPU,
				GPU:      "T4",
				IdleSecs: 601,
			},
			wantErr: types.ErrInvalidProfile,
		},
		{
			name: "gpu flag rejected on dev profile",
			opts: types.CreateOpts{
				Name:    "dev-gpu",
				Profile: types.ProfileDev,
				GPU:     "T4",
			},
			wantErr: types.ErrInvalidProfile,
		},
		{
			name: "gpu flag rejected on lite profile",
			opts: types.CreateOpts{
				Name:    "lite-gpu",
				Profile: types.ProfileLite,
				GPU:     "L4",
			},
			wantErr: types.ErrInvalidProfile,
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ResolveCreateOpts(tc.opts); !errors.Is(err, tc.wantErr) {
				t.Fatalf("ResolveCreateOpts(%s) error = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestResolveCreateOptsVolumesPortsRepoAndEnv(t *testing.T) {
	inEnv := map[string]string{"API_KEY": "secret-1", "DEBUG": "1"}
	resolved, _, err := ResolveCreateOpts(types.CreateOpts{
		Name:          "work",
		Profile:       types.ProfileDev,
		EncryptedPort: 3773,
		ExtraPorts:    []int{8080, 3000, 3773, 3000, 5173},
		Volumes: []types.VolumeMount{
			{Name: " hf-cache ", MountPath: "/home/dev/.cache/huggingface/"},
			{Name: "hf-cache", MountPath: "/home/dev/.cache/huggingface"}, // exact duplicate -> deduplicated
			{Name: "datasets", MountPath: "/mnt/data/../datasets/"},       // cleaned to /mnt/datasets
		},
		RepoURL: "https://github.com/example/my-repo.git",
		EnvVars: inEnv,
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts valid extras error = %v", err)
	}

	wantPorts := []int{3000, 5173, 8080}
	if !reflect.DeepEqual(resolved.ExtraPorts, wantPorts) {
		t.Fatalf("ExtraPorts = %v, want %v", resolved.ExtraPorts, wantPorts)
	}
	wantAllPorts := []int{3773, 3000, 5173, 8080}
	if !reflect.DeepEqual(resolved.AllPorts(), wantAllPorts) {
		t.Fatalf("AllPorts() = %v, want %v", resolved.AllPorts(), wantAllPorts)
	}

	wantVols := []types.VolumeMount{
		{Name: "hf-cache", MountPath: "/home/dev/.cache/huggingface"},
		{Name: "datasets", MountPath: "/mnt/datasets"},
	}
	if !reflect.DeepEqual(resolved.Volumes, wantVols) {
		t.Fatalf("Volumes = %+v, want %+v", resolved.Volumes, wantVols)
	}
	if resolved.RepoURL != "https://github.com/example/my-repo.git" {
		t.Fatalf("RepoURL = %q", resolved.RepoURL)
	}
	// Mutating caller's map must not mutate resolved.EnvVars.
	inEnv["API_KEY"] = "mutated"
	if resolved.EnvVars["API_KEY"] != "secret-1" {
		t.Fatalf("resolved.EnvVars was not cloned: %+v", resolved.EnvVars)
	}

	// Verify all supported RepoURL schemes succeed.
	validRepos := []string{
		"https://github.com/org/repo.git",
		"http://git.internal:8080/org/repo",
		"ssh://git@github.com/org/repo.git",
		"git@github.com:org/repo.git",
		"git@gitlab.com:group/sub/repo",
	}
	for _, u := range validRepos {
		res, _, err := ResolveCreateOpts(types.CreateOpts{Name: "repo-ok", RepoURL: u})
		if err != nil {
			t.Errorf("ResolveCreateOpts(RepoURL=%q) unexpected error = %v", u, err)
		}
		if res.RepoURL != u {
			t.Errorf("resolved.RepoURL = %q, want %q", res.RepoURL, u)
		}
	}

	// ExtraPorts containing only primary port resolves to nil when primary is set.
	onlyPrimary, _, err := ResolveCreateOpts(types.CreateOpts{
		Name:          "primary-only",
		EncryptedPort: 3773,
		ExtraPorts:    []int{3773},
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts(only primary extra port) error = %v", err)
	}
	if len(onlyPrimary.ExtraPorts) != 0 {
		t.Fatalf("ExtraPorts = %v, want empty", onlyPrimary.ExtraPorts)
	}

	// ExtraPorts without a primary EncryptedPort keeps all ports sorted and deduplicated.
	extrasOnly, _, err := ResolveCreateOpts(types.CreateOpts{
		Name:       "extras-only",
		ExtraPorts: []int{8000, 3000, 3000},
	})
	if err != nil {
		t.Fatalf("ResolveCreateOpts(extras only) error = %v", err)
	}
	if extrasOnly.EncryptedPort != 0 || !reflect.DeepEqual(extrasOnly.AllPorts(), []int{3000, 8000}) {
		t.Fatalf("extrasOnly EncryptedPort=%d AllPorts=%v, want 0 and [3000 8000]", extrasOnly.EncryptedPort, extrasOnly.AllPorts())
	}

	// Validation rejection cases.
	errorCases := []struct {
		name string
		opts types.CreateOpts
	}{
		{
			name: "duplicate volume mount path across different volumes",
			opts: types.CreateOpts{
				Name: "dup-vol",
				Volumes: []types.VolumeMount{
					{Name: "vol-a", MountPath: "/mnt/shared/"},
					{Name: "vol-b", MountPath: "/mnt/shared"},
				},
			},
		},
		{
			name: "reserved volume mount path",
			opts: types.CreateOpts{
				Name:    "res-vol",
				Volumes: []types.VolumeMount{{Name: "vol-a", MountPath: "/etc"}},
			},
		},
		{
			name: "relative volume mount path",
			opts: types.CreateOpts{
				Name:    "rel-vol",
				Volumes: []types.VolumeMount{{Name: "vol-a", MountPath: "relative/dir"}},
			},
		},
		{
			name: "invalid volume name",
			opts: types.CreateOpts{
				Name:    "bad-vol",
				Volumes: []types.VolumeMount{{Name: "bad name!", MountPath: "/data"}},
			},
		},
		{
			name: "encrypted port negative",
			opts: types.CreateOpts{
				Name:          "enc-neg",
				EncryptedPort: -1,
			},
		},
		{
			name: "encrypted port above 65535",
			opts: types.CreateOpts{
				Name:          "enc-high",
				EncryptedPort: 65536,
			},
		},
		{
			name: "extra port zero",
			opts: types.CreateOpts{
				Name:       "port-zero",
				ExtraPorts: []int{0},
			},
		},
		{
			name: "extra port negative",
			opts: types.CreateOpts{
				Name:       "port-neg",
				ExtraPorts: []int{-80},
			},
		},
		{
			name: "extra port above 65535",
			opts: types.CreateOpts{
				Name:       "port-high",
				ExtraPorts: []int{65536},
			},
		},
		{
			name: "repo URL leading dash option injection",
			opts: types.CreateOpts{
				Name:    "repo-dash",
				RepoURL: "--upload-pack=sh",
			},
		},
		{
			name: "repo URL with whitespace",
			opts: types.CreateOpts{
				Name:    "repo-space",
				RepoURL: "https://github.com/org/my repo.git",
			},
		},
		{
			name: "repo URL with newline",
			opts: types.CreateOpts{
				Name:    "repo-nl",
				RepoURL: "https://github.com/org/repo.git\nid",
			},
		},
		{
			name: "repo URL unsupported file scheme",
			opts: types.CreateOpts{
				Name:    "repo-file",
				RepoURL: "file:///etc/passwd",
			},
		},
		{
			name: "repo URL missing host",
			opts: types.CreateOpts{
				Name:    "repo-nohost",
				RepoURL: "https://",
			},
		},
		{
			name: "repo URL malformed git@",
			opts: types.CreateOpts{
				Name:    "repo-badgit",
				RepoURL: "git@github.com:",
			},
		},
		{
			name: "reserved MODALBOX_* in EnvVars",
			opts: types.CreateOpts{
				Name:    "env-reserved",
				EnvVars: map[string]string{"MODALBOX_AUTH_TOKEN": "override"},
			},
		},
		{
			name: "invalid identifier in EnvVars",
			opts: types.CreateOpts{
				Name:    "env-badkey",
				EnvVars: map[string]string{"123_BAD": "x"},
			},
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ResolveCreateOpts(tc.opts); !errors.Is(err, types.ErrInvalidConfig) {
				t.Fatalf("ResolveCreateOpts(%s) error = %v, want %v", tc.name, err, types.ErrInvalidConfig)
			}
		})
	}
}
