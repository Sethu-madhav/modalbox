package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// isolateServeEnv points HOME and MODALBOX_DIR at a temp dir and clears the
// env overrides LoadConfig honours, returning the state dir.
func isolateServeEnv(t *testing.T) (home, stateDir string) {
	t.Helper()
	home = t.TempDir()
	stateDir = filepath.Join(home, ".modalbox")
	t.Setenv("HOME", home)
	t.Setenv("MODALBOX_DIR", stateDir)
	for _, k := range []string{"MODALBOX_HUB", "MODALBOX_HUB_TOKEN", "MODALBOX_PROXY_ADDR", "MODALBOX_APP", "MODALBOX_IMAGE"} {
		t.Setenv(k, "")
	}
	return home, stateDir
}

func fixedGen(tok string) func() (string, error) {
	return func() (string, error) { return tok, nil }
}

func failGen(t *testing.T) func() (string, error) {
	return func() (string, error) {
		t.Helper()
		t.Fatal("token generator must not be called")
		return "", nil
	}
}

func readConfigTOML(t *testing.T, stateDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	return string(data)
}

func TestGenerateAuthTokenFormat(t *testing.T) {
	a, err := core.GenerateAuthToken()
	if err != nil {
		t.Fatalf("GenerateAuthToken: %v", err)
	}
	b, _ := core.GenerateAuthToken()
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a) {
		t.Fatalf("token %q is not 32 random bytes hex-encoded", a)
	}
	if a == b {
		t.Fatal("two generated tokens are identical")
	}
}

func TestEnsureServeHubTokenGeneratesAndPersistsWhenRemote(t *testing.T) {
	_, stateDir := isolateServeEnv(t)
	// Existing config values must survive; env overrides must not be baked in.
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "config.toml"), []byte("app_name = \"custom-app\"\ntailscale_domain = \"mac.tail1234.ts.net\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODALBOX_PROXY_ADDR", "127.0.0.1:9999")

	cfg, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res, err := ensureServeHubToken("", cfg, true, fixedGen("generated-token"))
	if err != nil {
		t.Fatalf("ensureServeHubToken: %v", err)
	}
	if res.Token != "generated-token" || !res.Generated || !res.Persisted {
		t.Fatalf("result = %+v, want generated+persisted", res)
	}
	if cfg.HubToken != "generated-token" {
		t.Fatalf("cfg.HubToken = %q, want generated token", cfg.HubToken)
	}
	if res.ConfigPath != filepath.Join(stateDir, "config.toml") {
		t.Fatalf("ConfigPath = %q", res.ConfigPath)
	}
	content := readConfigTOML(t, stateDir)
	if !strings.Contains(content, "generated-token") || !strings.Contains(content, "custom-app") {
		t.Fatalf("config.toml = %q, want hub_token added and app_name kept", content)
	}
	if strings.Contains(content, "9999") || strings.Contains(content, "proxy_addr") {
		t.Fatalf("config.toml baked in env override: %q", content)
	}
	if info, err := os.Stat(filepath.Join(stateDir, "config.toml")); err == nil && info.Mode().Perm() != 0o600 {
		t.Fatalf("config.toml mode = %v, want 0600", info.Mode().Perm())
	}

	// A later serve reuses the persisted token.
	cfg2, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res2, err := ensureServeHubToken("", cfg2, true, failGen(t))
	if err != nil {
		t.Fatalf("second ensureServeHubToken: %v", err)
	}
	if res2.Token != "generated-token" || res2.Generated || res2.Persisted {
		t.Fatalf("second result = %+v, want reuse of persisted token", res2)
	}
}

func TestEnsureServeHubTokenLoopbackOnlyNoToken(t *testing.T) {
	_, stateDir := isolateServeEnv(t)
	cfg, _ := types.LoadConfig()
	res, err := ensureServeHubToken("", cfg, false, failGen(t))
	if err != nil {
		t.Fatalf("ensureServeHubToken: %v", err)
	}
	if res.Token != "" || res.Generated || res.Persisted {
		t.Fatalf("result = %+v, want no token for loopback-only serve", res)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "config.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config.toml should not be written, stat err = %v", err)
	}
}

func TestEnsureServeHubTokenExplicitSources(t *testing.T) {
	_, stateDir := isolateServeEnv(t)

	// Flag token: used as-is, not persisted.
	cfg, _ := types.LoadConfig()
	res, err := ensureServeHubToken("  flag-token  ", cfg, true, failGen(t))
	if err != nil || res.Token != "flag-token" || res.Generated || res.Persisted {
		t.Fatalf("flag token: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "config.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("flag token must not be persisted")
	}

	// Env token: used, not generated.
	t.Setenv("MODALBOX_HUB_TOKEN", "env-token")
	cfg, _ = types.LoadConfig()
	res, err = ensureServeHubToken("", cfg, true, failGen(t))
	if err != nil || res.Token != "env-token" || res.Generated || res.Persisted {
		t.Fatalf("env token: res=%+v err=%v", res, err)
	}
}

func TestEnsureServeHubTokenGeneratorError(t *testing.T) {
	isolateServeEnv(t)
	cfg, _ := types.LoadConfig()
	_, err := ensureServeHubToken("", cfg, true, func() (string, error) { return "", errors.New("no entropy") })
	if err == nil || !strings.Contains(err.Error(), "no entropy") {
		t.Fatalf("err = %v, want generator error", err)
	}
	_, err = ensureServeHubToken("", cfg, true, fixedGen("   "))
	if err == nil {
		t.Fatal("expected error for empty generated token")
	}
}

func TestServeHubURLHint(t *testing.T) {
	cases := []struct {
		addr string
		want string
	}{
		{"0.0.0.0:4321", "http://<this-machine>:4321"},
		{":4321", "http://<this-machine>:4321"},
		{"[::]:4321", "http://<this-machine>:4321"},
		{"100.64.0.1:4321", "http://100.64.0.1:4321"},
	}
	for _, tc := range cases {
		if got := serveHubURLHint(tc.addr); got != tc.want {
			t.Errorf("serveHubURLHint(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

func TestPrintGeneratedHubTokenOutput(t *testing.T) {
	var buf bytes.Buffer
	printGeneratedHubToken(&buf, serveHubToken{
		Token:      "tok-abc",
		Generated:  true,
		Persisted:  true,
		ConfigPath: "/tmp/config.toml",
	}, "http://192.168.1.10:4321")
	out := buf.String()
	for _, want := range []string{"tok-abc", "/tmp/config.toml", "modalbox init --hub http://192.168.1.10:4321 --hub-token tok-abc"} {
		if !strings.Contains(out, want) {
			t.Errorf("printGeneratedHubToken missing %q:\n%s", want, out)
		}
	}
	for _, banned := range []string{"login page", "Tailscale", "launchd"} {
		if strings.Contains(out, banned) {
			t.Errorf("printGeneratedHubToken must not mention %q:\n%s", banned, out)
		}
	}
}

func TestReadConfigFileIgnoresLegacyTailscaleDomainAndReportsParseError(t *testing.T) {
	_, stateDir := isolateServeEnv(t)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stateDir, "config.toml")
	if err := os.WriteFile(path, []byte("tailscale_domain = \"mac.tail1234.ts.net\"\napp_name = \"custom-app\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readConfigFile(path)
	if err != nil {
		t.Fatalf("readConfigFile with legacy tailscale_domain: %v", err)
	}
	if got.AppName != "custom-app" {
		t.Fatalf("AppName = %q, want custom-app", got.AppName)
	}

	if err := os.WriteFile(path, []byte("not = [valid toml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = readConfigFile(path)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want parse error naming %s", err, path)
	}
}
