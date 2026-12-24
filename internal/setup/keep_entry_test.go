package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const secret = "s3cret"

// Setup updates its own part of an entry and keeps the rest, and never prints
// what the rest contains.
func TestSetupKeepsWhatTheUserAdded(t *testing.T) {
	const jsonConfig = `{"theme":"dark","mcpServers":{"other":{"command":"o"},"modalbox":{
		"command":"/old/modalbox","args":["--debug=s3cret","mcp","--allow-dir=/old","--token","s3cret"],
		"env":{"MODAL_TOKEN":"s3cret"},"timeout":90071992547409931,"nested":{"a":[1,"<b>"]}}}}`
	for client, text := range map[ClientName]string{
		ClientClaudeDesktop: jsonConfig, ClientClaudeCode: jsonConfig, ClientCursor: jsonConfig,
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
				dec := json.NewDecoder(strings.NewReader(string(data)))
				dec.UseNumber()
				err = dec.Decode(&doc)
				if err != nil || doc["theme"] != "dark" {
					t.Fatalf("%s: %v", data, err)
				}
				e, _ := doc["mcpServers"].(map[string]any)["modalbox"].(map[string]any)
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

// `codex mcp add` overwrites [mcp_servers.modalbox] with command and args only,
// so custom fields are lost when replacing an entry and setup warns beforehand.
func TestCodexCLISaysWhatIsLost(t *testing.T) {
	home := t.TempDir()
	codexCfg := filepath.Join(home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(codexCfg), 0o755); err != nil {
		t.Fatal(err)
	}

	var calls, warned []string
	var addErr error
	existsErr := false
	run := func(dryRun bool) (Result, error) {
		calls, warned = nil, nil
		firstAdd := true
		res, err := Run(context.Background(), ClientCodex, Options{
			BinaryPath: "/new/modalbox", HomeDir: home, DryRun: dryRun,
			Warn:     func(_ ClientName, w string) { warned = append(warned, w); calls = append(calls, "warn") },
			LookPath: func(string) (string, error) { return "codex", nil },
			CommandRunner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				calls = append(calls, args[1])
				if args[1] == "remove" {
					return nil, nil
				}
				if existsErr && firstAdd {
					firstAdd = false
					return []byte("already exists"), errors.New("exit status 1")
				}
				calls = append(calls, strings.Join(args[4:], " "))
				return []byte("args: " + strings.Join(args, " ")), addErr
			},
		})
		if err != nil {
			return Result{}, err
		}
		return res[len(res)-1], nil
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(codexCfg, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Custom env, startup_timeout_sec, enabled_tools are reported without values;
	// empty tables/arrays are ignored; warning fires BEFORE `codex mcp add`.
	write(`[mcp_servers.modalbox]
command = "/old/modalbox"
args = ["mcp", "--token", "s3cret"]
startup_timeout_sec = 30
enabled_tools = ["run"]
headers = {}
disabled_tools = []

[mcp_servers.modalbox.env]
B = "s3cret"
A = "s3cret"
`)
	for _, dryRun := range []bool{true, false} {
		res, err := run(dryRun)
		if err != nil {
			t.Fatal(err)
		}
		gotWarn := strings.Join(warned, "\n")
		if !strings.Contains(gotWarn, "loses enabled_tools; env (A, B); startup_timeout_sec.") || strings.Contains(gotWarn+fmt.Sprintf("%+v", res), secret) {
			t.Errorf("dry run %v: warned %q, result %+v", dryRun, gotWarn, res)
		}
		want := "warn"
		if !dryRun {
			want = "warn,add,/new/modalbox mcp --token s3cret"
		}
		if got := strings.Join(calls, ","); got != want {
			t.Errorf("dry run %v: calls %q, want %q", dryRun, got, want)
		}
	}

	// Redact command error output when user kept extra args.
	addErr = errors.New("exit status 2")
	if _, err := run(false); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("error = %v", err)
	}
	addErr = nil

	// Identical command and args: skipped without calling `codex mcp add` or warning.
	write(`[mcp_servers.modalbox]
command = "/new/modalbox"
args = ["mcp", "--token", "s3cret"]
[mcp_servers.modalbox.env]
A = "s3cret"
`)
	if res, err := run(false); err != nil || len(calls) != 0 || !strings.HasPrefix(res.Detail, "already registered") || strings.Contains(res.Detail, secret) {
		t.Errorf("unchanged: %+v, %v, calls %q", res, err, calls)
	}

	// Non-stdio (url) entry is NOT treated as already registered, and warns url is lost.
	write(`[mcp_servers.modalbox]
command = "/new/modalbox"
args = ["mcp"]
url = "https://example.com/mcp"
`)
	if _, err := run(true); err != nil || len(warned) != 1 || !strings.Contains(warned[0], "loses url.") {
		t.Errorf("url entry: %v, warned %q", err, warned)
	}

	// Explicit type = "stdio" does not emit a spurious `loses type` warning when
	// replacing command/args (e.g. updating --allow-dir), whereas non-stdio type does.
	write(`[mcp_servers.modalbox]
type = "stdio"
command = "/old/modalbox"
args = ["mcp"]
`)
	if _, err := run(true); err != nil || len(warned) != 0 {
		t.Errorf("stdio type entry should not warn: err=%v, warned=%q", err, warned)
	}
	write(`[mcp_servers.modalbox]
type = "http"
command = "/new/modalbox"
args = ["mcp"]
`)
	if _, err := run(true); err != nil || len(warned) != 1 || !strings.Contains(warned[0], "loses type.") {
		t.Errorf("non-stdio type entry should warn: err=%v, warned=%q", err, warned)
	}

	// Unreadable/malformed config.toml warns lostUnread before invoking CLI.
	write("[[broken toml\n")
	if _, err := run(false); err != nil || len(warned) != 1 || !strings.Contains(warned[0], lostUnread) || strings.Join(calls, ",") != "warn,add,/new/modalbox mcp" {
		t.Errorf("malformed: %v, warned %q, calls %q", err, warned, calls)
	}

	// Missing config.toml when CLI reports "already exists" warns lostUnread, removes, retries add.
	if err := os.Remove(codexCfg); err != nil {
		t.Fatal(err)
	}
	existsErr = true
	if _, err := run(false); err != nil || len(warned) != 1 || !strings.Contains(warned[0], lostUnread) || strings.Join(calls, ",") != "add,warn,remove,add,/new/modalbox mcp" {
		t.Errorf("already-exists without file: %v, warned %q, calls %q", err, warned, calls)
	}
	existsErr = false

	// Snippet fallback never leaks secret arguments read from config.toml.
	write(`[mcp_servers.modalbox]
command = "/old/modalbox"
args = ["--debug=s3cret", "mcp", "--allow-dir=/old", "--token", "s3cret"]
`)
	res, err := Run(context.Background(), ClientCodex, Options{
		BinaryPath: "/new/modalbox",
		HomeDir:    home,
		LookPath:   func(string) (string, error) { return "", exec.ErrNotFound },
	})
	if err != nil {
		t.Fatalf("snippet fallback failed: %v", err)
	}
	if s := fmt.Sprintf("%+v", res); strings.Contains(s, secret) {
		t.Errorf("snippet fallback leaked secret: %s", s)
	}
	if !strings.Contains(res[1].Snippet, "/old") || !strings.Contains(res[1].Note, "3 other argument(s)") {
		t.Errorf("expected preserved allow-dir and note about other args, got %+v", res[1])
	}
}
