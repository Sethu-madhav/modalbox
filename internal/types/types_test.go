package types

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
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
		HubURL:          "https://mini.tailnet.ts.net",
		HubToken:        "tok123",
		TailscaleDomain: "tailnet.ts.net",
		ProxyAddr:       "127.0.0.1:4321",
		AppName:         "modalbox-custom",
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
