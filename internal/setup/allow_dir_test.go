package setup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// registeredArgs reads back what a client's configuration file says.
func registeredArgs(t *testing.T, file string) []string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	type server struct {
		Args []string `json:"args" toml:"args"`
	}
	var doc struct {
		JSON map[string]server `json:"mcpServers"`
		TOML map[string]server `toml:"mcp_servers"`
	}
	if filepath.Ext(file) == ".toml" {
		err = toml.Unmarshal(data, &doc)
		doc.JSON = doc.TOML
	} else {
		err = json.Unmarshal(data, &doc)
	}
	if err != nil {
		t.Fatal(err)
	}
	return doc.JSON["modalbox"].Args
}

func TestAllowDirsInConfigFiles(t *testing.T) {
	for client, name := range map[ClientName]string{
		ClientClaudeDesktop: "desktop.json", ClientClaudeCode: "claude.json", ClientCursor: "mcp.json",
	} {
		t.Run(string(client), func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, name)
			dirA, dirB := filepath.Join(home, "a b"), filepath.Join(home, "b")
			if err := os.MkdirAll(dirA, 0o755); err != nil {
				t.Fatal(err)
			}
			run := func(dryRun, uninstall bool, dirs ...string) Result {
				t.Helper()
				res, err := Run(context.Background(), client, Options{
					BinaryPath: "/bin/modalbox", ConfigPath: file, HomeDir: home, AllowDirs: dirs, DryRun: dryRun, Uninstall: uninstall,
				})
				if err != nil {
					t.Fatal(err)
				}
				return res[len(res)-1]
			}
			expect := func(step string, r Result, note string, want ...string) {
				t.Helper()
				if got := registeredArgs(t, file); !reflect.DeepEqual(got, want) || !r.Registered || !reflect.DeepEqual(mcpArgs(r.AllowDirs), want) {
					t.Errorf("%s: registered %q, reported %+v, want %q", step, got, r, want)
				}
				if (note == "") != (r.Note == "") || !strings.Contains(r.Note, note) {
					t.Errorf("%s: note = %q, want %q", step, r.Note, note)
				}
			}

			r := run(true, false, dirA)
			if _, err := os.Stat(file); !os.IsNotExist(err) || !strings.Contains(r.Detail, `mcp --allow-dir "`) || len(r.AllowDirs) != 1 {
				t.Errorf("dry run: %+v, %v", r, err)
			}
			expect("no flag", run(false, false), "", "mcp")
			expect("two", run(false, false, dirA, dirB), "", "mcp", "--allow-dir", dirA, "--allow-dir", dirB)
			expect("dry run without the flag", run(true, false), "kept --allow-dir "+dirA, "mcp", "--allow-dir", dirA, "--allow-dir", dirB)
			expect("again without the flag", run(false, false), dirB+" is not a directory now", "mcp", "--allow-dir", dirA, "--allow-dir", dirB)
			expect("replaced", run(false, false, dirA), "", "mcp", "--allow-dir", dirA)
			if r := run(false, true); r.Registered {
				t.Errorf("uninstall: %+v", r)
			}
			expect("after uninstall", run(false, false), "", "mcp")
		})
	}
}

func TestAllowDirsIn(t *testing.T) {
	if got := allowDirsIn([]string{"mcp", "--allow-dir=/a", "--allow-dir", "/b", "--allow-dir"}); !reflect.DeepEqual(got, []string{"/a", "/b"}) {
		t.Errorf("allowDirsIn = %q", got)
	}
}

func TestAllowDirsWithClaudeCLI(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	var added []string
	exists := false
	run := func(dirs ...string) Result {
		t.Helper()
		added = nil
		res, err := Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath: "/bin/modalbox", HomeDir: home, AllowDirs: dirs,
			LookPath: func(string) (string, error) { return "claude", nil },
			CommandRunner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				switch {
				case args[1] == "remove":
					exists = false
				case exists:
					return []byte("MCP server modalbox already exists in user config"), errors.New("exit status 1")
				default:
					exists, added = true, args
				}
				return nil, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res[0]
	}
	tail := func() string { return strings.Join(added[7:], " ") }

	run(dir)
	if want := "-- /bin/modalbox mcp --allow-dir " + dir; tail() != want {
		t.Errorf("added %q, want %q", tail(), want)
	}
	entry, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"modalbox": map[string]any{"type": "stdio", "command": "x", "args": []string{"mcp", "--allow-dir", dir}}}})
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), entry, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := run(); tail() != "-- /bin/modalbox mcp --allow-dir "+dir || !strings.HasPrefix(r.Note, "kept --allow-dir "+dir) {
		t.Errorf("kept: added %q, note %q", tail(), r.Note)
	}
}

func TestAllowDirsWithCodexCLI(t *testing.T) {
	home, dirA, dirB := t.TempDir(), t.TempDir(), t.TempDir()
	var added []string
	run := func(dirs ...string) Result {
		t.Helper()
		added = nil
		res, err := Run(context.Background(), ClientCodex, Options{
			BinaryPath: "/bin/modalbox", HomeDir: home, AllowDirs: dirs,
			LookPath: func(string) (string, error) { return "codex", nil },
			CommandRunner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 2 && args[1] == "add" {
					added = append([]string(nil), args...)
				}
				return nil, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res[len(res)-1]
	}
	tail := func() string { return strings.Join(added[3:], " ") }

	run(dirA)
	if want := "-- /bin/modalbox mcp --allow-dir " + dirA; tail() != want {
		t.Errorf("added %q, want %q", tail(), want)
	}

	// Write an existing entry with a different command and --allow-dir dirA.
	codexCfg := filepath.Join(home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(codexCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := toml.Marshal(map[string]any{
		"mcp_servers": map[string]any{
			"modalbox": map[string]any{
				"command": "/old/modalbox",
				"args":    []string{"mcp", "--allow-dir", dirA},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexCfg, data, 0o600); err != nil {
		t.Fatal(err)
	}

	// Re-running without --allow-dir preserves dirA.
	if r := run(); tail() != "-- /bin/modalbox mcp --allow-dir "+dirA || !strings.HasPrefix(r.Note, "kept --allow-dir "+dirA) {
		t.Errorf("kept: added %q, note %q", tail(), r.Note)
	}

	// Re-running with --allow-dir dirB replaces dirA.
	if r := run(dirB); tail() != "-- /bin/modalbox mcp --allow-dir "+dirB || r.Note != "" {
		t.Errorf("replaced: added %q, note %q", tail(), r.Note)
	}
}
