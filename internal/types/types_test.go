package types

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestNormalizeAndValidateBoxName(t *testing.T) {
	tests := []struct {
		in      string
		norm    string
		wantErr bool
	}{
		{"modalbox-api", "api", false},
		{"api", "api", false},
		{"  MODALBOX-Dev-1  ", "dev-1", false},
		{"a", "a", false},
		{"-bad", "-bad", true},
		{"bad-", "bad-", true},
		{"bad_name", "bad_name", true},
		{"", "", true},
	}

	for _, tc := range tests {
		got := NormalizeBoxName(tc.in)
		if got != tc.norm {
			t.Errorf("NormalizeBoxName(%q) = %q, want %q", tc.in, got, tc.norm)
		}
		err := ValidateBoxName(got)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateBoxName(%q) err = %v, wantErr %v", got, err, tc.wantErr)
		}
	}
}

func TestConfigRoundTripAndEnvOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")

	in := &Config{
		HubURL:    "https://mini.tailnet.ts.net",
		HubToken:  "tok123",
		ProxyAddr: "127.0.0.1:4321",
		AppName:   "modalbox-custom",
	}
	if err := SaveConfigToPath(path, in); err != nil {
		t.Fatalf("SaveConfigToPath: %v", err)
	}

	t.Setenv("MODALBOX_HUB", "")
	t.Setenv("MODALBOX_HUB_TOKEN", "")
	got, err := LoadConfigFromPath(path)
	if err != nil {
		t.Fatalf("LoadConfigFromPath: %v", err)
	}
	if got.HubURL != in.HubURL || got.HubToken != in.HubToken || got.AppName != in.AppName {
		t.Fatalf("roundtrip mismatch: got %+v, want %+v", got, in)
	}

	t.Setenv("MODALBOX_HUB", "https://override.ts.net")
	got, err = LoadConfigFromPath(path)
	if err != nil {
		t.Fatalf("LoadConfigFromPath with env: %v", err)
	}
	if got.HubURL != "https://override.ts.net" {
		t.Fatalf("env override failed: got %q", got.HubURL)
	}
}

func TestLoadConfigIgnoresLegacyTailscaleDomain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	raw := `
hub_url = "https://hub.example.com"
hub_token = "secret-tok"
tailscale_domain = "mac.tail1234.ts.net"
app_name = "modalbox-legacy"
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	t.Setenv("MODALBOX_HUB", "")
	t.Setenv("MODALBOX_HUB_TOKEN", "")
	t.Setenv("MODALBOX_PROXY_ADDR", "")
	t.Setenv("MODALBOX_APP", "")
	t.Setenv("MODALBOX_IMAGE", "")

	got, err := LoadConfigFromPath(path)
	if err != nil {
		t.Fatalf("LoadConfigFromPath with legacy tailscale_domain: %v", err)
	}
	if got.HubURL != "https://hub.example.com" || got.HubToken != "secret-tok" || got.AppName != "modalbox-legacy" {
		t.Fatalf("loaded legacy config mismatch: %+v", got)
	}
}

func TestExecPipesWait(t *testing.T) {
	p := &ExecPipes{
		WaitContextFunc: func(ctx context.Context) (int, error) {
			return 42, nil
		},
	}
	err := p.Wait()
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 42 {
		t.Fatalf("expected ExitError(42), got %v", err)
	}
	code, err := p.WaitContext(context.Background())
	if err != nil || code != 42 {
		t.Fatalf("WaitContext = (%d, %v), want (42, nil)", code, err)
	}
}

func TestSaveConfigToPathAtomicPermissionsAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			cfg := &Config{
				HubURL:    "https://mini.tailnet.ts.net",
				HubToken:  "secret-token",
				ProxyAddr: DefaultProxyAddr,
				AppName:   DefaultAppName,
			}
			if err := SaveConfigToPath(path, cfg); err != nil {
				t.Errorf("concurrent SaveConfigToPath(%d): %v", n, err)
			}
		}(i)
	}
	wg.Wait()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("config permissions = %o, want 0600", mode)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.toml" {
		t.Fatalf("expected only config.toml remaining, got %d entries", len(entries))
	}
}

func TestBoxSecretsJSON(t *testing.T) {
	b := Box{
		Name:    "gpu1",
		Secrets: []string{"hf-token", "wandb-key"},
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal box: %v", err)
	}
	var got Box
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal box: %v", err)
	}
	if len(got.Secrets) != 2 || got.Secrets[0] != "hf-token" || got.Secrets[1] != "wandb-key" {
		t.Fatalf("secrets roundtrip mismatch: %+v", got.Secrets)
	}
}

func TestParseVolumeMount(t *testing.T) {
	vm, err := ParseVolumeMount("hf-cache:/home/dev/.cache/huggingface/")
	if err != nil {
		t.Fatalf("ParseVolumeMount valid error = %v", err)
	}
	if vm.Name != "hf-cache" || vm.MountPath != "/home/dev/.cache/huggingface" {
		t.Fatalf("ParseVolumeMount = %+v", vm)
	}

	invalid := []string{
		"",
		"no-colon",
		":/data",
		"vol:",
		"bad name:/data",
		"vol:relative/path",
		"vol:/",
		"vol:/etc",
		"vol:/usr",
	}
	for _, spec := range invalid {
		if _, err := ParseVolumeMount(spec); err == nil {
			t.Errorf("ParseVolumeMount(%q) expected error", spec)
		}
	}
}

func TestBoxPortsAndTunnelLookup(t *testing.T) {
	b := &Box{
		Name:          "web",
		EncryptedPort: 3773,
		ExtraPorts:    []int{8000, 3000, 3773, 3000},
		TunnelURL:     "https://primary.modal.host",
		TunnelURLs: map[int]string{
			3773: "https://primary-map.modal.host",
			3000: "https://p3000.modal.host",
			8000: "https://p8000.modal.host",
		},
	}
	ports := b.AllPorts()
	if len(ports) != 3 || ports[0] != 3773 || ports[1] != 3000 || ports[2] != 8000 {
		t.Fatalf("AllPorts() = %v, want [3773 3000 8000]", ports)
	}
	if !b.HasPort(3000) || !b.HasPort(3773) || b.HasPort(9999) {
		t.Fatalf("HasPort unexpected results")
	}
	if got := b.TunnelURLForPort(0); got != "https://primary-map.modal.host" {
		t.Fatalf("TunnelURLForPort(0) = %q", got)
	}
	if got := b.TunnelURLForPort(3000); got != "https://p3000.modal.host" {
		t.Fatalf("TunnelURLForPort(3000) = %q", got)
	}
	if got := b.TunnelURLForPort(9999); got != "" {
		t.Fatalf("TunnelURLForPort(9999) = %q, want empty", got)
	}

	bFallback := &Box{Name: "legacy", EncryptedPort: 3773, TunnelURL: "https://legacy.modal.host"}
	if got := bFallback.TunnelURLForPort(3773); got != "https://legacy.modal.host" {
		t.Fatalf("legacy TunnelURLForPort(3773) = %q", got)
	}
	if got := bFallback.TunnelURLForPort(0); got != "https://legacy.modal.host" {
		t.Fatalf("legacy TunnelURLForPort(0) = %q", got)
	}

	// Box with no ports at all must not default to 3773.
	bNoPorts := &Box{Name: "plain"}
	if ports := bNoPorts.AllPorts(); ports != nil {
		t.Fatalf("bNoPorts.AllPorts() = %v, want nil", ports)
	}
	if bNoPorts.HasPort(3773) {
		t.Fatalf("bNoPorts.HasPort(3773) = true, want false")
	}
	if got := bNoPorts.TunnelURLForPort(3773); got != "" {
		t.Fatalf("bNoPorts.TunnelURLForPort(3773) = %q, want empty", got)
	}

	// Box with only ExtraPorts (EncryptedPort == 0).
	bExtrasOnly := &Box{
		Name:       "preview",
		ExtraPorts: []int{8000, 3000, 3000},
		TunnelURLs: map[int]string{
			3000: "https://preview-3000.modal.host",
			8000: "https://preview-8000.modal.host",
		},
	}
	extraPorts := bExtrasOnly.AllPorts()
	if len(extraPorts) != 2 || extraPorts[0] != 3000 || extraPorts[1] != 8000 {
		t.Fatalf("bExtrasOnly.AllPorts() = %v, want [3000 8000]", extraPorts)
	}
	if got := bExtrasOnly.TunnelURLForPort(3000); got != "https://preview-3000.modal.host" {
		t.Fatalf("bExtrasOnly.TunnelURLForPort(3000) = %q", got)
	}
	if got := bExtrasOnly.TunnelURLForPort(0); got != "" {
		t.Fatalf("bExtrasOnly.TunnelURLForPort(0) = %q, want empty", got)
	}
}

func TestPricingEstimates(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC)

	pausedGPU := &Box{Name: "ml", Profile: ProfileGPU, GPU: "L4", Status: StatusPaused}
	if got := EstimateHourlyRate(pausedGPU); got != 0 {
		t.Fatalf("paused rate = %v, want 0", got)
	}
	if got := FormatBurnEstimate(pausedGPU, now); got != "$0/hr" {
		t.Fatalf("paused burn = %q, want $0/hr", got)
	}

	runningL4 := &Box{Name: "ml", Profile: ProfileGPU, GPU: "L4", Status: StatusRunning, LastActiveAt: now.Add(-14 * time.Minute)}
	if got := EstimateHourlyRate(runningL4); got != 0.7416 {
		t.Fatalf("L4 rate = %v, want 0.7416", got)
	}
	if got := FormatBurnEstimate(runningL4, now); got != "~$0.74/hr (up 14m)" {
		t.Fatalf("L4 burn = %q", got)
	}

	multiA100 := &Box{Name: "train", Profile: ProfileGPU, GPU: "A100-80GB:2", Status: StatusRunning, LastActiveAt: now.Add(-90 * time.Minute)}
	if got := EstimateHourlyRate(multiA100); got != 5.3784 {
		t.Fatalf("A100-80GB:2 rate = %v, want 5.3784", got)
	}
	if got := FormatBurnEstimate(multiA100, now); got != "~$5.38/hr (up 1h30m)" {
		t.Fatalf("A100-80GB:2 burn = %q", got)
	}

	running, total := TotalActiveHourlyRate([]*Box{pausedGPU, runningL4, multiA100})
	if running != 2 || total != 6.12 {
		t.Fatalf("TotalActiveHourlyRate = (%d, %.2f), want (2, 6.12)", running, total)
	}
}
