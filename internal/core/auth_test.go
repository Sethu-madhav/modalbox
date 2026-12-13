package core

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestCredentialResolverPrecedence(t *testing.T) {
	tmpDir := t.TempDir()
	tomlPath := filepath.Join(tmpDir, "modal.toml")
	tomlContent := `
[staging]
token_id = "ak-staging"
token_secret = "as-staging"
environment = "staging-env"

[prod]
token_id = "ak-prod"
token_secret = "as-prod"
environment = "prod-env"
active = true
`
	if err := os.WriteFile(tomlPath, []byte(tomlContent), 0o600); err != nil {
		t.Fatalf("write temp modal.toml error = %v", err)
	}

	keychainData := map[string]map[string]string{
		"modalbox": {
			"modal_token_id":     "ak-kc-modalbox",
			"modal_token_secret": "as-kc-modalbox",
		},
		"modal": {
			"modal_token_id":     "ak-kc-modal",
			"modal_token_secret": "as-kc-modal",
		},
	}

	makeKeychain := func(data map[string]map[string]string) KeychainLookupFunc {
		return func(service, account string) (string, error) {
			if svc, ok := data[service]; ok {
				if val, ok := svc[account]; ok {
					return val, nil
				}
			}
			return "", errors.New("keychain item not found")
		}
	}

	t.Run("env beats keychain and toml", func(t *testing.T) {
		envMap := map[string]string{
			"MODAL_TOKEN_ID":     "ak-env",
			"MODAL_TOKEN_SECRET": "as-env",
			"MODAL_ENVIRONMENT":  "dev-env",
			"MODAL_CONFIG_PATH":  tomlPath,
		}
		r := &CredentialResolver{
			Getenv:         func(k string) string { return envMap[k] },
			KeychainLookup: makeKeychain(keychainData),
			ReadFile:       os.ReadFile,
			UserHomeDir:    func() (string, error) { return tmpDir, nil },
		}
		creds, err := r.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve error = %v", err)
		}
		if creds.TokenID != "ak-env" || creds.TokenSecret != "as-env" || creds.Environment != "dev-env" || creds.Source != "env" {
			t.Fatalf("unexpected env creds: %+v", creds)
		}
	})

	t.Run("keychain modalbox beats keychain modal and toml", func(t *testing.T) {
		envMap := map[string]string{
			"MODAL_CONFIG_PATH": tomlPath,
		}
		r := &CredentialResolver{
			Getenv:         func(k string) string { return envMap[k] },
			KeychainLookup: makeKeychain(keychainData),
			ReadFile:       os.ReadFile,
			UserHomeDir:    func() (string, error) { return tmpDir, nil },
		}
		creds, err := r.Resolve(&types.Config{ModalEnv: "cfg-env"})
		if err != nil {
			t.Fatalf("Resolve error = %v", err)
		}
		if creds.TokenID != "ak-kc-modalbox" || creds.TokenSecret != "as-kc-modalbox" || creds.Environment != "cfg-env" || creds.Source != "keychain:modalbox" {
			t.Fatalf("unexpected keychain modalbox creds: %+v", creds)
		}
	})

	t.Run("keychain falls back from modalbox to modal service", func(t *testing.T) {
		onlyModalKC := map[string]map[string]string{
			"modal": keychainData["modal"],
		}
		r := &CredentialResolver{
			Getenv:         func(string) string { return "" },
			KeychainLookup: makeKeychain(onlyModalKC),
			ReadFile:       os.ReadFile,
			UserHomeDir:    func() (string, error) { return tmpDir, nil },
		}
		creds, err := r.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve error = %v", err)
		}
		if creds.TokenID != "ak-kc-modal" || creds.TokenSecret != "as-kc-modal" || creds.Source != "keychain:modal" {
			t.Fatalf("unexpected keychain fallback creds: %+v", creds)
		}
	})

	t.Run("toml active profile used when keychain unavailable", func(t *testing.T) {
		envMap := map[string]string{
			"MODAL_CONFIG_PATH": tomlPath,
		}
		r := &CredentialResolver{
			Getenv:         func(k string) string { return envMap[k] },
			KeychainLookup: func(string, string) (string, error) { return "", errors.New("security binary not found") },
			ReadFile:       os.ReadFile,
			UserHomeDir:    func() (string, error) { return tmpDir, nil },
		}
		creds, err := r.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve error = %v", err)
		}
		if creds.TokenID != "ak-prod" || creds.TokenSecret != "as-prod" || creds.Environment != "prod-env" || creds.Source != "toml:prod" {
			t.Fatalf("unexpected active toml creds: %+v", creds)
		}
	})

	t.Run("toml respects cfg.ModalProfile", func(t *testing.T) {
		envMap := map[string]string{
			"MODAL_CONFIG_PATH": tomlPath,
		}
		r := &CredentialResolver{
			Getenv:         func(k string) string { return envMap[k] },
			KeychainLookup: func(string, string) (string, error) { return "", errors.New("not found") },
			ReadFile:       os.ReadFile,
			UserHomeDir:    func() (string, error) { return tmpDir, nil },
		}
		creds, err := r.Resolve(&types.Config{ModalProfile: "staging"})
		if err != nil {
			t.Fatalf("Resolve error = %v", err)
		}
		if creds.TokenID != "ak-staging" || creds.TokenSecret != "as-staging" || creds.Environment != "staging-env" || creds.Source != "toml:staging" {
			t.Fatalf("unexpected cfg.ModalProfile toml creds: %+v", creds)
		}
	})

	t.Run("toml respects MODAL_PROFILE env over cfg.ModalProfile", func(t *testing.T) {
		envMap := map[string]string{
			"MODAL_CONFIG_PATH": tomlPath,
			"MODAL_PROFILE":     "staging",
			"MODAL_ENVIRONMENT": "override-env",
		}
		r := &CredentialResolver{
			Getenv:         func(k string) string { return envMap[k] },
			KeychainLookup: func(string, string) (string, error) { return "", errors.New("not found") },
			ReadFile:       os.ReadFile,
			UserHomeDir:    func() (string, error) { return tmpDir, nil },
		}
		creds, err := r.Resolve(&types.Config{ModalProfile: "prod"})
		if err != nil {
			t.Fatalf("Resolve error = %v", err)
		}
		if creds.TokenID != "ak-staging" || creds.TokenSecret != "as-staging" || creds.Environment != "override-env" || creds.Source != "toml:staging" {
			t.Fatalf("unexpected MODAL_PROFILE creds: %+v", creds)
		}
	})

	t.Run("returns ErrAuthRequired when all sources empty", func(t *testing.T) {
		emptyDir := t.TempDir()
		r := &CredentialResolver{
			Getenv:         func(string) string { return "" },
			KeychainLookup: func(string, string) (string, error) { return "", errors.New("not found") },
			ReadFile:       os.ReadFile,
			UserHomeDir:    func() (string, error) { return emptyDir, nil },
		}
		if _, err := r.Resolve(nil); !errors.Is(err, types.ErrAuthRequired) {
			t.Fatalf("Resolve error = %v, want %v", err, types.ErrAuthRequired)
		}
	})
}

func TestResolveCredentialsPackageFunc(t *testing.T) {
	origKC := defaultKeychainLookup
	defaultKeychainLookup = func(string, string) (string, error) {
		return "", errors.New("stubbed keychain")
	}
	t.Cleanup(func() {
		defaultKeychainLookup = origKC
	})

	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("MODAL_TOKEN_ID", "ak-pkg")
	t.Setenv("MODAL_TOKEN_SECRET", "as-pkg")
	t.Setenv("MODAL_ENVIRONMENT", "pkg-env")
	t.Setenv("MODAL_CONFIG_PATH", filepath.Join(tmpDir, "missing.toml"))

	creds, err := ResolveCredentials(nil)
	if err != nil {
		t.Fatalf("ResolveCredentials error = %v", err)
	}
	if creds.TokenID != "ak-pkg" || creds.TokenSecret != "as-pkg" || creds.Environment != "pkg-env" || creds.Source != "env" {
		t.Fatalf("ResolveCredentials = %+v", creds)
	}
}

func TestCredentialResolverKeychainShortCircuitsOnMissingTokenID(t *testing.T) {
	type kcCall struct {
		service string
		account string
	}

	t.Run("error on modal_token_id skips modal_token_secret", func(t *testing.T) {
		var calls []kcCall
		emptyDir := t.TempDir()
		r := &CredentialResolver{
			Getenv: func(string) string { return "" },
			KeychainLookup: func(service, account string) (string, error) {
				calls = append(calls, kcCall{service: service, account: account})
				return "", errors.New("item not found")
			},
			ReadFile:    os.ReadFile,
			UserHomeDir: func() (string, error) { return emptyDir, nil },
		}

		if _, err := r.Resolve(nil); !errors.Is(err, types.ErrAuthRequired) {
			t.Fatalf("Resolve error = %v, want %v", err, types.ErrAuthRequired)
		}

		want := []kcCall{
			{service: "modalbox", account: "modal_token_id"},
			{service: "modal", account: "modal_token_id"},
		}
		if len(calls) != len(want) {
			t.Fatalf("KeychainLookup calls = %+v, want %+v", calls, want)
		}
		for i := range want {
			if calls[i] != want[i] {
				t.Fatalf("KeychainLookup call[%d] = %+v, want %+v", i, calls[i], want[i])
			}
		}
	})

	t.Run("empty modal_token_id skips modal_token_secret", func(t *testing.T) {
		var calls []kcCall
		emptyDir := t.TempDir()
		r := &CredentialResolver{
			Getenv: func(string) string { return "" },
			KeychainLookup: func(service, account string) (string, error) {
				calls = append(calls, kcCall{service: service, account: account})
				return "   ", nil
			},
			ReadFile:    os.ReadFile,
			UserHomeDir: func() (string, error) { return emptyDir, nil },
		}

		if _, err := r.Resolve(nil); !errors.Is(err, types.ErrAuthRequired) {
			t.Fatalf("Resolve error = %v, want %v", err, types.ErrAuthRequired)
		}

		want := []kcCall{
			{service: "modalbox", account: "modal_token_id"},
			{service: "modal", account: "modal_token_id"},
		}
		if len(calls) != len(want) {
			t.Fatalf("KeychainLookup calls = %+v, want %+v", calls, want)
		}
		for i := range want {
			if calls[i] != want[i] {
				t.Fatalf("KeychainLookup call[%d] = %+v, want %+v", i, calls[i], want[i])
			}
		}
	})

	t.Run("missing modalbox token_id falls back directly to modal service", func(t *testing.T) {
		var calls []kcCall
		emptyDir := t.TempDir()
		r := &CredentialResolver{
			Getenv: func(string) string { return "" },
			KeychainLookup: func(service, account string) (string, error) {
				calls = append(calls, kcCall{service: service, account: account})
				if service == "modal" {
					if account == "modal_token_id" {
						return "ak-fallback", nil
					}
					if account == "modal_token_secret" {
						return "as-fallback", nil
					}
				}
				return "", errors.New("item not found")
			},
			ReadFile:    os.ReadFile,
			UserHomeDir: func() (string, error) { return emptyDir, nil },
		}

		creds, err := r.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve error = %v", err)
		}
		if creds.TokenID != "ak-fallback" || creds.TokenSecret != "as-fallback" || creds.Source != "keychain:modal" {
			t.Fatalf("unexpected creds: %+v", creds)
		}

		want := []kcCall{
			{service: "modalbox", account: "modal_token_id"},
			{service: "modal", account: "modal_token_id"},
			{service: "modal", account: "modal_token_secret"},
		}
		if len(calls) != len(want) {
			t.Fatalf("KeychainLookup calls = %+v, want %+v", calls, want)
		}
		for i := range want {
			if calls[i] != want[i] {
				t.Fatalf("KeychainLookup call[%d] = %+v, want %+v", i, calls[i], want[i])
			}
		}
	})
}
