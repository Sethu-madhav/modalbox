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

var hostKeyTypes = []string{"ed25519", "rsa", "ecdsa"}

// initBox is a directory that stands in for the filesystem of a sandbox, and
// init.sh rewritten to work in it as the current user.
type initBox struct {
	dir, bash string
}

func newInitBox(t *testing.T) *initBox {
	t.Helper()
	return newInitBoxFrom(t, image.InitScript)
}

func newInitBoxFrom(t *testing.T, script string) *initBox {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not found")
	}
	b := &initBox{dir: t.TempDir(), bash: bash}
	for _, p := range []string{"/etc/modalbox", "/etc/ssh/", "/etc/profile.d", "/run/", "/usr/local/lib/modalbox", "/var/lock/modalbox", `"/var/log"`, "/var/log/modalbox-", "/home/dev"} {
		quote := ""
		if strings.HasPrefix(p, `"`) {
			quote, p = `"`, strings.Trim(p, `"`)
		}
		script = strings.ReplaceAll(script, quote+p, quote+b.dir+p)
	}
	script = strings.Replace(script, `DEV_USER="dev"`, `DEV_USER="$(id -un)"`, 1)
	b.write(t, "init.sh", script)
	for _, kind := range hostKeyTypes {
		b.write(t, "etc/ssh/ssh_host_"+kind+"_key", "baked "+kind)
	}
	b.write(t, "var/log/.keep", "")
	b.write(t, "bin/chown", "#!/bin/sh\n")
	b.write(t, "bin/sleep", "#!/bin/sh\n[ \"$1\" = infinity ] && set -- 600\nexec /bin/sleep \"$@\"\n")
	b.write(t, "bin/su", "#!/usr/bin/env bash\nwhile [ $# -gt 0 ]; do case \"$1\" in -c) cmd=\"$2\"; shift 2 ;; *) shift ;; esac; done\nexec /bin/bash -c \"$cmd\"\n")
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

func (b *initBox) bootstrap(t *testing.T, env ...string) {
	t.Helper()
	if out, err := b.command(env, "--bootstrap").CombinedOutput(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, out)
	}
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

// servicePID is the process that the service has started, once it has.
func (b *initBox) servicePID(t *testing.T) string {
	t.Helper()
	pid, err := os.ReadFile(filepath.Join(b.dir, "service.pid"))
	if err != nil {
		t.Fatal(err)
	}
	return string(pid)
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
const recordedService = "MODALBOX_AUTH_TOKEN='old'\nMODALBOX_SERVICES='comfyui'\nMODALBOX_PORT=''\nMODALBOX_RUNTIME='gvisor'\n"

// On a VM, /run is empty whenever the sandbox starts, so /var/lock, a link to
// /run/lock in the image, leads nowhere.
func TestInitScriptStartsWithAnEmptyRun(t *testing.T) {
	b := newInitBox(t)
	if err := os.MkdirAll(filepath.Join(b.dir, "var"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b.dir, "run/lock"), filepath.Join(b.dir, "var/lock")); err != nil {
		t.Fatal(err)
	}
	b.boot(t)
	b.bootstrap(t)
	if !b.exists("var/lock/modalbox") {
		t.Error("the lock directory of docker-lazy.sh is missing")
	}
}

func TestInitScriptEmptyServicesClearTheRecord(t *testing.T) {
	for _, none := range []string{"", ","} { // "," is what modalbox sends
		b := newInitBox(t)
		b.write(t, "etc/modalbox/config.env", recordedService)
		stop := b.boot(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES="+none)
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
		"recreated":                    {"MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=comfyui"},
		"recreated, none known to CLI": {"MODALBOX_AUTH_TOKEN=new"},
	} {
		b := newInitBox(t)
		b.write(t, "etc/modalbox/config.env", recordedService)
		stop := b.boot(t, env...)
		b.eventually(t, name+": the service runs", b.serviceRuns)
		if c := b.config(t); !strings.Contains(c, "MODALBOX_SERVICES='comfyui'") {
			t.Errorf("%s: record changed:\n%s", name, c)
		}
		// The documented way to restart a service must not stop it either, nor
		// may a bootstrap that changes nothing.
		pid := b.servicePID(t)
		for _, env := range [][]string{nil, {"MODALBOX_AUTH_TOKEN=other", "MODALBOX_SERVICES=comfyui"}} {
			b.bootstrap(t, env...)
			time.Sleep(300 * time.Millisecond)
			if !b.serviceRuns() || b.servicePID(t) != pid {
				t.Errorf("%s: a bootstrap with %q stopped or restarted the service", name, env)
			}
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
	b.bootstrap(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=")
	b.eventually(t, "the service has stopped", func() bool { return !b.serviceRuns() })
	if c := b.config(t); !strings.Contains(c, "MODALBOX_SERVICES=''") {
		t.Errorf("not saved:\n%s", c)
	}
}

// Until a cloned box gets its own configuration, it must not start what its
// source has on record.
func TestInitScriptCloneWaitsForItsOwnConfig(t *testing.T) {
	b := newInitBox(t)
	b.write(t, "etc/modalbox/config.env", recordedService+"MODALBOX_BOX_ID='source-id'\n")
	stop := b.bootAs(t, "clone-id")
	time.Sleep(300 * time.Millisecond)
	if b.serviceRuns() {
		t.Errorf("before the bootstrap the clone started its source's recorded service")
	}
	b.bootstrap(t, "MODALBOX_BOX_ID=clone-id", "MODALBOX_AUTH_TOKEN=clone", "MODALBOX_SERVICES=comfyui")
	b.eventually(t, "the service runs after bootstrap", b.serviceRuns)
	// A bootstrap by hand must not lose the id, or the box would wait for ever.
	b.bootstrap(t, "MODALBOX_SERVICES=comfyui")
	stop()

	// A resumed box gets no environment, but the same command.
	b.bootAs(t, "clone-id")
	b.eventually(t, "the service runs after resume", b.serviceRuns)
}

// The bootstrap can come at any time while PID 1 is still starting services.
func TestInitScriptBootstrapDuringStart(t *testing.T) {
	const noService = "MODALBOX_AUTH_TOKEN='old'\nMODALBOX_SERVICES=''\n"
	for i := range 8 {
		delay := time.Duration(i) * 7 * time.Millisecond

		b := newInitBox(t)
		b.write(t, "etc/modalbox/config.env", noService)
		stop := b.boot(t)
		time.Sleep(delay)
		b.bootstrap(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=comfyui")
		b.eventually(t, "the service from the bootstrap runs", b.serviceRuns)
		stop()

		b = newInitBox(t)
		b.write(t, "etc/modalbox/config.env", recordedService)
		stop = b.boot(t)
		time.Sleep(delay)
		b.bootstrap(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=,")
		pidFile := filepath.Join(b.dir, "run/modalbox/svc-comfyui.pid")
		b.eventually(t, "the recorded service has stopped", func() bool {
			_, err := os.Stat(pidFile)
			return os.IsNotExist(err) && !b.serviceRuns()
		})
		stop()
	}
}

// A service that is being stopped can start another process after its children
// were listed. Nothing would stop that one, and it would keep the port and GPU.
func TestInitScriptStopsWhatAServiceStartsMeanwhile(t *testing.T) {
	b := newInitBox(t)
	pgrep, err := exec.LookPath("pgrep")
	if err != nil {
		t.Skip("pgrep not found")
	}
	b.write(t, "etc/modalbox/config.env", recordedService)
	b.write(t, "usr/local/lib/modalbox/services/comfyui.sh", "#!/usr/bin/env bash\necho $$ > "+b.dir+"/service.pid\n"+
		"while [ ! -f "+b.dir+"/listed ]; do /bin/sleep 0.02; done\n/bin/sleep 600 &\necho $! > "+b.dir+"/service.pid\nwait\n")
	// Gives the service time to start its process once the list is made.
	b.write(t, "bin/pgrep", "#!/bin/sh\n"+pgrep+" \"$@\"\ntouch "+b.dir+"/listed\nexec /bin/sleep 0.5\n")
	b.boot(t)
	b.eventually(t, "the service runs", b.serviceRuns)
	b.bootstrap(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=,")
	b.eventually(t, "the service is being stopped", func() bool {
		_, err := os.Stat(filepath.Join(b.dir, "run/modalbox/svc-comfyui.pid"))
		return os.IsNotExist(err)
	})
	b.eventually(t, "the service and what it started have stopped", func() bool { return !b.serviceRuns() })
}

// A service that TERM does not end can start another process until it is killed.
func TestInitScriptStopsWhatAServiceStartsAfterTerm(t *testing.T) {
	b := newInitBox(t)
	b.write(t, "etc/modalbox/config.env", recordedService)
	b.write(t, "usr/local/lib/modalbox/services/comfyui.sh", "#!/usr/bin/env bash\n"+
		"trap '/bin/sleep 600 & echo $! > "+b.dir+"/service.pid; touch "+b.dir+"/late' TERM\n"+
		"echo $$ > "+b.dir+"/service.pid\nwhile :; do /bin/sleep 0.05; done\n")
	b.boot(t)
	b.eventually(t, "the service runs", b.serviceRuns)
	b.bootstrap(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=,")
	b.eventually(t, "the service has started another process", func() bool { return b.exists("late") })
	b.eventually(t, "the service and what it started have stopped", func() bool { return !b.serviceRuns() })
}

func TestInitScriptStopsServicesOnTerm(t *testing.T) {
	b := newInitBox(t)
	b.write(t, "etc/modalbox/config.env", recordedService)
	// Passes the signal on, as a generated service script does.
	b.write(t, "usr/local/lib/modalbox/services/comfyui.sh", "#!/usr/bin/env bash\n/bin/sleep 600 &\nchild=$!\ntrap 'kill $child' TERM\necho $child > "+b.dir+"/service.pid\nwait\n")
	cmd := b.command(nil)
	b.start(t, cmd)
	b.eventually(t, "the service runs", b.serviceRuns)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	b.waitExit(t, cmd)
	b.eventually(t, "the service has stopped", func() bool { return !b.serviceRuns() })
}

// waitExit waits for init.sh to end by itself, with status 0.
func (b *initBox) waitExit(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("init.sh ended with %v\n%s", err, b.state())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("init.sh did not end\n%s", b.state())
	}
}

// The id has to be saved even if nothing else comes with it, or the services of
// the box would never start.
func TestInitScriptBootstrapSavesTheBoxIDAlone(t *testing.T) {
	b := newInitBox(t)
	b.write(t, "etc/modalbox/config.env", recordedService+"MODALBOX_BOX_ID='source-id'\n")
	b.bootAs(t, "clone-id")
	b.bootstrap(t, "MODALBOX_BOX_ID=clone-id")
	b.eventually(t, "the service runs", b.serviceRuns)
	if c := b.config(t); !strings.Contains(c, "MODALBOX_BOX_ID='clone-id'") {
		t.Errorf("not saved:\n%s", c)
	}
}
