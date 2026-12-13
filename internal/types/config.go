package types

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Config represents ~/.modalbox/config.toml.
type Config struct {
	HubURL          string `toml:"hub_url,omitempty" json:"hub_url,omitempty"`
	HubToken        string `toml:"hub_token,omitempty" json:"hub_token,omitempty"`
	TailscaleDomain string `toml:"tailscale_domain,omitempty" json:"tailscale_domain,omitempty"`
	ProxyAddr       string `toml:"proxy_addr,omitempty" json:"proxy_addr,omitempty"`
	SSHKeyPath      string `toml:"ssh_key_path,omitempty" json:"ssh_key_path,omitempty"`
	AppName         string `toml:"app_name,omitempty" json:"app_name,omitempty"`
	DefaultImage    string `toml:"default_image,omitempty" json:"default_image,omitempty"`
	ModalProfile    string `toml:"modal_profile,omitempty" json:"modal_profile,omitempty"`
	ModalEnv        string `toml:"modal_env,omitempty" json:"modal_env,omitempty"`
	ForwardAgent    bool   `toml:"forward_agent,omitempty" json:"forward_agent,omitempty"`
}

// StateDir returns the modalbox local state directory.
// Respects MODALBOX_DIR if set; otherwise defaults to ~/.modalbox.
func StateDir() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("MODALBOX_DIR")); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".modalbox"), nil
}

// EnsureStateDir creates the modalbox state directory with 0700 permissions.
func EnsureStateDir() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create state dir %s: %w", dir, err)
	}
	return dir, nil
}

// StateDBPath returns the path to state.db inside StateDir.
func StateDBPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "state.db"), nil
}

// ConfigPath returns the path to config.toml inside StateDir.
func ConfigPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.toml"), nil
}

// KnownHostsPath returns the path to known_hosts inside StateDir.
func KnownHostsPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "known_hosts"), nil
}

// DefaultKeyPath returns the path to modalbox's generated ed25519 private key.
func DefaultKeyPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "id_ed25519"), nil
}

// LoadConfig reads config.toml (if it exists) and applies environment variable overrides
// (MODALBOX_HUB, MODALBOX_HUB_TOKEN, MODALBOX_TAILSCALE_DOMAIN, MODALBOX_PROXY_ADDR).
func LoadConfig() (*Config, error) {
	path, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	return LoadConfigFromPath(path)
}

// LoadConfigFromPath reads config from a specific TOML file path and applies env overrides.
func LoadConfigFromPath(path string) (*Config, error) {
	cfg := &Config{
		ProxyAddr: DefaultProxyAddr,
		AppName:   DefaultAppName,
	}

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if len(data) > 0 {
		if err := toml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}

	if cfg.ProxyAddr == "" {
		cfg.ProxyAddr = DefaultProxyAddr
	}
	if cfg.AppName == "" {
		cfg.AppName = DefaultAppName
	}

	// Environment variable overrides.
	if v := strings.TrimSpace(os.Getenv("MODALBOX_HUB")); v != "" {
		cfg.HubURL = v
	}
	if v := strings.TrimSpace(os.Getenv("MODALBOX_HUB_TOKEN")); v != "" {
		cfg.HubToken = v
	}
	if v := strings.TrimSpace(os.Getenv("MODALBOX_TAILSCALE_DOMAIN")); v != "" {
		cfg.TailscaleDomain = v
	}
	if v := strings.TrimSpace(os.Getenv("MODALBOX_PROXY_ADDR")); v != "" {
		cfg.ProxyAddr = v
	}
	if v := strings.TrimSpace(os.Getenv("MODALBOX_APP")); v != "" {
		cfg.AppName = v
	}
	if v := strings.TrimSpace(os.Getenv("MODALBOX_IMAGE")); v != "" {
		cfg.DefaultImage = v
	}

	return cfg, nil
}

// SaveConfig writes cfg atomically to ~/.modalbox/config.toml with 0600 permissions.
func SaveConfig(cfg *Config) error {
	if _, err := EnsureStateDir(); err != nil {
		return err
	}
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	return SaveConfigToPath(path, cfg)
}

// SaveConfigToPath writes cfg atomically to path with 0600 permissions using a
// unique temporary file and fsync before rename.
func SaveConfigToPath(path string, cfg *Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data, err := toml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename config: %w", err)
	}
	cleanup = false
	return nil
}
