//go:build !windows

package image_test

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// init.sh is part of every snapshot, so the one in a box can be older than the
// modalbox that starts it, and its filesystem older than its init.sh.

// The init.sh of v0.2.0, the last one with T3 and the auth proxy. Do not edit it.
//
//go:embed testdata/init-v0.2.0.sh
var initV020 string

// What a box with T3 from v0.2.0 has on record.
const recordedT3 = "# Persisted modalbox sandbox configuration (managed by modalbox-init)\n" +
	"MODALBOX_AUTH_TOKEN='old'\nMODALBOX_SERVICES='t3'\nMODALBOX_PORT='3773'\nMODALBOX_RUNTIME='gvisor'\nMODALBOX_BOX_ID='old-id'\n"

// newV020Box has the old script. Its node and t3 do not listen on a port; each
// adds a line to started when it runs.
func newV020Box(t *testing.T) *initBox {
	t.Helper()
	b := newInitBoxFrom(t, initV020)
	b.write(t, "bin/node", "#!/usr/bin/env bash\necho \"node port=$MODALBOX_PORT token=$MODALBOX_AUTH_TOKEN\" >> "+b.dir+"/started\nexec /bin/sleep 600\n")
	b.write(t, "bin/t3", "#!/usr/bin/env bash\necho \"t3 $*\" >> "+b.dir+"/started\nexec /bin/sleep 600\n")
	return b
}

func (b *initBox) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(b.dir, name))
	return string(data)
}

func (b *initBox) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(b.dir, name))
	return err == nil
}

func TestOldInitScriptWithoutAPort(t *testing.T) {
	b := newV020Box(t)
	b.write(t, "etc/modalbox/config.env", recordedService+"MODALBOX_BOX_ID='source-id'\n")
	b.bootAs(t, "clone-id")
	b.bootstrap(t, "MODALBOX_BOX_ID=clone-id", "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=comfyui")
	b.eventually(t, "the service runs", b.serviceRuns)
	b.bootstrap(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=,")
	b.eventually(t, "the service has stopped", func() bool { return !b.serviceRuns() })
	if got := b.read("started"); got != "" {
		t.Errorf("without the t3 service the old script started:\n%s", got)
	}
	if c := b.config(t); !strings.Contains(c, "'new'") || !strings.Contains(c, "MODALBOX_BOX_ID='clone-id'") {
		t.Errorf("not saved:\n%s", c)
	}
}

// A box on record as a T3 box still starts T3 if its filesystem has the old
// script, on the old port whether or not modalbox names it, and stops it when
// modalbox says that there are no services.
func TestOldInitScriptWithALegacyT3Row(t *testing.T) {
	for name, env := range map[string][]string{
		"port 3773": {"MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=t3", "MODALBOX_PORT=3773"},
		"no port":   {"MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=t3"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newV020Box(t)
			b.boot(t, env...)
			b.eventually(t, "T3 and its proxy run", func() bool { return strings.Count(b.read("started"), "\n") == 2 })
			b.bootstrap(t, env...)
			time.Sleep(300 * time.Millisecond)
			got := b.read("started")
			if strings.Count(got, "\n") != 2 || !strings.Contains(got, "node port=3773 token=new") || !strings.Contains(got, "--port 3774") {
				t.Errorf("started:\n%s", got)
			}
			b.bootstrap(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_SERVICES=,")
			b.eventually(t, "T3 and its proxy have stopped", func() bool {
				return !b.exists("run/modalbox/t3.pid") && !b.exists("run/modalbox/service-proxy.pid")
			})
		})
	}
}

// The new script starts on a filesystem that v0.2.0 has used: T3 on record, host
// keys from its image, and what the auth proxy left in /run.
func TestInitScriptOnAFilesystemFromV020(t *testing.T) {
	for name, tc := range map[string]struct {
		services string
		recipe   bool
	}{
		"t3":         {services: "t3"},
		"t3, recipe": {services: "t3,comfyui", recipe: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newInitBox(t)
			record := strings.Replace(recordedT3, "='t3'", "='"+tc.services+"'", 1)
			b.write(t, "etc/modalbox/config.env", record)
			b.write(t, "bin/ssh-keygen", "#!/bin/sh\necho \"$*\" >> "+b.dir+"/keygen.log\nexit 1\n")
			for _, tool := range []string{"node", "t3"} {
				b.write(t, "bin/"+tool, "#!/bin/sh\necho "+tool+" >> "+b.dir+"/started\n")
			}

			// After a snapshot, the pid of the proxy can be that of any process.
			other := exec.Command("/bin/sleep", "600")
			if err := other.Start(); err != nil {
				t.Fatal(err)
			}
			otherEnded := make(chan struct{})
			go func() { _ = other.Wait(); close(otherEnded) }()
			t.Cleanup(func() { _ = other.Process.Kill(); <-otherEnded })
			pid := strconv.Itoa(other.Process.Pid) + "\n"
			for name, body := range map[string]string{
				"service-proxy.pid": pid, "t3.pid": pid, "svc-comfyui.pid": pid,
				"service-proxy.conf": "3773 old\n", "t3.conf": "3774\n", "auth-proxy.js": "// old\n",
			} {
				b.write(t, "run/modalbox/"+name, body)
			}

			cmd := b.command(nil, "--box-id=old-id")
			var out lockedBuffer
			cmd.Stdout, cmd.Stderr = &out, &out
			b.start(t, cmd)
			if tc.recipe {
				b.eventually(t, "the recipe's service runs", b.serviceRuns)
			}
			for range 3 { // a reload must not end or repeat anything either
				b.bootstrap(t)
			}
			if got := b.config(t); got != record {
				t.Errorf("without new values the record changed:\n%s", got)
			}
			b.bootstrap(t, "MODALBOX_AUTH_TOKEN=new", "MODALBOX_BOX_ID=old-id")
			time.Sleep(500 * time.Millisecond)

			if c := b.config(t); !strings.Contains(c, "MODALBOX_PORT='3773'") || !strings.Contains(c, "MODALBOX_SERVICES='"+tc.services+"'") || !strings.Contains(c, "'new'") {
				t.Errorf("record after a bootstrap:\n%s", c)
			}
			if b.serviceRuns() != tc.recipe {
				t.Errorf("recipe service runs = %v, want %v", b.serviceRuns(), tc.recipe)
			}
			for _, f := range []string{"service-proxy.pid", "t3.pid", "service-proxy.conf", "t3.conf"} {
				if b.exists("run/modalbox/" + f) {
					t.Errorf("%s is still there", f)
				}
			}
			for _, f := range []string{"started", "keygen.log", "var/log/modalbox-t3.log", "var/log/modalbox-service-proxy.log"} {
				if b.exists(f) {
					t.Errorf("unexpected %s:\n%s", f, b.read(f))
				}
			}
			for _, kind := range hostKeyTypes {
				if got := b.read("etc/ssh/ssh_host_" + kind + "_key"); got != "baked "+kind {
					t.Errorf("the %s host key changed to %q", kind, got)
				}
			}

			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			b.waitExit(t, cmd)
			if got := out.String(); got != "" {
				t.Errorf("init.sh wrote:\n%s", got)
			}
			select {
			case <-otherEnded:
				t.Error("init.sh ended a process that is not its own")
			default:
			}
		})
	}
}
