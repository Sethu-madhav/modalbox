package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

const secret = "s3cret"

// Setup updates its own part of an entry and keeps the rest, and never prints
// what the rest contains.
func TestSetupKeepsWhatTheUserAdded(t *testing.T) {
	const jsonConfig = `{"theme":"dark","mcpServers":{"other":{"command":"o"},"modalbox":{
		"command":"/old/modalbox","args":["--debug=s3cret","mcp","--allow-dir=/old","--token","s3cret"],
		"env":{"MODAL_TOKEN":"s3cret"},"timeout":90071992547409931,"nested":{"a":[1,"<b>"]}}}}`
	const tomlConfig = `theme = "dark"
[mcp_servers.other]
command = "o"
[mcp_servers.modalbox]
command = "/old/modalbox"
args = ["--debug=s3cret", "mcp", "--allow-dir=/old", "--token", "s3cret"]
timeout = 90071992547409931
[mcp_servers.modalbox.env]
MODAL_TOKEN = "s3cret"
[mcp_servers.modalbox.nested]
a = [1, "<b>"]
`
	for client, text := range map[ClientName]string{
		ClientClaudeDesktop: jsonConfig, ClientClaudeCode: jsonConfig, ClientCursor: jsonConfig, ClientCodex: tomlConfig,
	} {
		t.Run(string(client), func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, "config")
			if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			run := func(opts Options) {
				t.Helper()
				opts.BinaryPath, opts.ConfigPath, opts.HomeDir = "/new/modalbox", file, home
				res, err := Run(context.Background(), client, opts)
				if err != nil {
					t.Fatal(err)
				}
				if s := fmt.Sprintf("%+v", res); strings.Contains(s, secret) {
					t.Errorf("a value is printed: %s", s)
				}
			}
			entry := func() map[string]any {
				t.Helper()
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var doc map[string]any
				key := "mcpServers"
				if client == ClientCodex {
					key = "mcp_servers"
					err = toml.Unmarshal(data, &doc)
				} else {
					dec := json.NewDecoder(strings.NewReader(string(data)))
					dec.UseNumber()
					err = dec.Decode(&doc)
				}
				if err != nil || doc["theme"] != "dark" {
					t.Fatalf("%s: %v", data, err)
				}
				e, _ := doc[key].(map[string]any)["modalbox"].(map[string]any)
				return e
			}
			expect := func(args ...any) {
				t.Helper()
				e := entry()
				if e["command"] != "/new/modalbox" || !reflect.DeepEqual(e["args"], args) {
					t.Errorf("command %v, args %v; want args %v", e["command"], e["args"], args)
				}
				if !reflect.DeepEqual(e["env"], map[string]any{"MODAL_TOKEN": secret}) || fmt.Sprint(e["timeout"]) != "90071992547409931" || fmt.Sprint(e["nested"]) != "map[a:[1 <b>]]" {
					t.Errorf("settings were lost: %v", e)
				}
			}

			run(Options{DryRun: true})
			if data, _ := os.ReadFile(file); string(data) != text {
				t.Errorf("a dry run changed the file: %s", data)
			}
			run(Options{})
			expect("--debug="+secret, "mcp", "--allow-dir", "/old", "--token", secret)
			run(Options{AllowDirs: []string{home}})
			expect("--debug="+secret, "mcp", "--allow-dir", home, "--token", secret)
			run(Options{Uninstall: true})
			if e := entry(); e != nil {
				t.Errorf("after uninstall: %v", e)
			}
		})
	}
}

func TestSetupWarnsAboutWhatItCannotKeep(t *testing.T) {
	for name, tc := range map[string]struct {
		entry    string
		lost     string
		wantArgs []string
	}{
		"nothing":     {`{"command":"/old/modalbox","args":["mcp"]}`, "", []string{"mcp"}},
		"own wrapper": {`{"command":"op","args":["run","--token","s3cret","--","modalbox","mcp","--allow-dir","/d"]}`, lostOther, []string{"mcp", "--allow-dir", "/d"}},
		"own script":  {`{"command":"/s3cret/start.sh","args":["mcp"]}`, lostName, []string{"mcp"}},
		"bad args":    {`{"command":"modalbox","args":"mcp s3cret"}`, lostArgs, []string{"mcp"}},
		"not a table": {`"s3cret"`, lostUnread, []string{"mcp"}},
	} {
		home := t.TempDir()
		file := filepath.Join(home, "mcp.json")
		text := `{"mcpServers":{"modalbox":` + tc.entry + `}}`
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, dryRun := range []bool{true, false} {
			var warned []string
			res, err := Run(context.Background(), ClientClaudeDesktop, Options{BinaryPath: "/new/modalbox", ConfigPath: file, HomeDir: home, DryRun: dryRun, Warn: func(_ ClientName, w string) {
				if data, _ := os.ReadFile(file); string(data) != text {
					t.Errorf("%s: warned after the change", name)
				}
				warned = append(warned, w)
			}})
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(warned, "\n")
			if (tc.lost == "") != (got == "") || !strings.Contains(got, tc.lost) || strings.Contains(got+fmt.Sprintf("%+v", res), secret) {
				t.Errorf("%s (dry run %v): warned %q, want %q; %+v", name, dryRun, got, tc.lost, res)
			}
		}
		if got := registeredArgs(t, file); !reflect.DeepEqual(got, tc.wantArgs) {
			t.Errorf("%s: args %q, want %q", name, got, tc.wantArgs)
		}
	}
}

// `claude mcp add` takes a command and arguments, so the rest of an entry is
// lost when it is replaced.
func TestClaudeCLISaysWhatIsLost(t *testing.T) {
	home := t.TempDir()
	var calls, warned []string
	addErr := error(nil)
	run := func(dryRun bool) (Result, error) {
		calls, warned = nil, nil
		exists := true
		res, err := Run(context.Background(), ClientClaudeCode, Options{
			BinaryPath: "/new/modalbox", HomeDir: home, DryRun: dryRun,
			Warn:     func(_ ClientName, w string) { warned = append(warned, w); calls = append(calls, "warn") },
			LookPath: func(string) (string, error) { return "claude", nil },
			CommandRunner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				calls = append(calls, args[1])
				switch {
				case args[1] == "remove":
					exists = false
				case exists:
					return []byte("already exists"), errors.New("exit status 1")
				default:
					calls = append(calls, strings.Join(args[8:], " "))
					return []byte("args: " + strings.Join(args, " ")), addErr
				}
				return nil, nil
			},
		})
		if err != nil {
			return Result{}, err
		}
		return res[0], nil
	}
	write := func(entry string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"modalbox":`+entry+`}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(`{"type":"stdio","command":"/old/modalbox","args":["mcp","--token","s3cret"],"env":{"B":"s3cret","A":"s3cret"},"timeout":5,"headers":{}}`)
	for _, dryRun := range []bool{true, false} {
		res, err := run(dryRun)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(warned, "\n"); !strings.Contains(got, "loses env (A, B); timeout.") || strings.Contains(got+fmt.Sprintf("%+v", res), secret) {
			t.Errorf("dry run %v: warned %q, result %+v", dryRun, got, res)
		}
		want := "warn"
		if !dryRun {
			want = "add,warn,remove,add,/new/modalbox mcp --token s3cret"
		}
		if got := strings.Join(calls, ","); got != want {
			t.Errorf("dry run %v: calls %q, want %q", dryRun, got, want)
		}
	}
	addErr = errors.New("exit status 2")
	if _, err := run(false); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("error = %v", err)
	}
	addErr = nil

	// Nothing to change, so nothing is lost.
	write(`{"type":"stdio","command":"/new/modalbox","args":["mcp","--token","s3cret"],"env":{"A":"s3cret"}}`)
	if res, err := run(false); err != nil || len(calls) != 0 || !strings.HasPrefix(res.Detail, "already registered") || strings.Contains(res.Detail, secret) {
		t.Errorf("unchanged: %+v, %v, calls %q", res, err, calls)
	}
	// An entry the CLI knows of but that is not in the file.
	if err := os.Remove(filepath.Join(home, ".claude.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := run(false); err != nil || len(warned) != 1 || !strings.Contains(warned[0], lostUnread) {
		t.Errorf("unreadable: %v, warned %q", err, warned)
	}
}
