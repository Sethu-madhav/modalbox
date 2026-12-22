//go:build !windows

package image_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/image"
)

// initBox is a directory that stands in for the filesystem of a sandbox, and
// init.sh rewritten to work in it as the current user.
type initBox struct {
	dir, bash string
}

func newInitBox(t *testing.T) *initBox {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not found")
	}
	b := &initBox{dir: t.TempDir(), bash: bash}
	script := image.InitScript
	for _, p := range []string{"/etc/modalbox", "/etc/ssh/", "/etc/profile.d", "/run/", "/usr/local/lib/modalbox", "/var/lock/modalbox", `"/var/log"`, "/var/log/modalbox-", "/home/dev"} {
		quote := ""
		if strings.HasPrefix(p, `"`) {
			quote, p = `"`, strings.Trim(p, `"`)
		}
		script = strings.ReplaceAll(script, quote+p, quote+b.dir+p)
	}
	script = strings.Replace(script, `DEV_USER="dev"`, `DEV_USER="$(id -un)"`, 1)
	b.write(t, "init.sh", script)
	b.write(t, "etc/ssh/ssh_host_ed25519_key", "")
	b.write(t, "var/log/.keep", "")
	b.write(t, "bin/chown", "#!/bin/sh\n")
	b.write(t, "bin/sleep", "#!/bin/sh\n[ \"$1\" = infinity ] && set -- 600\nexec /bin/sleep \"$@\"\n")
	b.write(t, "bin/su", "#!/usr/bin/env bash\nwhile [ $# -gt 0 ]; do case \"$1\" in -c) cmd=\"$2\"; shift 2 ;; *) shift ;; esac; done\nexec /bin/bash -c \"$cmd\"\n")
	b.write(t, "bin/t3", "#!/bin/sh\nexec /bin/sleep 600\n")
	// Like a generated service script: the work is done by a child process.
	b.write(t, "usr/local/lib/modalbox/services/comfyui.sh", "#!/usr/bin/env bash\n/bin/sleep 600 &\necho $! > "+b.dir+"/service.pid\nwait\n")
	return b
}

func (b *initBox) write(t *testing.T, name, body string) {
	t.Helper()
	p := filepath.Join(b.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (b *initBox) command(env []string, args ...string) *exec.Cmd {
	cmd := exec.Command(b.bash, append([]string{filepath.Join(b.dir, "init.sh")}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "MODALBOX_") && !strings.HasPrefix(kv, "PATH=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+filepath.Join(b.dir, "bin")+":"+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

// boot runs init.sh as PID 1 would be, until stop is called.
func (b *initBox) boot(t *testing.T, env ...string) (stop func()) {
	t.Helper()
	return b.start(t, b.command(env))
}

// bootAs is boot for a persistent sandbox, whose command has an id.
func (b *initBox) bootAs(t *testing.T, id string) (stop func()) {
	t.Helper()
	return b.start(t, b.command(nil, "--box-id="+id))
}

func (b *initBox) start(t *testing.T, cmd *exec.Cmd) (stop func()) {
	t.Helper()
	_ = os.Remove(filepath.Join(b.dir, "service.pid"))
	_ = os.Remove(filepath.Join(b.dir, "run/modalbox/init.pid"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	}
	t.Cleanup(stop)
	b.eventually(t, "init.sh is up", func() bool {
		_, err := os.Stat(filepath.Join(b.dir, "run/modalbox/init.pid"))
		return err == nil
	})
	return stop
}

func (b *initBox) eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s\n%s", what, b.state())
		}
	}
}

// state is what helps to see why a service is not as expected.
func (b *initBox) state() string {
	var out strings.Builder
	for _, pattern := range []string{"run/modalbox/*.pid", "run/modalbox/*.conf", "etc/modalbox/config.env", "var/log/*.log"} {
		files, _ := filepath.Glob(filepath.Join(b.dir, pattern))
		for _, f := range files {
			data, _ := os.ReadFile(f)
			fmt.Fprintf(&out, "--- %s\n%s\n", filepath.Base(f), data)
			if strings.HasSuffix(f, ".pid") {
				ps, _ := exec.Command("ps", "-o", "pid,stat,etime,command", "-p", strings.TrimSpace(string(data))).CombinedOutput()
				fmt.Fprintf(&out, "%s\n", ps)
			}
		}
	}
	return out.String()
}

func (b *initBox) serviceRuns() bool {
	pid, err := os.ReadFile(filepath.Join(b.dir, "service.pid"))
	return err == nil && exec.Command("kill", "-0", strings.TrimSpace(string(pid))).Run() == nil
}

func (b *initBox) config(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(b.dir, "etc/modalbox/config.env"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// What a snapshot of a box with a service has on record.
const recordedService = "MODALBOX_AUTH_TOKEN='old'\nMODALBOX_SERVICES='comfyui'\nMODALBOX_PORT='3773'\nMODALBOX_RUNTIME='gvisor'\n"

func TestInitScriptEmptyServicesClearTheRecord(t *testing.T) {
	for _, none := range []string{"", ","} { // "," is what modalbox sends
		b := newInitBox(t)
		b.write(t, "etc/modalbox/config.env", recordedService)
		stop := b.boot(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_PORT=3773", "MODALBOX_SERVICES="+none)
		time.Sleep(300 * time.Millisecond)
		if b.serviceRuns() {
			t.Errorf("MODALBOX_SERVICES=%q: the recorded service was started", none)
		}
		if c := b.config(t); !strings.Contains(c, "MODALBOX_SERVICES='"+none+"'") || !strings.Contains(c, "'new'") {
			t.Errorf("MODALBOX_SERVICES=%q was not saved:\n%s", none, c)
		}
		stop()
		// A resumed sandbox gets no environment.
		stop = b.boot(t)
		time.Sleep(300 * time.Millisecond)
		if b.serviceRuns() {
			t.Errorf("MODALBOX_SERVICES=%q: the service came back after a resume", none)
		}
		stop()
	}
}

func TestInitScriptUnsetServicesKeepTheRecord(t *testing.T) {
	for name, env := range map[string][]string{
		"resumed":                      nil,
		"recreated":                    {"MODALBOX_AUTH_TOKEN=new", "MODALBOX_PORT=3773", "MODALBOX_SERVICES=comfyui"},
		"recreated, none known to CLI": {"MODALBOX_AUTH_TOKEN=new", "MODALBOX_PORT=3773"},
	} {
		b := newInitBox(t)
		b.write(t, "etc/modalbox/config.env", recordedService)
		stop := b.boot(t, env...)
		b.eventually(t, name+": the service runs", b.serviceRuns)
		if c := b.config(t); !strings.Contains(c, "MODALBOX_SERVICES='comfyui'") {
			t.Errorf("%s: record changed:\n%s", name, c)
		}
		// The documented way to restart a service must not stop it either.
		if out, err := b.command(nil, "--bootstrap").CombinedOutput(); err != nil {
			t.Fatalf("bootstrap: %v\n%s", err, out)
		}
		time.Sleep(300 * time.Millisecond)
		if !b.serviceRuns() {
			t.Errorf("%s: a bootstrap without MODALBOX_SERVICES stopped the service", name)
		}
		stop()
	}
}

// A persistent sandbox starts without an environment and gets it by bootstrap.
func TestInitScriptBootstrapStopsServicesNoLongerEnabled(t *testing.T) {
	b := newInitBox(t)
	b.write(t, "etc/modalbox/config.env", recordedService)
	b.boot(t)
	b.eventually(t, "the recorded service runs", b.serviceRuns)
	if out, err := b.command([]string{"MODALBOX_AUTH_TOKEN=new", "MODALBOX_PORT=3773", "MODALBOX_SERVICES="}, "--bootstrap").CombinedOutput(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, out)
	}
	b.eventually(t, "the service has stopped", func() bool { return !b.serviceRuns() })
	if c := b.config(t); !strings.Contains(c, "MODALBOX_SERVICES=''") {
		t.Errorf("not saved:\n%s", c)
	}
}
