package image_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/image"
)

// extractShellFunc returns the source of `name() { ... }` from init.sh.
func extractShellFunc(t *testing.T, name string) string {
	t.Helper()
	start := strings.Index(image.InitScript, "\n"+name+"() {\n")
	if start < 0 {
		t.Fatalf("%s() not found in init.sh", name)
	}
	rest := image.InitScript[start+1:]
	end := strings.Index(rest, "\n}\n")
	if end < 0 {
		t.Fatalf("end of %s() not found", name)
	}
	return rest[:end+3]
}

func TestInitScriptStartsRecipeServicesFromServiceDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	dir := t.TempDir()
	svcDir := filepath.Join(dir, "services")
	runDir := filepath.Join(dir, "run")
	binDir := filepath.Join(dir, "bin")
	for _, d := range []string{svcDir, runDir, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A stand-in for `su -l -s /bin/bash -c CMD USER` that runs CMD as the
	// test user, so the test needs no root.
	fakeSu := "#!/usr/bin/env bash\nwhile [ $# -gt 0 ]; do case \"$1\" in -c) cmd=\"$2\"; shift 2 ;; *) shift ;; esac; done\nexec /bin/bash -c \"$cmd\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "su"), []byte(fakeSu), 0o755); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(dir, "started.txt")
	svcPids := filepath.Join(dir, "svc-pids.txt")
	svc := "#!/usr/bin/env bash\necho $$ >> " + svcPids + "\necho \"$(basename \"$0\")\" >> " + started + "\nexec sleep 30\n"
	for _, n := range []string{"comfyui", "other"} {
		if err := os.WriteFile(filepath.Join(svcDir, n+".sh"), []byte(svc), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A script whose name is not a valid service name must never run.
	if err := os.WriteFile(filepath.Join(svcDir, "Bad.sh"), []byte(svc), 0o755); err != nil {
		t.Fatal(err)
	}

	harness := strings.Join([]string{
		"set -euo pipefail",
		"SERVICE_DIR=" + svcDir,
		"RUN_DIR=" + runDir,
		"SERVICE_LOG_DIR=" + dir,
		"DEV_USER=$(id -un)",
		`start_t3_service() { echo t3 >> ` + started + `; }`,
		extractShellFunc(t, "shell_quote"),
		extractShellFunc(t, "service_enabled"),
		extractShellFunc(t, "pid_alive"),
		extractShellFunc(t, "start_recipe_service"),
		extractShellFunc(t, "start_enabled_services"),
		// Leading/trailing spaces, upper case, a missing script, an invalid name and t3.
		`MODALBOX_SERVICES=' ComfyUI ,missing,../x,Bad,t3'`,
		"start_enabled_services",
		"start_enabled_services", // already running: must not start a second copy
	}, "\n")
	cmd := exec.Command(bash, "-c", harness)
	cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("harness: %v\n%s", err, out)
	}
	pidFile := filepath.Join(runDir, "svc-comfyui.pid")
	t.Cleanup(func() {
		b, _ := os.ReadFile(svcPids)
		for _, pid := range strings.Fields(string(b)) {
			_ = exec.Command("kill", pid).Run()
		}
	})

	var got string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(started)
		got = string(b)
		if strings.Contains(got, "comfyui.sh") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	b, _ := os.ReadFile(started)
	got = string(b)
	if strings.Count(got, "comfyui.sh") != 1 {
		t.Errorf("comfyui started %d times, want once:\n%s", strings.Count(got, "comfyui.sh"), got)
	}
	if strings.Count(got, "t3") != 2 {
		t.Errorf("t3 must still go through start_t3_service:\n%s", got)
	}
	for _, unwanted := range []string{"other.sh", "Bad.sh"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("%s ran but is not enabled or not a valid name:\n%s", unwanted, got)
		}
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Errorf("pid file: %v", err)
	}
}

func TestInitScriptClearsStalePidFilesBeforeStartingServices(t *testing.T) {
	s := image.InitScript
	clear := strings.Index(s, `rm -f "${RUN_DIR}"/*.pid`)
	pid := strings.Index(s, `echo $$ >"${RUN_DIR}/init.pid"`)
	start := strings.LastIndex(s, "\nstart_enabled_services\n")
	boot := strings.Index(s, `if [ "$BOOTSTRAP_MODE" -eq 1 ]; then`)
	if clear < 0 || pid < 0 || start < 0 || boot < 0 {
		t.Fatal("init.sh markers not found")
	}
	if !(boot < clear && clear < pid && pid < start) {
		t.Fatalf("stale pid files must be cleared in entrypoint mode only, before init.pid is written and services start (bootstrap=%d clear=%d pid=%d start=%d)", boot, clear, pid, start)
	}
}
