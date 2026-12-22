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
		ClientClaudeDesktop: "desktop.json", ClientClaudeCode: "claude.json", ClientCodex: "config.toml", ClientCursor: "mcp.json",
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
				if got := registeredArgs(t, file); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(r.MCPArgs, want) {
					t.Errorf("%s: registered %q, reported %q, want %q", step, got, r.MCPArgs, want)
				}
				if (note == "") != (r.Note == "") || !strings.Contains(r.Note, note) {
					t.Errorf("%s: note = %q, want %q", step, r.Note, note)
				}
			}

			r := run(true, false, dirA)
			if _, err := os.Stat(file); !os.IsNotExist(err) || !strings.Contains(r.Detail, `mcp --allow-dir "`) || len(r.MCPArgs) != 3 {
				t.Errorf("dry run: %+v, %v", r, err)
			}
			expect("no flag", run(false, false), "", "mcp")
			expect("two", run(false, false, dirA, dirB), "", "mcp", "--allow-dir", dirA, "--allow-dir", dirB)
			expect("dry run without the flag", run(true, false), "kept --allow-dir "+dirA, "mcp", "--allow-dir", dirA, "--allow-dir", dirB)
			expect("again without the flag", run(false, false), dirB+" is not a directory now", "mcp", "--allow-dir", dirA, "--allow-dir", dirB)
			expect("replaced", run(false, false, dirA), "", "mcp", "--allow-dir", dirA)
			if r := run(false, true); r.MCPArgs != nil {
				t.Errorf("uninstall: %+v", r)
			}
			expect("after uninstall", run(false, false), "", "mcp")
		})
	}
}

func TestAllowDirsOfUnreadableEntryAreMentioned(t *testing.T) {
	for client, text := range map[ClientName]string{
		ClientCursor: `{"mcpServers":{"modalbox":{"args":"mcp --allow-dir /x"}}}`,
		ClientCodex:  "[mcp_servers.modalbox]\nargs = \"mcp --allow-dir /x\"\n",
	} {
		home := t.TempDir()
		file := filepath.Join(home, "config")
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := Run(context.Background(), client, Options{ConfigPath: file, HomeDir: home})
		if err != nil || res[len(res)-1].Note != unreadNote {
			t.Errorf("%s: %+v, %v", client, res, err)
		}
	}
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
	// The CLI says there is an entry, but it is not where we look.
	if r := run(); tail() != "-- /bin/modalbox mcp" || r.Note != unreadNote {
		t.Errorf("unreadable: added %q, note %q", tail(), r.Note)
	}
	entry, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"modalbox": map[string]any{"type": "stdio", "command": "x", "args": []string{"mcp", "--allow-dir", dir}}}})
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), entry, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := run(); tail() != "-- /bin/modalbox mcp --allow-dir "+dir || !strings.HasPrefix(r.Note, "kept --allow-dir "+dir) {
		t.Errorf("kept: added %q, note %q", tail(), r.Note)
	}
}
