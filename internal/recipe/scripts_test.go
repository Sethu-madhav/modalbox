package recipe

import (
	"bufio"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func needBash(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("generated scripts run in Linux boxes; needs bash")
	}
	b, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	return b
}

// localize rewrites the in-box paths of a generated script to dir.
func localize(script, dir string) string {
	return strings.ReplaceAll(script, "/home/dev", dir)
}

func parseOrFatal(t *testing.T, src string) *Recipe {
	t.Helper()
	r, err := Parse([]byte(src), "t.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return r
}

func TestSetupScriptRunsStepsInOrderAndStopsOnFailure(t *testing.T) {
	bash := needBash(t)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".modalbox-recipe"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := parseOrFatal(t, minimalRecipe+`
[setup]
commands = [
  "cd /tmp && echo first > /home/dev/first.txt",
  "pwd > /home/dev/second.txt",
  "echo \"it's\" | grep -q nomatch",
  "touch /home/dev/never.txt",
]
`)
	script := localize(r.SetupScript(), home)
	path := filepath.Join(home, "setup.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bash, path).CombinedOutput()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 1 {
		t.Fatalf("setup exit = %v, want status 1 from the failing pipeline\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(home, "second.txt")); strings.TrimSpace(string(b)) != home {
		t.Errorf("each step must start in the workdir; second step ran in %q", b)
	}
	if _, err := os.Stat(filepath.Join(home, "never.txt")); err == nil {
		t.Error("a step after the failure ran")
	}
	if _, err := os.Stat(filepath.Join(home, ".modalbox-recipe", "setup.done")); err == nil {
		t.Error("setup.done written after a failure")
	}
	log, _ := os.ReadFile(filepath.Join(home, ".modalbox-recipe", "setup.log"))
	for _, want := range []string{"==> [1/4] cd /tmp", "==> [3/4]", "setup step 3/4 failed with exit status 1"} {
		if !strings.Contains(string(log), want) || !strings.Contains(string(out), want) {
			t.Errorf("output and log must contain %q\nout:\n%s\nlog:\n%s", want, out, log)
		}
	}
}

func TestSetupScriptSuccessWritesDone(t *testing.T) {
	bash := needBash(t)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".modalbox-recipe"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := parseOrFatal(t, minimalRecipe+"[setup]\ncommands = [\"true\"]\n")
	path := filepath.Join(home, "setup.sh")
	if err := os.WriteFile(path, []byte(localize(r.SetupScript(), home)), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bash, path).CombinedOutput(); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".modalbox-recipe", "setup.done")); err != nil {
		t.Errorf("setup.done missing: %v", err)
	}
	if strings.Contains(r.SetupScript(), "install-service") {
		t.Error("recipe without a service must not install one")
	}
}

func TestSetupScriptInstallsServiceLast(t *testing.T) {
	r := parseOrFatal(t, fullRecipe)
	s := r.SetupScript()
	step := strings.Index(s, "echo two")
	install := strings.Index(s, "sudo -n /bin/bash '"+InstallServiceScriptPath()+"'")
	done := strings.Index(s, `touch "$dir/setup.done"`)
	if step < 0 || install < step || done < install {
		t.Fatalf("want steps, then service install, then setup.done:\n%s", s)
	}
	inst := r.InstallServiceScript()
	for _, want := range []string{"install -m 0755 -o root -g root '/home/dev/.modalbox-recipe/service.sh' '/usr/local/lib/modalbox/services/demo.sh'", "/usr/local/bin/modalbox-init --bootstrap"} {
		if !strings.Contains(inst, want) {
			t.Errorf("install script missing %q:\n%s", want, inst)
		}
	}
}

func TestServiceScriptForwardsSIGTERMToCompoundCommand(t *testing.T) {
	bash := needBash(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "term.txt")
	r := parseOrFatal(t, minimalRecipe+`
[box]
ports = [8000]
[service]
port = 8000
workdir = "/tmp"
command = "cd /tmp && trap 'echo stopped > `+marker+`; exit 0' TERM; echo ready; while :; do sleep 0.05; done"
`)
	path := filepath.Join(dir, "service.sh")
	if err := os.WriteFile(path, []byte(r.ServiceScript()), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, path)
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	ready := make(chan struct{})
	go func() {
		for sc.Scan() {
			if sc.Text() == "ready" {
				close(ready)
				break
			}
		}
		for sc.Scan() {
		}
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("service did not start")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("wrapper exit: %v (want the child's status 0)", err)
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("wrapper did not exit after SIGTERM")
	}
	if b, _ := os.ReadFile(marker); strings.TrimSpace(string(b)) != "stopped" {
		t.Errorf("child did not receive SIGTERM (marker %q)", b)
	}
}

func TestWriteFilesArgvWritesDecodedFiles(t *testing.T) {
	bash := needBash(t)
	r := parseOrFatal(t, fullRecipe)
	argv := r.WriteFilesArgv()
	if argv[0] != "/bin/bash" || argv[3] != BoxDir {
		t.Fatalf("argv = %q", argv[:4])
	}
	dir := filepath.Join(t.TempDir(), "box")
	argv[3] = dir
	if out, err := exec.Command(bash, argv[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("write files: %v\n%s", err, out)
	}
	for name, want := range map[string]string{
		"recipe.toml":        fullRecipe,
		"setup.sh":           r.SetupScript(),
		"service.sh":         r.ServiceScript(),
		"install-service.sh": r.InstallServiceScript(),
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Errorf("%s: err %v, content mismatch", name, err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(dir, "setup.sh")); fi == nil || fi.Mode().Perm()&0o100 == 0 {
		t.Error("setup.sh not executable")
	}
	// Recipes without a service write no service files.
	m := parseOrFatal(t, minimalRecipe)
	if a := m.WriteFilesArgv(); a[6] != "" || a[7] != "" {
		t.Errorf("service args = %q %q, want empty", a[6], a[7])
	}
	if _, err := base64.StdEncoding.DecodeString(argv[5]); err != nil {
		t.Error(err)
	}
}

func TestArgvHelpersRunAsDevInLoginShell(t *testing.T) {
	setup := SetupArgv()
	if setup[0] != "/bin/bash" || setup[5] != DefaultWorkdir || strings.Join(setup[6:], " ") != "/bin/bash -l "+SetupScriptPath() {
		t.Errorf("SetupArgv = %q", setup)
	}
	batch := LoginShellArgv("/work", "echo hi")
	if batch[5] != "/work" || strings.Join(batch[6:], "|") != "/bin/bash|-lc|echo hi" {
		t.Errorf("LoginShellArgv = %q", batch)
	}
	if strings.Join(InstallServiceArgv(), " ") != "/bin/bash "+InstallServiceScriptPath() {
		t.Errorf("InstallServiceArgv = %q", InstallServiceArgv())
	}
}
