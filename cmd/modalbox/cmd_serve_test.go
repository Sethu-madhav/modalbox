package main

import (
	"bytes"
	"context"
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
	for _, k := range []string{"MODALBOX_HUB", "MODALBOX_HUB_TOKEN", "MODALBOX_TAILSCALE_DOMAIN", "MODALBOX_PROXY_ADDR", "MODALBOX_APP", "MODALBOX_IMAGE"} {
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
	if err := os.WriteFile(filepath.Join(stateDir, "config.toml"), []byte("app_name = \"custom-app\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODALBOX_PROXY_ADDR", "127.0.0.1:9999")

	cfg, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res, err := ensureServeHubToken("", cfg, true, false, fixedGen("generated-token"))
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

	// A later serve (e.g. launched by launchd) reuses the persisted token.
	cfg2, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res2, err := ensureServeHubToken("", cfg2, true, false, failGen(t))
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
	res, err := ensureServeHubToken("", cfg, false, false, failGen(t))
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

	// Flag token on a normal run: used as-is, not persisted.
	cfg, _ := types.LoadConfig()
	res, err := ensureServeHubToken("  flag-token  ", cfg, true, false, failGen(t))
	if err != nil || res.Token != "flag-token" || res.Generated || res.Persisted {
		t.Fatalf("flag token: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "config.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("flag token must not be persisted on a normal run")
	}

	// Env token: used, not generated.
	t.Setenv("MODALBOX_HUB_TOKEN", "env-token")
	cfg, _ = types.LoadConfig()
	res, err = ensureServeHubToken("", cfg, true, false, failGen(t))
	if err != nil || res.Token != "env-token" || res.Generated || res.Persisted {
		t.Fatalf("env token: res=%+v err=%v", res, err)
	}

	// With --install-launchd the token must land in config.toml, because the
	// LaunchAgent runs serve without the flag or the caller's environment.
	res, err = ensureServeHubToken("", cfg, true, true, failGen(t))
	if err != nil || res.Token != "env-token" || !res.Persisted {
		t.Fatalf("launchd env token: res=%+v err=%v", res, err)
	}
	if !strings.Contains(readConfigTOML(t, stateDir), "env-token") {
		t.Fatal("launchd install did not persist the env token")
	}
	// Persisting again is a no-op.
	res, err = ensureServeHubToken("", cfg, true, true, failGen(t))
	if err != nil || res.Persisted {
		t.Fatalf("second launchd persist: res=%+v err=%v", res, err)
	}

	res, err = ensureServeHubToken("flag-token", cfg, true, true, failGen(t))
	if err != nil || res.Token != "flag-token" || !res.Persisted {
		t.Fatalf("launchd flag token: res=%+v err=%v", res, err)
	}
	if !strings.Contains(readConfigTOML(t, stateDir), "flag-token") {
		t.Fatal("launchd install did not persist the flag token")
	}
}

func TestEnsureServeHubTokenGeneratorError(t *testing.T) {
	isolateServeEnv(t)
	cfg, _ := types.LoadConfig()
	_, err := ensureServeHubToken("", cfg, true, false, func() (string, error) { return "", errors.New("no entropy") })
	if err == nil || !strings.Contains(err.Error(), "no entropy") {
		t.Fatalf("err = %v, want generator error", err)
	}
	_, err = ensureServeHubToken("", cfg, true, false, fixedGen("   "))
	if err == nil {
		t.Fatal("expected error for empty generated token")
	}
}

func TestServeInstallLaunchdPersistsTokenOutsidePlist(t *testing.T) {
	home, stateDir := isolateServeEnv(t)

	run := func(args ...string) string {
		t.Helper()
		cmd := newServeCmd()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("serve %v: %v (stderr=%s)", args, err, errOut.String())
		}
		return out.String() + errOut.String()
	}

	out := run("--install-launchd", "--tailscale")

	cfg, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	token := cfg.HubToken
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(token) {
		t.Fatalf("persisted hub_token = %q, want generated 64-hex token", token)
	}
	if strings.Count(out, token) < 1 {
		t.Fatalf("install output does not show the generated token:\n%s", out)
	}
	for _, want := range []string{"modalbox init --hub", "--hub-token " + token, "login page"} {
		if !strings.Contains(out, want) {
			t.Fatalf("install output missing %q:\n%s", want, out)
		}
	}

	plistPath := filepath.Join(home, "Library", "LaunchAgents", "com.modalbox.serve.plist")
	plist, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	if strings.Contains(string(plist), token) || strings.Contains(string(plist), "hub-token") || strings.Contains(string(plist), "HUB_TOKEN") {
		t.Fatalf("plist must not carry the hub token:\n%s", plist)
	}
	if !strings.Contains(string(plist), "<string>--tailscale</string>") {
		t.Fatalf("plist missing --tailscale:\n%s", plist)
	}

	// What the LaunchAgent will run (`serve --addr ... --tailscale`) resolves the same token.
	res, err := ensureServeHubToken("", cfg, true, false, failGen(t))
	if err != nil || res.Token != token || res.Generated {
		t.Fatalf("launchd-run serve token: res=%+v err=%v, want persisted token", res, err)
	}

	// Re-installing does not rotate or reprint the token.
	out = run("--install-launchd", "--tailscale")
	if strings.Contains(out, token) {
		t.Fatalf("re-install reprinted the token:\n%s", out)
	}
	cfg, _ = types.LoadConfig()
	if cfg.HubToken != token {
		t.Fatalf("re-install changed hub_token: %q -> %q", token, cfg.HubToken)
	}

	// An explicit --hub-token at install time is saved to config, not to the plist.
	out = run("--install-launchd", "--tailscale", "--hub-token", "explicit-install-token")
	if !strings.Contains(out, "Saved the hub token") {
		t.Fatalf("install with --hub-token did not report saving:\n%s", out)
	}
	if !strings.Contains(readConfigTOML(t, stateDir), "explicit-install-token") {
		t.Fatal("--hub-token not persisted for the LaunchAgent")
	}
	plist, _ = os.ReadFile(plistPath)
	if strings.Contains(string(plist), "explicit-install-token") {
		t.Fatalf("plist must not carry --hub-token:\n%s", plist)
	}
}

func TestServeInstallLaunchdLoopbackNoToken(t *testing.T) {
	_, stateDir := isolateServeEnv(t)
	cmd := newServeCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--install-launchd"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("serve --install-launchd: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "config.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loopback-only install should not create a hub token (stat err=%v)\n%s", err, out.String())
	}
}

func TestServeHubURLHint(t *testing.T) {
	cases := []struct {
		cfg       *types.Config
		tailscale bool
		addr      string
		want      string
	}{
		{&types.Config{TailscaleDomain: "hub.my-tailnet.ts.net"}, true, "127.0.0.1:4321", "https://hub.my-tailnet.ts.net"},
		{&types.Config{}, true, "127.0.0.1:4321", "https://<this-machine>.<tailnet>.ts.net"},
		{&types.Config{}, false, "0.0.0.0:4321", "http://<this-machine>:4321"},
		{&types.Config{}, false, ":4321", "http://<this-machine>:4321"},
		{&types.Config{}, false, "100.64.0.1:4321", "http://100.64.0.1:4321"},
	}
	for _, tc := range cases {
		if got := serveHubURLHint(tc.cfg, tc.tailscale, tc.addr); got != tc.want {
			t.Errorf("serveHubURLHint(%+v, %v, %q) = %q, want %q", tc.cfg, tc.tailscale, tc.addr, got, tc.want)
		}
	}
}

func TestPersistTailscaleDomainKeepsEnvOverridesOffDisk(t *testing.T) {
	_, stateDir := isolateServeEnv(t)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	onDisk := "app_name = \"custom-app\"\nssh_key_path = \"/keys/id_ed25519\"\nhub_token = \"disk-token\"\n"
	if err := os.WriteFile(filepath.Join(stateDir, "config.toml"), []byte(onDisk), 0o600); err != nil {
		t.Fatal(err)
	}
	const secret = "env-only-secret-token"
	t.Setenv("MODALBOX_HUB_TOKEN", secret)
	t.Setenv("MODALBOX_PROXY_ADDR", "127.0.0.1:9999")
	t.Setenv("MODALBOX_HUB", "https://env-hub.example.ts.net")

	// What serve has in memory: env overrides applied on top of the file. The
	// old code saved this struct, which leaked every env-only value to disk.
	cfg, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HubToken != secret || cfg.ProxyAddr != "127.0.0.1:9999" || cfg.HubURL != "https://env-hub.example.ts.net" {
		t.Fatalf("LoadConfig did not apply env overrides: %+v", cfg)
	}

	if err := persistTailscaleDomain("mac.tail1234.ts.net"); err != nil {
		t.Fatalf("persistTailscaleDomain: %v", err)
	}

	path := filepath.Join(stateDir, "config.toml")
	fileCfg, err := readConfigFile(path)
	if err != nil {
		t.Fatalf("readConfigFile: %v", err)
	}
	want := types.Config{
		TailscaleDomain: "mac.tail1234.ts.net",
		AppName:         "custom-app",
		SSHKeyPath:      "/keys/id_ed25519",
		HubToken:        "disk-token",
	}
	if *fileCfg != want {
		t.Fatalf("config.toml = %+v, want %+v", *fileCfg, want)
	}
	raw := readConfigTOML(t, stateDir)
	for _, leaked := range []string{secret, "9999", "proxy_addr", "env-hub", "hub_url"} {
		if strings.Contains(raw, leaked) {
			t.Fatalf("config.toml contains env-only value %q:\n%s", leaked, raw)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("config.toml stat = %v, %v; want mode 0600", info, err)
	}
}

func TestPersistTailscaleDomainCreatesConfig(t *testing.T) {
	_, stateDir := isolateServeEnv(t)
	t.Setenv("MODALBOX_HUB_TOKEN", "env-only-secret-token")
	t.Setenv("MODALBOX_APP", "env-app")

	if err := persistTailscaleDomain("mac.tail1234.ts.net"); err != nil {
		t.Fatalf("persistTailscaleDomain: %v", err)
	}
	fileCfg, err := readConfigFile(filepath.Join(stateDir, "config.toml"))
	if err != nil {
		t.Fatalf("readConfigFile: %v", err)
	}
	if want := (types.Config{TailscaleDomain: "mac.tail1234.ts.net"}); *fileCfg != want {
		t.Fatalf("config.toml = %+v, want only tailscale_domain", *fileCfg)
	}
	raw := readConfigTOML(t, stateDir)
	if strings.Contains(raw, "env-only-secret-token") || strings.Contains(raw, "env-app") {
		t.Fatalf("config.toml contains env-only values:\n%s", raw)
	}
}

func TestPersistTailscaleDomainUnchangedDoesNotRewrite(t *testing.T) {
	_, stateDir := isolateServeEnv(t)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Comments and layout would be lost by a rewrite through toml.Marshal, so
	// identical bytes afterwards prove the file was not touched.
	orig := []byte("# hand-edited\ntailscale_domain   =   \"mac.tail1234.ts.net\"\n\n# keep me\napp_name = \"custom-app\"\n")
	path := filepath.Join(stateDir, "config.toml")
	if err := os.WriteFile(path, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODALBOX_HUB_TOKEN", "env-only-secret-token")

	if err := persistTailscaleDomain("mac.tail1234.ts.net"); err != nil {
		t.Fatalf("persistTailscaleDomain: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, orig) {
		t.Fatalf("config.toml was rewritten:\n%s", got)
	}

	// A different domain does update the file.
	if err := persistTailscaleDomain("other.tail9999.ts.net"); err != nil {
		t.Fatalf("persistTailscaleDomain: %v", err)
	}
	fileCfg, err := readConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if fileCfg.TailscaleDomain != "other.tail9999.ts.net" || fileCfg.AppName != "custom-app" || fileCfg.HubToken != "" {
		t.Fatalf("config.toml after change = %+v", *fileCfg)
	}
}

func TestPersistTailscaleDomainParseErrorMentionsPath(t *testing.T) {
	_, stateDir := isolateServeEnv(t)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stateDir, "config.toml")
	if err := os.WriteFile(path, []byte("not = [valid toml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := persistTailscaleDomain("mac.tail1234.ts.net")
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want parse error naming %s", err, path)
	}
}
