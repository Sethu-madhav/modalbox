package core

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// awkwardArgv holds elements a naive join/re-split or an extra round of shell
// expansion would mangle.
var awkwardArgv = []string{
	"-n",
	"two words",
	`it's "quoted"`,
	"$HOME and ${PATH} and $(id -u) and `id`",
	"line one\nline two",
	"",
	"*",
	`back\slash`,
	"--",
}

func TestDevArgvShape(t *testing.T) {
	argv := append([]string{"printf", "%s\n"}, awkwardArgv...)
	got := DevArgv("/home/dev/workspace/my repo", argv)

	if len(got) != 6+len(argv) {
		t.Fatalf("len = %d, want %d: %q", len(got), 6+len(argv), got)
	}
	wantHead := []string{"/bin/bash", "-c", devExecOuterScript, "modalbox-exec", devExecInnerScript, "/home/dev/workspace/my repo"}
	if !reflect.DeepEqual(got[:6], wantHead) {
		t.Fatalf("head = %q, want %q", got[:6], wantHead)
	}
	if !reflect.DeepEqual(got[6:], argv) {
		t.Fatalf("argv tail = %q, want exactly %q", got[6:], argv)
	}

	// The caller's slice must not be aliased or modified.
	argv[0] = "changed"
	if got[6] != "printf" {
		t.Fatal("DevArgv result aliases the input slice")
	}

	// An empty argv still yields a well-formed wrapper.
	if empty := DevArgv(WorkspaceDir, nil); len(empty) != 6 || empty[5] != WorkspaceDir {
		t.Fatalf("DevArgv(nil) = %q", empty)
	}
}

func TestDevArgvScripts(t *testing.T) {
	for _, want := range []string{
		`exec sudo -E -u dev -H -- /bin/bash -c "$inner" modalbox-exec "$@"`,
		`exec su -s /bin/bash -c "$inner" -- dev modalbox-exec "$@"`,
		`exec /bin/bash -c "$inner" modalbox-exec "$@"`,
		`if [ "$(id -u)" = "0" ] && id -u dev >/dev/null 2>&1; then`,
	} {
		if !strings.Contains(devExecOuterScript, want) {
			t.Errorf("outer script missing %q", want)
		}
	}
	for _, want := range []string{
		`export PATH="/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:`,
		`. /home/dev/.modalbox_env`,
		`cd -- "$1" || { echo "modalbox: cannot change directory to $1" >&2; exit 127; }`,
		`exec "$@"`,
	} {
		if !strings.Contains(devExecInnerScript, want) {
			t.Errorf("inner script missing %q", want)
		}
	}
}

// runInner runs only the inner script locally (never the outer one, so no
// sudo/su) the way the outer script would: bash -c <inner> <label> <workdir> argv....
func runInner(t *testing.T, workdir string, argv ...string) (stdout, stderr string, code int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("wrapper scripts need a POSIX /bin/bash")
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("/bin/bash not available")
	}
	full := DevArgv(workdir, argv)
	// full[4] is the inner script; full[5:] is workdir followed by argv.
	cmd := exec.Command("/bin/bash", append([]string{"-c", full[4], devExecLabel}, full[5:]...)...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
	default:
		t.Fatalf("run inner script: %v", err)
	}
	return out.String(), errOut.String(), code
}

func TestDevInnerScriptPassesArgvIntact(t *testing.T) {
	dir := t.TempDir()
	// Print each argument NUL-terminated, plus the working directory.
	script := `pwd; for a in "$@"; do printf '%s\0' "$a"; done`
	argv := append([]string{"/bin/bash", "-c", script, "probe"}, awkwardArgv...)
	stdout, stderr, code := runInner(t, dir, argv...)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	cwd, rest, ok := strings.Cut(stdout, "\n")
	if !ok {
		t.Fatalf("stdout = %q", stdout)
	}
	wantDir, _ := filepath.EvalSymlinks(dir)
	if gotDir, _ := filepath.EvalSymlinks(cwd); gotDir != wantDir {
		t.Fatalf("cwd = %q, want %q", cwd, dir)
	}
	got := strings.Split(strings.TrimSuffix(rest, "\x00"), "\x00")
	if !reflect.DeepEqual(got, awkwardArgv) {
		t.Fatalf("args seen by command = %q, want %q", got, awkwardArgv)
	}
}

func TestDevInnerScriptExitCodePropagates(t *testing.T) {
	for _, want := range []int{0, 1, 3, 42} {
		_, stderr, code := runInner(t, t.TempDir(), "/bin/bash", "-c", fmt.Sprintf("echo err >&2; exit %d", want))
		if code != want {
			t.Fatalf("exit = %d, want %d (stderr %q)", code, want, stderr)
		}
		if stderr != "err\n" {
			t.Fatalf("stderr = %q, want the command's own stderr", stderr)
		}
	}
}

func TestDevInnerScriptMissingWorkdir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does not exist")
	marker := filepath.Join(t.TempDir(), "ran")
	stdout, stderr, code := runInner(t, missing, "/bin/bash", "-c", `touch "$1"`, "probe", marker)
	if code != 127 {
		t.Fatalf("exit = %d, want 127", code)
	}
	if want := "modalbox: cannot change directory to " + missing; !strings.Contains(stderr, want) {
		t.Fatalf("stderr = %q, want it to contain %q", stderr, want)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want empty", stdout)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("command ran despite missing workdir (stat err %v)", err)
	}
}
