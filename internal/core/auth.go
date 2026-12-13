package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Credentials holds resolved Modal API authentication credentials.
type Credentials struct {
	TokenID     string
	TokenSecret string
	Environment string
	Source      string
}

// KeychainLookupFunc reads a generic password from a keychain service/account.
type KeychainLookupFunc func(service, account string) (string, error)

// CredentialResolver resolves Modal credentials with injectable OS dependencies
// for deterministic testing.
type CredentialResolver struct {
	Getenv         func(key string) string
	KeychainLookup KeychainLookupFunc
	ReadFile       func(path string) ([]byte, error)
	UserHomeDir    func() (string, error)
}

var defaultKeychainLookup KeychainLookupFunc = lookupMacOSKeychain

// DefaultCredentialResolver returns a CredentialResolver backed by the host
// environment, macOS Keychain, and filesystem.
func DefaultCredentialResolver() *CredentialResolver {
	return &CredentialResolver{
		Getenv:         os.Getenv,
		KeychainLookup: defaultKeychainLookup,
		ReadFile:       os.ReadFile,
		UserHomeDir:    os.UserHomeDir,
	}
}

// ResolveCredentials resolves Modal API credentials using the precedence:
//  1. Environment variables (MODAL_TOKEN_ID, MODAL_TOKEN_SECRET, optional MODAL_ENVIRONMENT)
//  2. macOS Keychain (service "modalbox", fallback "modal")
//  3. ~/.modal.toml (or MODAL_CONFIG_PATH) using MODAL_PROFILE, cfg.ModalProfile, or active = true
func ResolveCredentials(cfg *types.Config) (*Credentials, error) {
	return DefaultCredentialResolver().Resolve(cfg)
}

// Resolve executes the credential resolution chain using the resolver's hooks.
func (r *CredentialResolver) Resolve(cfg *types.Config) (*Credentials, error) {
	if r == nil {
		r = DefaultCredentialResolver()
	}
	getenv := r.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	readFile := r.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	userHomeDir := r.UserHomeDir
	if userHomeDir == nil {
		userHomeDir = os.UserHomeDir
	}
	keychainLookup := r.KeychainLookup
	if keychainLookup == nil {
		keychainLookup = defaultKeychainLookup
	}

	envOverride := strings.TrimSpace(getenv("MODAL_ENVIRONMENT"))
	cfgEnv := ""
	cfgProfile := ""
	if cfg != nil {
		cfgEnv = strings.TrimSpace(cfg.ModalEnv)
		cfgProfile = strings.TrimSpace(cfg.ModalProfile)
	}

	// 1. Environment variables.
	tokenID := strings.TrimSpace(getenv("MODAL_TOKEN_ID"))
	tokenSecret := strings.TrimSpace(getenv("MODAL_TOKEN_SECRET"))
	if tokenID != "" && tokenSecret != "" {
		return &Credentials{
			TokenID:     tokenID,
			TokenSecret: tokenSecret,
			Environment: firstNonEmpty(envOverride, cfgEnv),
			Source:      "env",
		}, nil
	}

	// 2. macOS Keychain (best-effort; never errors out the chain).
	if keychainLookup != nil {
		for _, service := range []string{"modalbox", "modal"} {
			kcID, errID := keychainLookup(service, "modal_token_id")
			kcID = strings.TrimSpace(kcID)
			if errID != nil || kcID == "" {
				continue
			}
			kcSecret, errSecret := keychainLookup(service, "modal_token_secret")
			kcSecret = strings.TrimSpace(kcSecret)
			if errSecret == nil && kcSecret != "" {
				return &Credentials{
					TokenID:     kcID,
					TokenSecret: kcSecret,
					Environment: firstNonEmpty(envOverride, cfgEnv),
					Source:      "keychain:" + service,
				}, nil
			}
		}
	}

	// 3. ~/.modal.toml (or MODAL_CONFIG_PATH).
	tomlPath := strings.TrimSpace(getenv("MODAL_CONFIG_PATH"))
	if tomlPath == "" {
		if home, err := userHomeDir(); err == nil && home != "" {
			tomlPath = filepath.Join(home, ".modal.toml")
		}
	}

	if tomlPath != "" {
		if data, err := readFile(tomlPath); err == nil && len(data) > 0 {
			requestedProfile := firstNonEmpty(strings.TrimSpace(getenv("MODAL_PROFILE")), cfgProfile)
			if creds, ok := parseModalTOML(data, requestedProfile, envOverride, cfgEnv); ok {
				return creds, nil
			}
		}
	}

	return nil, fmt.Errorf("%w: set MODAL_TOKEN_ID and MODAL_TOKEN_SECRET, store them in macOS Keychain, or configure ~/.modal.toml", types.ErrAuthRequired)
}

type modalTOMLProfile struct {
	TokenID     string
	TokenSecret string
	Environment string
	Active      bool
}

func parseModalTOML(data []byte, requestedProfile, envOverride, cfgEnv string) (*Credentials, bool) {
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, false
	}

	profiles := make(map[string]modalTOMLProfile, len(raw))
	names := make([]string, 0, len(raw))
	for name, val := range raw {
		tbl, ok := val.(map[string]any)
		if !ok {
			continue
		}
		p := modalTOMLProfile{
			TokenID:     strings.TrimSpace(asString(tbl["token_id"])),
			TokenSecret: strings.TrimSpace(asString(tbl["token_secret"])),
			Environment: strings.TrimSpace(asString(tbl["environment"])),
			Active:      asBool(tbl["active"]),
		}
		profiles[name] = p
		names = append(names, name)
	}
	sort.Strings(names)

	if requestedProfile != "" {
		p, ok := profiles[requestedProfile]
		if !ok || p.TokenID == "" || p.TokenSecret == "" {
			return nil, false
		}
		return &Credentials{
			TokenID:     p.TokenID,
			TokenSecret: p.TokenSecret,
			Environment: firstNonEmpty(envOverride, cfgEnv, p.Environment),
			Source:      "toml:" + requestedProfile,
		}, true
	}

	for _, name := range names {
		p := profiles[name]
		if p.Active && p.TokenID != "" && p.TokenSecret != "" {
			return &Credentials{
				TokenID:     p.TokenID,
				TokenSecret: p.TokenSecret,
				Environment: firstNonEmpty(envOverride, cfgEnv, p.Environment),
				Source:      "toml:" + name,
			}, true
		}
	}

	return nil, false
}

func lookupMacOSKeychain(service, account string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", fmt.Errorf("keychain unsupported on %s", runtime.GOOS)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "security", "find-generic-password", "-s", service, "-a", account, "-w")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
