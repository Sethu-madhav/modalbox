package setup

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// around is in the documents below on both sides of what is edited. The string
// has lines that look like the entry.
const around = `# s3cret note
zebra   =  1   # kept
apple = """
[mcp_servers.modalbox]
command = "not this"
"""

`

func codexFile(t *testing.T, text string) (file string, run func(Options) ([]Result, error)) {
	t.Helper()
	home := t.TempDir()
	file = filepath.Join(home, "config.toml")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file, func(opts Options) ([]Result, error) {
		opts.BinaryPath, opts.ConfigPath, opts.HomeDir = "/new/modalbox", file, home
		return Run(context.Background(), ClientCodex, opts)
	}
}

func readFile(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const (
	newCommand = `command = '/new/modalbox'`
	newArgs    = `args = ['mcp']`
)

func TestCodexSetupChangesOnlyTheEntry(t *testing.T) {
	for name, tc := range map[string]struct {
		before, installed, removed string
	}{
		"no file content": {"", "[mcp_servers.modalbox]\n" + newCommand + "\n" + newArgs + "\n", ""},
		"no entry": {
			around + "[mcp_servers.other] # o\nb = 1\na = 2\n",
			around + "[mcp_servers.other] # o\nb = 1\na = 2\n\n[mcp_servers.modalbox]\n" + newCommand + "\n" + newArgs + "\n",
			around + "[mcp_servers.other] # o\nb = 1\na = 2\n\n",
		},
		"no entry, ends in a blank line": {"a = 1\n\n", "a = 1\n\n[mcp_servers.modalbox]\n" + newCommand + "\n" + newArgs + "\n", "a = 1\n\n"},
		"no entry, no final newline":     {"a = 1", "a = 1\n\n[mcp_servers.modalbox]\n" + newCommand + "\n" + newArgs, "a = 1\n\n"},
		"no entry, CRLF":                 {"a = 1\r\n", "a = 1\r\n\r\n[mcp_servers.modalbox]\r\n" + newCommand + "\r\n" + newArgs + "\r\n", "a = 1\r\n\r\n"},
		"no entry, dotted servers": {
			"mcp_servers.other.command = \"o\"\n",
			"mcp_servers.other.command = \"o\"\n\n[mcp_servers.modalbox]\n" + newCommand + "\n" + newArgs + "\n",
			"mcp_servers.other.command = \"o\"\n\n",
		},
		"own table": {
			around + "# above\n[mcp_servers.modalbox] # head\n  # in\n  command   =  \"modalbox\"   # why\n\nargs = [\"mcp\"] # args\n# below\n\n[z]\nb = 1\na = 2",
			around + "# above\n[mcp_servers.modalbox] # head\n  # in\n  command   =  '/new/modalbox'   # why\n\nargs = [\"mcp\"] # args\n# below\n\n[z]\nb = 1\na = 2",
			around + "# above\n# below\n\n[z]\nb = 1\na = 2",
		},
		"CRLF, no final newline": {
			"a = 1\r\n[mcp_servers.modalbox]\r\ncommand = \"modalbox\"",
			"a = 1\r\n[mcp_servers.modalbox]\r\n" + newArgs + "\r\ncommand = '/new/modalbox'",
			"a = 1\r\n",
		},
		"only a header, no final newline": {"[mcp_servers.modalbox]", "[mcp_servers.modalbox]\n" + newCommand + "\n" + newArgs, ""},
		"sub-tables, apart": {
			"[mcp_servers.modalbox.env] # e\nTOKEN = \"s3cret\" # t\n# note\n[other]\nx = 1\n[mcp_servers.modalbox]\ncommand = \"modalbox\"\nargs = [\n  \"mcp\",\n]\n[[mcp_servers.modalbox.list]]\ny = 2\n[last]\n",
			"[mcp_servers.modalbox.env] # e\nTOKEN = \"s3cret\" # t\n# note\n[other]\nx = 1\n[mcp_servers.modalbox]\ncommand = '/new/modalbox'\nargs = [\n  \"mcp\",\n]\n[[mcp_servers.modalbox.list]]\ny = 2\n[last]\n",
			"# note\n[other]\nx = 1\n[last]\n",
		},
		"only a sub-table": {
			"a = 1\n[mcp_servers.modalbox.env]\nTOKEN = \"s3cret\"\n",
			"a = 1\n[mcp_servers.modalbox]\n" + newCommand + "\n" + newArgs + "\n\n[mcp_servers.modalbox.env]\nTOKEN = \"s3cret\"\n",
			"a = 1\n",
		},
		"dotted keys": {
			"mcp_servers.modalbox.env.TOKEN = \"s3cret\"\nmcp_servers . \"modalbox\" . command = \"modalbox\" # c\nmcp_servers.other.command = \"o\"\n",
			"mcp_servers.modalbox.env.TOKEN = \"s3cret\"\nmcp_servers . \"modalbox\" . command = '/new/modalbox' # c\nmcp_servers . \"modalbox\" . " + newArgs + "\nmcp_servers.other.command = \"o\"\n",
			"mcp_servers.other.command = \"o\"\n",
		},
		"dotted keys in mcp_servers": {
			"[mcp_servers]\nmodalbox.args = [\"mcp\"]\nmodalbox.command = \"modalbox\"\nother.command = \"o\"\n",
			"[mcp_servers]\nmodalbox.args = [\"mcp\"]\nmodalbox.command = '/new/modalbox'\nother.command = \"o\"\n",
			"[mcp_servers]\nother.command = \"o\"\n",
		},
		"inline table": {
			"[mcp_servers] # s\nmodalbox = { command = \"modalbox\", env = { TOKEN = \"}s3cret#\" } } # m\n",
			"[mcp_servers] # s\nmodalbox = { " + newArgs + ", command = '/new/modalbox', env = { TOKEN = \"}s3cret#\" } } # m\n",
			"[mcp_servers] # s\n",
		},
		"empty inline table": {
			"[mcp_servers]\nmodalbox = {}\nother = {}\n",
			"[mcp_servers]\nmodalbox = { " + newCommand + ", " + newArgs + " }\nother = {}\n",
			"[mcp_servers]\nother = {}\n",
		},
		"quoted keys": {
			"[ 'mcp_servers' . \"modal\\u0062ox\" ]\n\"command\" = 'modalbox'\n'args' = ['mcp']\n[mcp_servers.\"modalbox.env\"]\na = 1\n",
			"[ 'mcp_servers' . \"modal\\u0062ox\" ]\n\"command\" = '/new/modalbox'\n'args' = ['mcp']\n[mcp_servers.\"modalbox.env\"]\na = 1\n",
			"[mcp_servers.\"modalbox.env\"]\na = 1\n",
		},
		"strings with quotes and brackets": {
			"[mcp_servers.modalbox]\nnote = \"\"\"]\n[x] \\\"\"\" \"\"\"\"\" # n\nraw = '''\n[mcp_servers.other]''''\ncommand = \"\"\"modalbox\"\"\"\nargs = [\"mcp\", \"a]#\\\"\"]\n[x]\n",
			"[mcp_servers.modalbox]\nnote = \"\"\"]\n[x] \\\"\"\" \"\"\"\"\" # n\nraw = '''\n[mcp_servers.other]''''\ncommand = '/new/modalbox'\nargs = [\"mcp\", \"a]#\\\"\"]\n[x]\n",
			"[x]\n",
		},
		"same name elsewhere": {
			"[x.mcp_servers.modalbox]\ncommand = \"a\"\n[[l]]\n[l.mcp_servers.modalbox]\nb = 1\n[mcp_servers.modalbox]\ncommand = \"modalbox\"\nargs = [\"mcp\"]\n",
			"[x.mcp_servers.modalbox]\ncommand = \"a\"\n[[l]]\n[l.mcp_servers.modalbox]\nb = 1\n[mcp_servers.modalbox]\ncommand = '/new/modalbox'\nargs = [\"mcp\"]\n",
			"[x.mcp_servers.modalbox]\ncommand = \"a\"\n[[l]]\n[l.mcp_servers.modalbox]\nb = 1\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			file, run := codexFile(t, tc.before)
			for _, step := range []struct {
				what string
				opts Options
				want string
			}{
				{"dry run", Options{DryRun: true}, tc.before},
				{"install", Options{}, tc.installed},
				{"install again", Options{}, tc.installed},
				{"uninstall dry run", Options{Uninstall: true, DryRun: true}, tc.installed},
				{"uninstall", Options{Uninstall: true}, tc.removed},
			} {
				if _, err := run(step.opts); err != nil {
					t.Fatalf("%s: %v", step.what, err)
				}
				if got := readFile(t, file); got != step.want {
					t.Fatalf("%s:\n%q, want\n%q", step.what, got, step.want)
				}
			}
		})
	}
}

// Another install and uninstall does not add blank lines each time.
func TestCodexSetupDoesNotGrowTheFile(t *testing.T) {
	file, run := codexFile(t, "a = 1\n")
	for range 3 {
		for _, uninstall := range []bool{false, true} {
			if _, err := run(Options{Uninstall: uninstall}); err != nil {
				t.Fatal(err)
			}
		}
		if got := readFile(t, file); got != "a = 1\n\n" {
			t.Fatalf("got %q", got)
		}
	}
}

func TestCodexSetupRefusesWhatItCannotEdit(t *testing.T) {
	const add = "in mcp_servers, set modalbox = { " + newCommand + ", args = ['mcp', '--allow-dir', "
	const set = "in the modalbox entry of mcp_servers, set " + newCommand + " and args = ['mcp', '--allow-dir', "
	const remove = "remove the modalbox entry from mcp_servers"
	for name, tc := range map[string]struct {
		text      string
		install   string // expected in the error; empty if it works
		uninstall string
	}{
		"no entry, inline servers":   {"mcp_servers = { other = { env = { A = \"s3cret\" } } }\n", add, ""},
		"entry in inline servers":    {"mcp_servers = { modalbox = { command = \"modalbox\", args = [\"mcp\"], env = { A = \"s3cret\" } } }\n", "", remove},
		"dotted in inline servers":   {"mcp_servers = { modalbox.command = \"modalbox\", modalbox.env.A = \"s3cret\" }\n", set, remove},
		"only a dotted sub-table":    {"[mcp_servers]\nmodalbox.env.A = \"s3cret\"\n", set, ""},
		"not a table":                {"[mcp_servers]\nmodalbox = \"s3cret\"\n", add, ""},
		"array of tables":            {"[[mcp_servers.modalbox]]\nenv = { A = \"s3cret\" }\n", add, ""},
		"comment in args":            {"[mcp_servers.modalbox]\ncommand = \"modalbox\"\nargs = [\n \"mcp\", # why\n \"s3cret\" ]\n", set, ""},
		"command written as table":   {"[mcp_servers.modalbox.command]\nA = \"s3cret\"\n", set, ""},
		"NaN is not equal to itself": {"x = nan\n[mcp_servers.modalbox]\ncommand = \"modalbox\"\nenv = { A = \"s3cret\" }\n", set, remove},
	} {
		for _, uninstall := range []bool{false, true} {
			want := tc.install
			if uninstall {
				want = tc.uninstall
			}
			for _, dryRun := range []bool{true, false} {
				file, run := codexFile(t, tc.text)
				opts := Options{Uninstall: uninstall, DryRun: dryRun}
				if !uninstall {
					opts.AllowDirs = []string{filepath.Dir(file)}
					opts.Warn = func(_ ClientName, w string) {
						if tc.install != "" {
							t.Errorf("%s: warned about a change that is not made: %s", name, w)
						}
					}
				}
				_, err := run(opts)
				if want == "" {
					if err != nil {
						t.Errorf("%s (uninstall %v): %v", name, uninstall, err)
					}
					continue
				}
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), file) || strings.Contains(err.Error(), secret) {
					t.Errorf("%s (uninstall %v): error %v, want %q", name, uninstall, err, want)
				} else if name == "comment in args" && !strings.Contains(err.Error(), "keep your other arguments (1)") {
					t.Errorf("%s: %v", name, err)
				}
				if got := readFile(t, file); got != tc.text {
					t.Errorf("%s: the file changed: %q", name, got)
				}
				if _, err := os.Stat(filepath.Join(filepath.Dir(file), ".ssh")); err == nil {
					t.Errorf("%s: the SSH config was written", name)
				}
			}
		}
	}
}

func TestSetupWritesThroughSymlinksPrivately(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symlinks and Unix modes")
	}
	for client, text := range map[ClientName]string{
		ClientClaudeDesktop: "{}", ClientClaudeCode: "{}", ClientCursor: "{}", ClientCodex: "a = 1\n",
	} {
		home := t.TempDir()
		file, link := filepath.Join(home, "dotfiles", "real"), filepath.Join(home, "config")
		run := func(uninstall bool) error {
			_, err := Run(context.Background(), client, Options{BinaryPath: "/new/modalbox", ConfigPath: link, HomeDir: home, Uninstall: uninstall})
			return err
		}
		// The file it points to becomes private, since it can hold secrets.
		if err := os.Symlink(filepath.Join("dotfiles", "real"), link); err != nil {
			t.Fatal(err)
		}
		if err := run(false); err == nil || !strings.Contains(err.Error(), "symlink to a file that does not exist") {
			t.Errorf("%s: dangling link: %v", client, err)
		}
		if err := os.Mkdir(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, uninstall := range []bool{false, true} {
			if err := os.Chmod(file, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := run(uninstall); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(readFile(t, file), "/new/modalbox"); got == uninstall {
				t.Errorf("%s (uninstall %v): %s", client, uninstall, readFile(t, file))
			}
			if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v, %v", client, fi.Mode(), err)
			}
			if to, err := os.Readlink(link); err != nil || to != filepath.Join("dotfiles", "real") {
				t.Errorf("%s: link %q, %v", client, to, err)
			}
		}
		// So is a new file.
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := run(false); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode() != 0o600 {
			t.Errorf("%s: new file %v, %v", client, fi.Mode(), err)
		}
	}
}
