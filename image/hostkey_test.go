//go:build !windows

package image_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// lockedBuffer collects the output of a command that is still running.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// newBoxWithoutHostKeys stands in for the first start from an image. Its
// `ssh-keygen -A` works in the directory of the box; making one key is real.
func newBoxWithoutHostKeys(t *testing.T) *initBox {
	t.Helper()
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen not found")
	}
	b := newInitBox(t)
	for _, kind := range hostKeyTypes {
		if err := os.Remove(filepath.Join(b.dir, "etc/ssh/ssh_host_"+kind+"_key")); err != nil {
			t.Fatal(err)
		}
	}
	b.write(t, "bin/ssh-keygen", `#!/usr/bin/env bash
if [ "$1" != "-A" ]; then
  exec `+keygen+` "$@"
fi
echo x >> `+b.dir+`/all.log
for kind in ed25519 rsa ecdsa; do
  key=`+b.dir+`/etc/ssh/ssh_host_${kind}_key
  [ -f "$key" ] || echo "made $kind" > "$key"
done
`)
	return b
}

// checkHostKey fails unless the ed25519 key is complete, and returns it.
func (b *initBox) checkHostKey(t *testing.T) string {
	t.Helper()
	key := filepath.Join(b.dir, "etc/ssh/ssh_host_ed25519_key")
	info, err := os.Stat(key)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("host key has mode %o, want 600", perm)
	}
	derived, err := exec.Command("ssh-keygen", "-y", "-f", key).Output()
	if err != nil {
		t.Fatalf("the host key is not usable: %v", err)
	}
	want := strings.Fields(string(derived))
	got := strings.Fields(b.read("etc/ssh/ssh_host_ed25519_key.pub"))
	if len(want) < 2 || len(got) < 2 || got[1] != want[1] {
		t.Errorf("the public key %q does not belong to the private one %q", got, want)
	}
	if left, _ := filepath.Glob(key + ".new.*"); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
	return b.read("etc/ssh/ssh_host_ed25519_key")
}

func TestInitScriptMakesHostKeysOnFirstStart(t *testing.T) {
	b := newBoxWithoutHostKeys(t)
	stop := b.boot(t)
	b.eventually(t, "the other host keys", func() bool { return b.exists("etc/ssh/ssh_host_ecdsa_key") })
	key := b.checkHostKey(t)
	stop()

	// A resumed box, or one created from its snapshot, keeps them.
	b.boot(t)
	b.bootstrap(t, "MODALBOX_AUTH_TOKEN=tok")
	if got := b.checkHostKey(t); got != key {
		t.Error("the host key changed on the second start")
	}
	if got := b.read("all.log"); got != "x\n" {
		t.Errorf("ssh-keygen -A ran %d times, want once", strings.Count(got, "x"))
	}

	other := newBoxWithoutHostKeys(t)
	other.bootstrap(t)
	if other.checkHostKey(t) == key {
		t.Error("two boxes have the same host key")
	}
}

// PID 1 and the bootstrap of a new persistent sandbox can both find no key. A
// client saves the key that it sees first, so it must be the one that stays.
func TestInitScriptHostKeyRace(t *testing.T) {
	for range 5 {
		b := newBoxWithoutHostKeys(t)
		const n = 6
		seen := make([]string, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if out, err := b.command(nil, "--bootstrap").CombinedOutput(); err != nil {
					errs[i] = err
					seen[i] = string(out)
					return
				}
				seen[i] = b.read("etc/ssh/ssh_host_ed25519_key") // an sshd that starts now
			}()
		}
		wg.Wait()
		key := b.checkHostKey(t)
		for i := range n {
			if errs[i] != nil {
				t.Fatalf("bootstrap: %v\n%s", errs[i], seen[i])
			}
			if seen[i] != key {
				t.Fatal("the host key changed after a bootstrap had returned")
			}
		}
	}
}

// Without a key SSH does not work, but the box and its commands still do.
func TestInitScriptStartsWithoutAHostKey(t *testing.T) {
	b := newBoxWithoutHostKeys(t)
	b.write(t, "bin/ssh-keygen", "#!/bin/sh\nexit 1\n")
	out, err := b.command(nil, "--bootstrap").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "could not create an SSH host key") {
		t.Errorf("bootstrap: %v\n%s", err, out)
	}
}
