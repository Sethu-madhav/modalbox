package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestSupportedClientsAndParseClientName(t *testing.T) {
	supported := SupportedClients()
	want := []ClientName{
		ClientClaudeDesktop,
		ClientClaudeCode,
		ClientCodex,
		ClientCursor,
		ClientAll,
	}
	if !reflect.DeepEqual(supported, want) {
		t.Fatalf("SupportedClients() = %v; want %v", supported, want)
	}

	// Mutating returned slice must not affect subsequent calls.
	supported[0] = "mutated"
	if again := SupportedClients(); again[0] != ClientClaudeDesktop {
		t.Fatalf("SupportedClients() returned shared backing array: %v", again)
	}

	cases := []struct {
		raw     string
		want    ClientName
		wantErr bool
	}{
		{raw: "claude-desktop", want: ClientClaudeDesktop},
		{raw: "  CLAUDE-DESKTOP  ", want: ClientClaudeDesktop},
		{raw: "claude-code", want: ClientClaudeCode},
		{raw: "Codex", want: ClientCodex},
		{raw: "cursor", want: ClientCursor},
		{raw: "ALL", want: ClientAll},
		{raw: "", wantErr: true},
		{raw: "   ", wantErr: true},
		{raw: "claude", wantErr: true},
		{raw: "vscode", wantErr: true},
	}

	for _, tc := range cases {
		got, err := ParseClientName(tc.raw)
		if tc.wantErr {
			if !errors.Is(err, types.ErrInvalidConfig) {
				t.Errorf("ParseClientName(%q) err = %v; want ErrInvalidConfig", tc.raw, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseClientName(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseClientName(%q) = %q; want %q", tc.raw, got, tc.want)
		}
	}
}

func TestDefaultClaudeDesktopConfigPath(t *testing.T) {
	tests := []struct {
		name       string
		goos       string
		homeDir    string
		appDataDir string
		want       string
	}{
		{
			name:    "macOS",
			goos:    "darwin",
			homeDir: "/Users/alice",
			want:    "/Users/alice/Library/Application Support/Claude/claude_desktop_config.json",
		},
		{
			name:    "Linux",
			goos:    "linux",
			homeDir: "/home/alice",
			want:    "/home/alice/.config/Claude/claude_desktop_config.json",
		},
		{
			name:       "Windows explicit APPDATA",
			goos:       "windows",
			homeDir:    `C:\Users\alice`,
			appDataDir: `C:\Users\alice\AppData\Roaming`,
			want:       `C:\Users\alice\AppData\Roaming\Claude\claude_desktop_config.json`,
		},
		{
			name:       "Windows fallback to homeDir when APPDATA empty",
			goos:       "windows",
			homeDir:    `C:\Users\alice`,
			appDataDir: "",
			want:       `C:\Users\alice\AppData\Roaming\Claude\claude_desktop_config.json`,
		},
		{
			name:       "Windows custom APPDATA without homeDir",
			goos:       "windows",
			homeDir:    "",
			appDataDir: `D:\RoamingData`,
			want:       `D:\RoamingData\Claude\claude_desktop_config.json`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DefaultClaudeDesktopConfigPath(tc.goos, tc.homeDir, tc.appDataDir)
			if got != tc.want {
				t.Errorf("DefaultClaudeDesktopConfigPath(%q, %q, %q) = %q; want %q",
					tc.goos, tc.homeDir, tc.appDataDir, got, tc.want)
			}
		})
	}
}

func TestClaudeDesktopSetupJSONPreservationAndLifecycle(t *testing.T) {
	home := t.TempDir()
	cfgPath := DefaultClaudeDesktopConfigPath("darwin", home, "")

	t.Run("dry-run on missing file does not create anything", func(t *testing.T) {
		res, err := Run(context.Background(), ClientClaudeDesktop, Options{
			BinaryPath: "/opt/homebrew/bin/modalbox",
			GOOS:       "darwin",
			HomeDir:    home,
			DryRun:     true,
		})
		if err != nil {
			t.Fatalf("dry-run failed: %v", err)
		}
		if len(res) != 1 || res[0].Status != "dry-run" || res[0].Target != cfgPath || res[0].Client != ClientClaudeDesktop {
			t.Fatalf("unexpected dry-run result: %+v", res)
		}
		if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dry-run should not create file, stat err = %v", err)
		}
	})

	t.Run("uninstall on missing file returns skipped", func(t *testing.T) {
		res, err := Run(context.Background(), ClientClaudeDesktop, Options{
			BinaryPath: "/opt/homebrew/bin/modalbox",
			GOOS:       "darwin",
			HomeDir:    home,
			Uninstall:  true,
		})
		if err != nil {
			t.Fatalf("uninstall on missing file failed: %v", err)
		}
		if len(res) != 1 || res[0].Status != "skipped" || res[0].Target != cfgPath {
			t.Fatalf("unexpected skipped result: %+v", res)
		}
	})

	t.Run("preserves existing top-level keys and other mcpServers verbatim", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		seed := `{
  "globalShortcut": "Ctrl+Space",
  "bigInt": 9007199254740993,
  "preferences": {
    "theme": "dark",
    "html": "a < b & c > d"
  },
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/tmp"],
      "env": {
        "DEBUG": "1"
      }
    }
  }
}
`
		// Seed with looser 0644 permission to confirm atomic write enforces 0600.
		if err := os.WriteFile(cfgPath, []byte(seed), 0o644); err != nil {
			t.Fatal(err)
		}

		opts := Options{
			BinaryPath: "/opt/homebrew/bin/modalbox",
			GOOS:       "darwin",
			HomeDir:    home,
		}
		res, err := Run(context.Background(), ClientClaudeDesktop, opts)
		if err != nil {
			t.Fatalf("install failed: %v", err)
		}
		if len(res) != 1 || res[0].Status != "configured" || res[0].Target != cfgPath {
			t.Fatalf("unexpected install result: %+v", res)
		}

		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat config: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("file perm = %o; want 0600", perm)
		}

		firstBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		if !bytes.HasSuffix(firstBytes, []byte("\n")) || bytes.HasSuffix(firstBytes, []byte("\n\n")) {
			t.Errorf("expected single trailing newline, got:\n%q", string(firstBytes))
		}
		if !strings.Contains(string(firstBytes), "\n  \"mcpServers\": {\n") {
			t.Errorf("expected 2-space JSON indentation, got:\n%s", string(firstBytes))
		}
		if !strings.Contains(string(firstBytes), "9007199254740993") {
			t.Errorf("expected exact 64-bit integer preservation, got:\n%s", string(firstBytes))
		}
		if !strings.Contains(string(firstBytes), `"a < b & c > d"`) {
			t.Errorf("expected unescaped HTML characters preserved, got:\n%s", string(firstBytes))
		}

		var doc map[string]any
		if err := json.Unmarshal(firstBytes, &doc); err != nil {
			t.Fatalf("unmarshal written JSON: %v", err)
		}
		if doc["globalShortcut"] != "Ctrl+Space" {
			t.Errorf("globalShortcut = %v; want Ctrl+Space", doc["globalShortcut"])
		}
		servers := doc["mcpServers"].(map[string]any)
		if _, ok := servers["filesystem"]; !ok {
			t.Errorf("existing filesystem server was lost: %v", servers)
		}
		mb, ok := servers["modalbox"].(map[string]any)
		if !ok {
			t.Fatalf("missing modalbox entry: %v", servers)
		}
		if mb["command"] != "/opt/homebrew/bin/modalbox" {
			t.Errorf("modalbox.command = %v; want /opt/homebrew/bin/modalbox", mb["command"])
		}
		if !reflect.DeepEqual(mb["args"], []any{"mcp"}) {
			t.Errorf("modalbox.args = %v; want [mcp]", mb["args"])
		}
		if _, hasType := mb["type"]; hasType {
			t.Errorf("claude-desktop entry should not include type field: %v", mb)
		}

		// Idempotent re-run must be byte-for-byte identical.
		if _, err := Run(context.Background(), ClientClaudeDesktop, opts); err != nil {
			t.Fatalf("second install failed: %v", err)
		}
		secondBytes, _ := os.ReadFile(cfgPath)
		if !bytes.Equal(firstBytes, secondBytes) {
			t.Fatalf("re-run drifted:\nfirst:\n%s\nsecond:\n%s", firstBytes, secondBytes)
		}

		// Dry-run uninstall must not touch disk.
		dryUninstall := opts
		dryUninstall.Uninstall = true
		dryUninstall.DryRun = true
		res, err = Run(context.Background(), ClientClaudeDesktop, dryUninstall)
		if err != nil {
			t.Fatalf("dry-run uninstall failed: %v", err)
		}
		if len(res) != 1 || res[0].Status != "dry-run" {
			t.Fatalf("unexpected dry-run uninstall result: %+v", res)
		}
		afterDry, _ := os.ReadFile(cfgPath)
		if !bytes.Equal(firstBytes, afterDry) {
			t.Fatal("dry-run uninstall modified config file")
		}

		// Real uninstall removes only modalbox.
		uninstallOpts := opts
		uninstallOpts.Uninstall = true
		res, err = Run(context.Background(), ClientClaudeDesktop, uninstallOpts)
		if err != nil {
			t.Fatalf("uninstall failed: %v", err)
		}
		if len(res) != 1 || res[0].Status != "removed" {
			t.Fatalf("unexpected uninstall result: %+v", res)
		}

		afterRemoveBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read after uninstall: %v", err)
		}
		var afterDoc map[string]any
		if err := json.Unmarshal(afterRemoveBytes, &afterDoc); err != nil {
			t.Fatalf("unmarshal after uninstall: %v", err)
		}
		if afterDoc["globalShortcut"] != "Ctrl+Space" {
			t.Errorf("top-level key lost on uninstall: %v", afterDoc)
		}
		afterServers := afterDoc["mcpServers"].(map[string]any)
		if _, exists := afterServers["modalbox"]; exists {
			t.Errorf("modalbox entry should have been removed: %v", afterServers)
		}
		if _, exists := afterServers["filesystem"]; !exists {
			t.Errorf("existing filesystem server lost on uninstall: %v", afterServers)
		}

		// Second uninstall must return skipped without rewriting.
		past := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
		if err := os.Chtimes(cfgPath, past, past); err != nil {
			t.Fatal(err)
		}
		res, err = Run(context.Background(), ClientClaudeDesktop, uninstallOpts)
		if err != nil {
			t.Fatalf("second uninstall failed: %v", err)
		}
		if len(res) != 1 || res[0].Status != "skipped" {
			t.Fatalf("second uninstall result = %+v; want skipped", res)
		}
		statAfterSkip, _ := os.Stat(cfgPath)
		if !statAfterSkip.ModTime().Equal(past) {
			t.Errorf("skipped uninstall unnecessarily rewrote file")
		}
	})

	t.Run("empty file and malformed JSON handling", func(t *testing.T) {
		emptyPath := filepath.Join(t.TempDir(), "empty.json")
		if err := os.WriteFile(emptyPath, []byte("   \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := Run(context.Background(), ClientClaudeDesktop, Options{
			BinaryPath: "/usr/local/bin/modalbox",
			ConfigPath: emptyPath,
			HomeDir:    home,
		})
		if err != nil || len(res) != 1 || res[0].Status != "configured" {
			t.Fatalf("empty JSON install = (%+v, %v); want configured", res, err)
		}

		badPath := filepath.Join(t.TempDir(), "bad.json")
		badContent := "{not valid json"
		if err := os.WriteFile(badPath, []byte(badContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(context.Background(), ClientClaudeDesktop, Options{
			BinaryPath: "/usr/local/bin/modalbox",
			ConfigPath: badPath,
			HomeDir:    home,
		}); err == nil {
			t.Fatal("expected error for malformed JSON, got nil")
		}
		got, _ := os.ReadFile(badPath)
		if string(got) != badContent {
			t.Fatal("malformed JSON file was modified on error")
		}
	})

	t.Run("windows AppDataDir override writes to temp dir", func(t *testing.T) {
		appData := t.TempDir()
		res, err := Run(context.Background(), ClientClaudeDesktop, Options{
			BinaryPath: `C:\Tools\modalbox.exe`,
			GOOS:       "windows",
			HomeDir:    t.TempDir(),
			AppDataDir: appData,
		})
		if err != nil {
			t.Fatalf("windows setup failed: %v", err)
		}
		wantPath := filepath.Join(appData, "Claude", "claude_desktop_config.json")
		if len(res) != 1 || res[0].Target != wantPath || res[0].Status != "configured" {
			t.Fatalf("unexpected windows result: %+v (want target %q)", res, wantPath)
		}
		if _, err := os.Stat(wantPath); err != nil {
			t.Fatalf("expected file at %s: %v", wantPath, err)
		}
	})
}

func TestClaudeCodeCLIAndFallback(t *testing.T) {
	t.Run("CLI install, dry-run, idempotent re-run, and uninstall", func(t *testing.T) {
		home := t.TempDir()
		type call struct {
			name string
			args []string
		}
		var calls []call

		lookFound := func(file string) (string, error) {
			if file != "claude" {
				t.Errorf("unexpected LookPath(%q)", file)
			}
			return "/usr/local/bin/claude", nil
		}
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, call{name: name, args: append([]string(nil), args...)})
			return []byte("ok\n"), nil
		}

		// Dry-run install must NOT invoke CommandRunner.
		res, err := Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath:    "/opt/homebrew/bin/modalbox",
			HomeDir:       home,
			DryRun:        true,
			LookPath:      lookFound,
			CommandRunner: runner,
		})
		if err != nil {
			t.Fatalf("claude-code dry-run failed: %v", err)
		}
		if len(calls) != 0 {
			t.Fatalf("dry-run invoked CommandRunner: %+v", calls)
		}
		wantAddCmd := "claude mcp add --scope user --transport stdio modalbox -- /opt/homebrew/bin/modalbox mcp"
		if len(res) != 1 || res[0].Status != "dry-run" || res[0].Target != wantAddCmd {
			t.Fatalf("unexpected dry-run result: %+v; want target %q", res, wantAddCmd)
		}

		// Real install invokes exact command.
		res, err = Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath:    "/opt/homebrew/bin/modalbox",
			HomeDir:       home,
			LookPath:      lookFound,
			CommandRunner: runner,
		})
		if err != nil {
			t.Fatalf("claude-code install failed: %v", err)
		}
		if len(res) != 1 || res[0].Status != "configured" || res[0].Target != wantAddCmd {
			t.Fatalf("unexpected install result: %+v", res)
		}
		wantAddArgs := []string{"mcp", "add", "--scope", "user", "--transport", "stdio", "modalbox", "--", "/opt/homebrew/bin/modalbox", "mcp"}
		if len(calls) != 1 || calls[0].name != "/usr/local/bin/claude" || !reflect.DeepEqual(calls[0].args, wantAddArgs) {
			t.Fatalf("unexpected CommandRunner calls: %+v", calls)
		}

		// Dry-run uninstall must NOT invoke CommandRunner.
		calls = nil
		wantRemoveCmd := "claude mcp remove --scope user modalbox"
		res, err = Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath:    "/opt/homebrew/bin/modalbox",
			HomeDir:       home,
			Uninstall:     true,
			DryRun:        true,
			LookPath:      lookFound,
			CommandRunner: runner,
		})
		if err != nil {
			t.Fatalf("claude-code dry-run uninstall failed: %v", err)
		}
		if len(calls) != 0 {
			t.Fatalf("dry-run uninstall invoked CommandRunner: %+v", calls)
		}
		if len(res) != 1 || res[0].Status != "dry-run" || res[0].Target != wantRemoveCmd {
			t.Fatalf("unexpected dry-run uninstall result: %+v", res)
		}

		// Real uninstall invokes exact remove command.
		res, err = Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath:    "/opt/homebrew/bin/modalbox",
			HomeDir:       home,
			Uninstall:     true,
			LookPath:      lookFound,
			CommandRunner: runner,
		})
		if err != nil {
			t.Fatalf("claude-code uninstall failed: %v", err)
		}
		if len(res) != 1 || res[0].Status != "removed" || res[0].Target != wantRemoveCmd {
			t.Fatalf("unexpected uninstall result: %+v", res)
		}
		wantRemoveArgs := []string{"mcp", "remove", "--scope", "user", "modalbox"}
		if len(calls) != 1 || !reflect.DeepEqual(calls[0].args, wantRemoveArgs) {
			t.Fatalf("unexpected uninstall args: %+v", calls)
		}

		// Already-exists on add automatically removes and re-adds.
		calls = nil
		attempt := 0
		res, err = Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath: "/opt/homebrew/bin/modalbox",
			HomeDir:    home,
			LookPath:   lookFound,
			CommandRunner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				calls = append(calls, call{name: name, args: append([]string(nil), args...)})
				attempt++
				if attempt == 1 {
					return []byte("MCP server modalbox already exists in user config"), errors.New("exit status 1")
				}
				return []byte("ok"), nil
			},
		})
		if err != nil || len(res) != 1 || res[0].Status != "configured" {
			t.Fatalf("already-exists retry = (%+v, %v); want configured", res, err)
		}
		if len(calls) != 3 {
			t.Fatalf("expected 3 calls (add, remove, add), got %d: %+v", len(calls), calls)
		}

		// Not-found on remove yields skipped.
		res, err = Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath: "/opt/homebrew/bin/modalbox",
			HomeDir:    home,
			Uninstall:  true,
			LookPath:   lookFound,
			CommandRunner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				return []byte("MCP server modalbox not found"), errors.New("exit status 1")
			},
		})
		if err != nil || len(res) != 1 || res[0].Status != "skipped" {
			t.Fatalf("not-found uninstall = (%+v, %v); want skipped", res, err)
		}
	})

	t.Run("fallback to ~/.claude.json when claude binary missing", func(t *testing.T) {
		home := t.TempDir()
		claudeJSON := filepath.Join(home, ".claude.json")
		seed := `{
  "numStartups": 42,
  "projects": {
    "/work/app": {"allowedTools": ["Bash"]}
  },
  "mcpServers": {
    "linear": {
      "type": "http",
      "url": "https://mcp.linear.app/sse"
    }
  }
}
`
		if err := os.WriteFile(claudeJSON, []byte(seed), 0o644); err != nil {
			t.Fatal(err)
		}

		lookMissing := func(file string) (string, error) {
			return "", exec.ErrNotFound
		}
		runnerCalled := false
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			runnerCalled = true
			return nil, nil
		}

		res, err := Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath:    "/usr/local/bin/modalbox",
			HomeDir:       home,
			LookPath:      lookMissing,
			CommandRunner: runner,
		})
		if err != nil {
			t.Fatalf("fallback install failed: %v", err)
		}
		if runnerCalled {
			t.Fatal("CommandRunner must not be invoked when claude is missing")
		}
		if len(res) != 1 || res[0].Status != "configured" || res[0].Target != claudeJSON {
			t.Fatalf("unexpected fallback result: %+v", res)
		}

		info, err := os.Stat(claudeJSON)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("~/.claude.json perm = %o; want 0600", perm)
		}

		raw, _ := os.ReadFile(claudeJSON)
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["numStartups"] != float64(42) {
			t.Errorf("numStartups lost: %v", doc["numStartups"])
		}
		if _, ok := doc["projects"].(map[string]any)["/work/app"]; !ok {
			t.Errorf("projects lost: %v", doc["projects"])
		}
		servers := doc["mcpServers"].(map[string]any)
		if _, ok := servers["linear"]; !ok {
			t.Errorf("existing linear server lost: %v", servers)
		}
		mb := servers["modalbox"].(map[string]any)
		if mb["type"] != "stdio" || mb["command"] != "/usr/local/bin/modalbox" || !reflect.DeepEqual(mb["args"], []any{"mcp"}) {
			t.Errorf("unexpected modalbox entry in ~/.claude.json: %v", mb)
		}

		// Uninstall removes only modalbox.
		res, err = Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath: "/usr/local/bin/modalbox",
			HomeDir:    home,
			Uninstall:  true,
			LookPath:   lookMissing,
		})
		if err != nil || len(res) != 1 || res[0].Status != "removed" {
			t.Fatalf("fallback uninstall = (%+v, %v); want removed", res, err)
		}
		rawAfter, _ := os.ReadFile(claudeJSON)
		var afterDoc map[string]any
		if err := json.Unmarshal(rawAfter, &afterDoc); err != nil {
			t.Fatal(err)
		}
		if _, exists := afterDoc["mcpServers"].(map[string]any)["modalbox"]; exists {
			t.Errorf("modalbox not removed: %v", afterDoc["mcpServers"])
		}
		if _, exists := afterDoc["mcpServers"].(map[string]any)["linear"]; !exists {
			t.Errorf("linear server lost on uninstall: %v", afterDoc["mcpServers"])
		}
	})

	t.Run("explicit ConfigPath bypasses claude CLI even when present on PATH", func(t *testing.T) {
		home := t.TempDir()
		customCfg := filepath.Join(home, "custom-claude.json")
		cliCalled := false

		res, err := Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath: "/usr/local/bin/modalbox",
			ConfigPath: customCfg,
			HomeDir:    home,
			LookPath:   func(string) (string, error) { return "/usr/local/bin/claude", nil },
			CommandRunner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				cliCalled = true
				return nil, nil
			},
		})
		if err != nil {
			t.Fatalf("ConfigPath override failed: %v", err)
		}
		if cliCalled {
			t.Fatal("CLI must not be called when ConfigPath is explicitly set")
		}
		if len(res) != 1 || res[0].Target != customCfg || res[0].Status != "configured" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if _, err := os.Stat(customCfg); err != nil {
			t.Fatalf("expected custom config file at %s: %v", customCfg, err)
		}
	})
}

func TestCodexSetupTOMLPreservationAndSSHConfig(t *testing.T) {
	home := t.TempDir()
	sshCfg := filepath.Join(home, ".ssh", "config")
	codexCfg := filepath.Join(home, ".codex", "config.toml")

	// Seed existing SSH config and Codex TOML config.
	if err := os.MkdirAll(filepath.Dir(sshCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	initialSSH := "Host prod\n  HostName 10.0.0.1\n  User ops\n"
	if err := os.WriteFile(sshCfg, []byte(initialSSH), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(codexCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	initialTOML := `model = "o3"
approval_policy = "on-request"

[features]
shell_snapshot = true

[mcp_servers.github]
command = "npx"
args = ["-y", "@modelcontextprotocol/server-github"]

[mcp_servers.github.env]
GITHUB_TOKEN = "ghp_secret"
`
	if err := os.WriteFile(codexCfg, []byte(initialTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	baseOpts := Options{
		BinaryPath:     "/opt/homebrew/bin/modalbox",
		HomeDir:        home,
		IdentityFile:   filepath.Join(home, ".modalbox", "id_ed25519"),
		KnownHostsPath: filepath.Join(home, ".modalbox", "known_hosts"),
		ForwardAgent:   true,
	}

	// Dry-run must not modify SSH config or TOML config.
	dryOpts := baseOpts
	dryOpts.DryRun = true
	res, err := Run(context.Background(), ClientCodex, dryOpts)
	if err != nil {
		t.Fatalf("codex dry-run failed: %v", err)
	}
	if len(res) != 2 || res[0].Status != "dry-run" || res[1].Status != "dry-run" {
		t.Fatalf("unexpected codex dry-run results: %+v", res)
	}
	if got, _ := os.ReadFile(sshCfg); string(got) != initialSSH {
		t.Fatal("codex dry-run modified ssh config")
	}
	if got, _ := os.ReadFile(codexCfg); string(got) != initialTOML {
		t.Fatal("codex dry-run modified config.toml")
	}

	// Real install updates SSH config and preserves TOML config.
	res, err = Run(context.Background(), ClientCodex, baseOpts)
	if err != nil {
		t.Fatalf("codex install failed: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("expected 2 results for codex install, got %+v", res)
	}
	if res[0].Client != ClientCodex || res[0].Status != "configured" || res[0].Target != sshCfg {
		t.Errorf("unexpected ssh result: %+v", res[0])
	}
	if res[1].Client != ClientCodex || res[1].Status != "configured" || res[1].Target != codexCfg {
		t.Errorf("unexpected toml result: %+v", res[1])
	}

	sshAfter, err := os.ReadFile(sshCfg)
	if err != nil {
		t.Fatal(err)
	}
	sshText := string(sshAfter)
	for _, want := range []string{
		"Host prod\n  HostName 10.0.0.1\n  User ops\n",
		ssh.SSHConfigBeginMarker,
		"Host modalbox-*",
		"ProxyCommand /opt/homebrew/bin/modalbox ssh-proxy %h",
		"  ForwardAgent yes\n",
		ssh.SSHConfigEndMarker,
	} {
		if !strings.Contains(sshText, want) {
			t.Errorf("ssh config missing %q:\n%s", want, sshText)
		}
	}

	tomlInfo, err := os.Stat(codexCfg)
	if err != nil {
		t.Fatal(err)
	}
	if perm := tomlInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("codex config.toml perm = %o; want 0600", perm)
	}

	firstTOML, err := os.ReadFile(codexCfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(firstTOML), "[mcp_servers.modalbox]") {
		t.Errorf("expected [mcp_servers.modalbox] table in config.toml:\n%s", string(firstTOML))
	}
	var parsed map[string]any
	if err := toml.Unmarshal(firstTOML, &parsed); err != nil {
		t.Fatalf("unmarshal written config.toml: %v\ncontent:\n%s", err, string(firstTOML))
	}
	if parsed["model"] != "o3" || parsed["approval_policy"] != "on-request" {
		t.Errorf("top-level TOML keys not preserved: %+v", parsed)
	}
	features := parsed["features"].(map[string]any)
	if features["shell_snapshot"] != true {
		t.Errorf("features table not preserved: %+v", features)
	}
	mcpServers := parsed["mcp_servers"].(map[string]any)
	gh := mcpServers["github"].(map[string]any)
	if gh["command"] != "npx" || gh["env"].(map[string]any)["GITHUB_TOKEN"] != "ghp_secret" {
		t.Errorf("existing github MCP server not preserved: %+v", gh)
	}
	mb := mcpServers["modalbox"].(map[string]any)
	if mb["command"] != "/opt/homebrew/bin/modalbox" || !reflect.DeepEqual(mb["args"], []any{"mcp"}) {
		t.Errorf("unexpected modalbox TOML entry: %+v", mb)
	}

	// Idempotent re-run produces identical files.
	if _, err := Run(context.Background(), ClientCodex, baseOpts); err != nil {
		t.Fatalf("second codex install failed: %v", err)
	}
	secondTOML, _ := os.ReadFile(codexCfg)
	if !bytes.Equal(firstTOML, secondTOML) {
		t.Fatalf("codex config.toml drifted on re-run:\nfirst:\n%s\nsecond:\n%s", firstTOML, secondTOML)
	}
	secondSSH, _ := os.ReadFile(sshCfg)
	if !bytes.Equal(sshAfter, secondSSH) {
		t.Fatalf("ssh config drifted on re-run")
	}

	// Uninstall removes ONLY mcp_servers.modalbox and leaves SSH config untouched.
	past := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(sshCfg, past, past); err != nil {
		t.Fatal(err)
	}
	uninstallOpts := baseOpts
	uninstallOpts.Uninstall = true
	res, err = Run(context.Background(), ClientCodex, uninstallOpts)
	if err != nil {
		t.Fatalf("codex uninstall failed: %v", err)
	}
	if len(res) != 1 || res[0].Status != "removed" || res[0].Target != codexCfg {
		t.Fatalf("unexpected codex uninstall result: %+v", res)
	}

	sshStat, _ := os.Stat(sshCfg)
	if !sshStat.ModTime().Equal(past) {
		t.Errorf("codex uninstall modified SSH config unexpectedly")
	}
	sshAfterUninstall, _ := os.ReadFile(sshCfg)
	if !bytes.Equal(sshAfter, sshAfterUninstall) {
		t.Errorf("codex uninstall changed SSH config content")
	}

	tomlAfterUninstall, _ := os.ReadFile(codexCfg)
	var parsedAfter map[string]any
	if err := toml.Unmarshal(tomlAfterUninstall, &parsedAfter); err != nil {
		t.Fatalf("unmarshal after uninstall: %v", err)
	}
	if parsedAfter["model"] != "o3" {
		t.Errorf("model lost after uninstall: %+v", parsedAfter)
	}
	afterServers := parsedAfter["mcp_servers"].(map[string]any)
	if _, exists := afterServers["modalbox"]; exists {
		t.Errorf("modalbox not removed from config.toml: %+v", afterServers)
	}
	if _, exists := afterServers["github"]; !exists {
		t.Errorf("github MCP server lost on uninstall: %+v", afterServers)
	}

	// Uninstall when modalbox is the sole MCP server removes mcp_servers cleanly and preserves top-level keys.
	soleHome := t.TempDir()
	soleTOML := filepath.Join(soleHome, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(soleTOML), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(soleTOML, []byte("model = \"o3\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), ClientCodex, Options{BinaryPath: "/usr/local/bin/modalbox", HomeDir: soleHome}); err != nil {
		t.Fatal(err)
	}
	if res, err := Run(context.Background(), ClientCodex, Options{BinaryPath: "/usr/local/bin/modalbox", HomeDir: soleHome, Uninstall: true, DryRun: true}); err != nil || len(res) != 1 || res[0].Status != "dry-run" {
		t.Fatalf("sole codex dry-run uninstall = (%+v, %v); want dry-run", res, err)
	}
	if res, err := Run(context.Background(), ClientCodex, Options{BinaryPath: "/usr/local/bin/modalbox", HomeDir: soleHome, Uninstall: true}); err != nil || len(res) != 1 || res[0].Status != "removed" {
		t.Fatalf("sole codex uninstall = (%+v, %v); want removed", res, err)
	}
	soleAfter, _ := os.ReadFile(soleTOML)
	var soleParsed map[string]any
	if err := toml.Unmarshal(soleAfter, &soleParsed); err != nil {
		t.Fatal(err)
	}
	if soleParsed["model"] != "o3" {
		t.Errorf("sole model lost: %+v", soleParsed)
	}
	if _, hasServers := soleParsed["mcp_servers"]; hasServers {
		t.Errorf("empty mcp_servers table should be pruned: %s", string(soleAfter))
	}
	if res, err := Run(context.Background(), ClientCodex, Options{BinaryPath: "/usr/local/bin/modalbox", HomeDir: soleHome, Uninstall: true}); err != nil || len(res) != 1 || res[0].Status != "skipped" {
		t.Fatalf("repeat sole codex uninstall = (%+v, %v); want skipped", res, err)
	}

	// Malformed TOML must fail without touching SSH config.
	badHome := t.TempDir()
	badTOML := filepath.Join(badHome, ".codex", "config.toml")
	badSSH := filepath.Join(badHome, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(badTOML), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badTOML, []byte("[[broken toml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), ClientCodex, Options{
		BinaryPath: "/usr/local/bin/modalbox",
		HomeDir:    badHome,
	}); err == nil {
		t.Fatal("expected error for malformed config.toml, got nil")
	}
	if _, err := os.Stat(badSSH); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SSH config must not be created when config.toml fails to parse; stat err = %v", err)
	}
}

func TestCursorSetupJSONAndSSHConfig(t *testing.T) {
	home := t.TempDir()
	sshCfg := filepath.Join(home, ".ssh", "config")
	cursorCfg := filepath.Join(home, ".cursor", "mcp.json")

	if err := os.MkdirAll(filepath.Dir(cursorCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{
  "mcpServers": {
    "postgres": {
      "command": "uvx",
      "args": ["mcp-server-postgres"]
    }
  }
}
`
	if err := os.WriteFile(cursorCfg, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		BinaryPath:    "/usr/local/bin/modalbox",
		HomeDir:       home,
		SSHConfigPath: sshCfg,
		ForwardAgent:  true,
	}

	// Dry-run does not create SSH config or modify mcp.json.
	dryOpts := opts
	dryOpts.DryRun = true
	res, err := Run(context.Background(), ClientCursor, dryOpts)
	if err != nil {
		t.Fatalf("cursor dry-run failed: %v", err)
	}
	if len(res) != 2 || res[0].Status != "dry-run" || res[1].Status != "dry-run" {
		t.Fatalf("unexpected cursor dry-run results: %+v", res)
	}
	if _, err := os.Stat(sshCfg); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cursor dry-run should not create ssh config")
	}

	// Install updates SSH config and Cursor mcp.json.
	res, err = Run(context.Background(), ClientCursor, opts)
	if err != nil {
		t.Fatalf("cursor install failed: %v", err)
	}
	if len(res) != 2 || res[0].Status != "configured" || res[1].Status != "configured" {
		t.Fatalf("unexpected cursor install results: %+v", res)
	}

	sshBytes, err := os.ReadFile(sshCfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sshBytes), "Host modalbox-*") || !strings.Contains(string(sshBytes), "  ForwardAgent yes\n") {
		t.Errorf("cursor ssh config missing expected directives:\n%s", string(sshBytes))
	}

	info, err := os.Stat(cursorCfg)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("cursor mcp.json perm = %o; want 0600", perm)
	}

	raw, _ := os.ReadFile(cursorCfg)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	servers := doc["mcpServers"].(map[string]any)
	if _, ok := servers["postgres"]; !ok {
		t.Errorf("existing postgres server lost: %v", servers)
	}
	mb := servers["modalbox"].(map[string]any)
	if mb["command"] != "/usr/local/bin/modalbox" || !reflect.DeepEqual(mb["args"], []any{"mcp"}) {
		t.Errorf("unexpected modalbox entry in cursor mcp.json: %v", mb)
	}

	// Uninstall removes modalbox from mcp.json without touching SSH config.
	uninstallOpts := opts
	uninstallOpts.Uninstall = true
	res, err = Run(context.Background(), ClientCursor, uninstallOpts)
	if err != nil {
		t.Fatalf("cursor uninstall failed: %v", err)
	}
	if len(res) != 1 || res[0].Status != "removed" || res[0].Target != cursorCfg {
		t.Fatalf("unexpected cursor uninstall results: %+v", res)
	}
	sshAfter, _ := os.ReadFile(sshCfg)
	if !bytes.Equal(sshBytes, sshAfter) {
		t.Errorf("cursor uninstall modified SSH config")
	}
	rawAfter, _ := os.ReadFile(cursorCfg)
	var afterDoc map[string]any
	if err := json.Unmarshal(rawAfter, &afterDoc); err != nil {
		t.Fatal(err)
	}
	afterServers := afterDoc["mcpServers"].(map[string]any)
	if _, exists := afterServers["modalbox"]; exists {
		t.Errorf("modalbox should be removed from cursor mcp.json")
	}
	if _, exists := afterServers["postgres"]; !exists {
		t.Errorf("postgres server should remain in cursor mcp.json")
	}

	// Malformed Cursor mcp.json must fail without touching SSH config.
	badHome := t.TempDir()
	badCursor := filepath.Join(badHome, ".cursor", "mcp.json")
	badSSH := filepath.Join(badHome, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(badCursor), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badCursor, []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), ClientCursor, Options{
		BinaryPath: "/usr/local/bin/modalbox",
		HomeDir:    badHome,
	}); err == nil {
		t.Fatal("expected error for malformed cursor mcp.json, got nil")
	}
	if _, err := os.Stat(badSSH); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SSH config must not be created when cursor mcp.json fails to parse; stat err = %v", err)
	}
}

func TestRunAllOrchestrationAndIdempotency(t *testing.T) {
	home := t.TempDir()

	// --config with "all" must fail with ErrInvalidConfig.
	_, err := Run(context.Background(), ClientAll, Options{
		BinaryPath: "/opt/homebrew/bin/modalbox",
		ConfigPath: filepath.Join(home, "custom.json"),
		HomeDir:    home,
		GOOS:       "darwin",
	})
	if !errors.Is(err, types.ErrInvalidConfig) {
		t.Fatalf("Run(all) with ConfigPath err = %v; want ErrInvalidConfig", err)
	}

	var cliCalls [][]string
	opts := Options{
		BinaryPath:   "/opt/homebrew/bin/modalbox",
		HomeDir:      home,
		GOOS:         "darwin",
		ForwardAgent: true,
		LookPath:     func(file string) (string, error) { return "/usr/local/bin/claude", nil },
		CommandRunner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cliCalls = append(cliCalls, append([]string{name}, args...))
			return []byte("ok"), nil
		},
	}

	// Dry-run all writes nothing and runs zero commands.
	dryOpts := opts
	dryOpts.DryRun = true
	dryRes, err := Run(context.Background(), ClientAll, dryOpts)
	if err != nil {
		t.Fatalf("all dry-run failed: %v", err)
	}
	if len(cliCalls) != 0 {
		t.Fatalf("all dry-run invoked CLI: %+v", cliCalls)
	}
	wantOrder := []ClientName{
		ClientClaudeDesktop,
		ClientClaudeCode,
		ClientCodex,
		ClientCodex,
		ClientCursor,
		ClientCursor,
	}
	if len(dryRes) != len(wantOrder) {
		t.Fatalf("all dry-run len = %d; want %d (%+v)", len(dryRes), len(wantOrder), dryRes)
	}
	for i, r := range dryRes {
		if r.Client != wantOrder[i] || r.Status != "dry-run" {
			t.Errorf("dryRes[%d] = %+v; want client=%s status=dry-run", i, r, wantOrder[i])
		}
	}

	// Real all install configures every client in order.
	res1, err := Run(context.Background(), ClientAll, opts)
	if err != nil {
		t.Fatalf("all install failed: %v", err)
	}
	if len(res1) != len(wantOrder) {
		t.Fatalf("all install len = %d; want %d (%+v)", len(res1), len(wantOrder), res1)
	}
	for i, r := range res1 {
		if r.Client != wantOrder[i] || r.Status != "configured" {
			t.Errorf("res1[%d] = %+v; want client=%s status=configured", i, r, wantOrder[i])
		}
	}
	if len(cliCalls) != 1 {
		t.Fatalf("expected 1 claude CLI call, got %d", len(cliCalls))
	}

	paths := []string{
		DefaultClaudeDesktopConfigPath("darwin", home, ""),
		filepath.Join(home, ".codex", "config.toml"),
		filepath.Join(home, ".cursor", "mcp.json"),
		filepath.Join(home, ".ssh", "config"),
	}
	snapshots := make(map[string][]byte, len(paths))
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("expected file %s to exist after all install: %v", p, err)
		}
		snapshots[p] = b
	}

	// Second all run must leave every file byte-for-byte identical.
	res2, err := Run(context.Background(), ClientAll, opts)
	if err != nil {
		t.Fatalf("second all install failed: %v", err)
	}
	if len(res2) != len(wantOrder) {
		t.Fatalf("second all install len = %d; want %d", len(res2), len(wantOrder))
	}
	for _, p := range paths {
		after, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s on second run: %v", p, err)
		}
		if !bytes.Equal(snapshots[p], after) {
			t.Errorf("file %s drifted on idempotent all re-run", p)
		}
	}

	// Uninstall all removes modalbox from all 4 clients without deleting SSH config.
	uninstallOpts := opts
	uninstallOpts.Uninstall = true
	uRes, err := Run(context.Background(), ClientAll, uninstallOpts)
	if err != nil {
		t.Fatalf("all uninstall failed: %v", err)
	}
	wantUninstallOrder := []ClientName{
		ClientClaudeDesktop,
		ClientClaudeCode,
		ClientCodex,
		ClientCursor,
	}
	if len(uRes) != len(wantUninstallOrder) {
		t.Fatalf("all uninstall len = %d; want %d (%+v)", len(uRes), len(wantUninstallOrder), uRes)
	}
	for i, r := range uRes {
		if r.Client != wantUninstallOrder[i] || r.Status != "removed" {
			t.Errorf("uRes[%d] = %+v; want client=%s status=removed", i, r, wantUninstallOrder[i])
		}
	}
	sshAfter, _ := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	if !bytes.Equal(snapshots[filepath.Join(home, ".ssh", "config")], sshAfter) {
		t.Errorf("all uninstall should leave SSH config intact")
	}

	// Cancelled context returns context.Canceled immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, ClientAll, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v; want context.Canceled", err)
	}
}
