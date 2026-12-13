package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/timing"
)

func TestOpenSSHArgs(t *testing.T) {
	d := &OpenSSHDriver{configPath: "/tmp/mbb-1/ssh_config", sshPath: "/usr/bin/ssh", mux: true}
	base := []string{"-F", "/tmp/mbb-1/ssh_config", "-o", "BatchMode=yes", "-o", "ConnectTimeout=120"}
	cat := func(parts ...[]string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	tests := []struct {
		name string
		got  []string
		want []string
	}{
		{"connect", d.connectArgs("modalbox-b"),
			cat(base, []string{"-o", "ControlMaster=no", "-o", "ControlPath=none", "modalbox-b", "true"})},
		{"exec over master", d.execArgs("modalbox-b"),
			cat(base, []string{"-o", "ControlMaster=no", "-o", "ControlPersist=no", "modalbox-b", "true"})},
		{"master", d.masterArgs("modalbox-b"),
			cat(base, []string{"-o", "ControlMaster=yes", "-o", "ControlPersist=no", "-T", "modalbox-b", "cat"})},
		{"check", d.controlArgs("check", "modalbox-b"),
			[]string{"-F", "/tmp/mbb-1/ssh_config", "-o", "BatchMode=yes", "-O", "check", "modalbox-b"}},
		{"exit", d.controlArgs("exit", "modalbox-b"),
			[]string{"-F", "/tmp/mbb-1/ssh_config", "-o", "BatchMode=yes", "-O", "exit", "modalbox-b"}},
		{"rtt", d.rttArgs("modalbox-b"),
			cat(base, []string{"-o", "ControlMaster=no", "-o", "ControlPersist=no", "-T", "modalbox-b", "cat"})},
		{"sftp", d.sftpArgs("modalbox-b", "/tmp/mbb-1/sftp-batch"),
			[]string{"-F", "/tmp/mbb-1/ssh_config", "-S", "/usr/bin/ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=120",
				"-o", "ControlMaster=no", "-o", "ControlPersist=no", "-b", "/tmp/mbb-1/sftp-batch", "modalbox-b"}},
	}
	for _, tt := range tests {
		if !reflect.DeepEqual(tt.got, tt.want) {
			t.Errorf("%s args:\n got %q\nwant %q", tt.name, tt.got, tt.want)
		}
	}

	// Without ControlMaster support (Windows) no control options are passed.
	nd := &OpenSSHDriver{configPath: "C:\\t\\ssh_config", sshPath: "ssh.exe", mux: false}
	for name, args := range map[string][]string{
		"connect": nd.connectArgs("modalbox-b"),
		"exec":    nd.execArgs("modalbox-b"),
		"rtt":     nd.rttArgs("modalbox-b"),
		"sftp":    nd.sftpArgs("modalbox-b", "batch"),
	} {
		if strings.Contains(strings.Join(args, " "), "Control") {
			t.Errorf("non-mux %s args contain control options: %q", name, args)
		}
	}
	if err := nd.OpenMaster(context.Background(), "modalbox-b"); err == nil {
		t.Errorf("OpenMaster without mux support should fail")
	}
}

func TestChildEnvSetsTraceFile(t *testing.T) {
	env := childEnv([]string{"PATH=/bin", timing.EnvTraceFile + "=/old", "MODALBOX_DIR=/state"}, "/tmp/mbb-1/trace.jsonl")
	want := []string{"PATH=/bin", "MODALBOX_DIR=/state", timing.EnvTraceFile + "=/tmp/mbb-1/trace.jsonl"}
	if !reflect.DeepEqual(env, want) {
		t.Errorf("childEnv = %q, want %q", env, want)
	}
}

func TestStderrTail(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "err")
	if err := os.WriteFile(p, []byte("\n  line one\nline two  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := stderrTail(p); got != ": line one | line two" {
		t.Errorf("stderrTail = %q", got)
	}
	_ = os.WriteFile(p, []byte(strings.Repeat("x", 2000)+"END"), 0o600)
	if got := stderrTail(p); !strings.HasPrefix(got, ": ...") || !strings.HasSuffix(got, "END") || len(got) > 820 {
		t.Errorf("long tail not trimmed: len=%d", len(got))
	}
	if got := stderrTail(filepath.Join(dir, "missing")); got != "" {
		t.Errorf("missing file tail = %q", got)
	}
}

func TestTransferRejectsUnsafePaths(t *testing.T) {
	d := &OpenSSHDriver{dir: t.TempDir()}
	if _, err := d.Upload(context.Background(), "modalbox-b", "/tmp/my payload.bin", "/tmp/x.bin"); err == nil {
		t.Errorf("space in local name accepted")
	}
	if _, err := d.Download(context.Background(), "modalbox-b", "/tmp/*.bin", "/tmp/out.bin"); err == nil {
		t.Errorf("glob in remote path accepted")
	}
}

func requireOpenSSH(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell ProxyCommand")
	}
	for _, bin := range []string{"ssh", "sftp", "ssh-keygen"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
}

func TestNewOpenSSHDriverIsHermetic(t *testing.T) {
	requireOpenSSH(t)
	d, err := NewOpenSSHDriver(OpenSSHOptions{BinaryPath: "/opt/modal box/modalbox"})
	if err != nil {
		t.Fatal(err)
	}
	dir := d.Dir()
	if len(filepath.Join(dir, "cm-")+strings.Repeat("0", 40))+controlPathSlack >= maxUnixSocketPath {
		t.Errorf("control path dir %s too long", dir)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("dir %s mode = %v, %v", dir, info.Mode(), err)
	}
	if !strings.HasPrefix(d.PublicKey(), "ssh-ed25519 ") {
		t.Errorf("public key = %q", d.PublicKey())
	}
	cfg, err := os.ReadFile(d.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Host modalbox-*",
		`ProxyCommand "/opt/modal box/modalbox" ssh-proxy %h`,
		"IdentityFile " + filepath.Join(dir, "id_ed25519"),
		"IdentitiesOnly yes",
		"UserKnownHostsFile " + filepath.Join(dir, "known_hosts"),
		"ControlPath " + filepath.Join(dir, "cm-%C"),
		"User dev",
	} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("config lacks %q:\n%s", want, cfg)
		}
	}
	home, _ := os.UserHomeDir()
	if home != "" && strings.Contains(string(cfg), filepath.Join(home, ".ssh")) {
		t.Errorf("config references ~/.ssh:\n%s", cfg)
	}
	if got := d.env[len(d.env)-1]; got != timing.EnvTraceFile+"="+filepath.Join(dir, "trace.jsonl") {
		t.Errorf("trace env = %q", got)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("Close left %s behind (err=%v)", dir, err)
	}
	if err := d.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// fakeProxy writes a ProxyCommand script that records a trace line like
// `modalbox ssh-proxy` and then exits without speaking SSH, so ssh fails fast
// and hermetically (no network, no sshd).
func fakeProxy(t *testing.T, dir string) string {
	t.Helper()
	trace := timing.Trace{Command: "ssh-proxy", Host: "b", Error: "sandbox exploded", Phases: []timing.Phase{
		{Name: "proxy.init", MS: 12.5}, {Name: "proxy.wake", MS: 40},
	}}
	line, err := json.Marshal(trace)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "fake-modalbox")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s' >> \"$%s\"\necho 'fake proxy: no sandbox' >&2\nexit 1\n", line, timing.EnvTraceFile)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestOpenSSHDriverFailuresAgainstRealClient(t *testing.T) {
	requireOpenSSH(t)
	d, err := NewOpenSSHDriver(OpenSSHOptions{BinaryPath: fakeProxy(t, t.TempDir())})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	wall, phases, err := d.Connect(ctx, "modalbox-b")
	if err == nil {
		t.Fatal("Connect through a failing proxy succeeded")
	}
	if wall <= 0 {
		t.Errorf("wall = %v", wall)
	}
	msg := err.Error()
	for _, want := range []string{"ssh modalbox-b true", "fake proxy: no sandbox", "ssh-proxy: sandbox exploded"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Connect error %q lacks %q", msg, want)
		}
	}
	if len(phases) != 2 || phases[0].Name != "proxy.init" || phases[0].MS != 12.5 {
		t.Errorf("trace phases = %+v", phases)
	}

	// A second connect must not see the first connect's trace twice.
	_, phases, _ = d.Connect(ctx, "modalbox-b")
	if len(phases) != 2 {
		t.Errorf("trace not reset between connects: %+v", phases)
	}

	if err := d.OpenMaster(ctx, "modalbox-b"); err == nil || !strings.Contains(err.Error(), "exited") {
		t.Errorf("OpenMaster error = %v, want master exited", err)
	}
	if d.master != nil {
		t.Errorf("failed master left registered")
	}
	if err := d.CloseMaster(ctx, "modalbox-b"); err != nil {
		t.Errorf("CloseMaster without master: %v", err)
	}
	if _, err := d.RoundTrips(ctx, "modalbox-b", 3); err == nil || !strings.Contains(err.Error(), "fake proxy") {
		t.Errorf("RoundTrips error = %v", err)
	}
	payload := filepath.Join(t.TempDir(), "payload.bin")
	_ = os.WriteFile(payload, []byte("x"), 0o600)
	if _, err := d.Upload(ctx, "modalbox-b", payload, "/tmp/mbb-x.bin"); err == nil || !strings.Contains(err.Error(), "sftp put payload.bin /tmp/mbb-x.bin") {
		t.Errorf("Upload error = %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(d.Dir(), "sftp-batch")); string(b) != "put payload.bin /tmp/mbb-x.bin\n" {
		t.Errorf("sftp batch = %q", b)
	}
	if _, err := d.Download(ctx, "modalbox-b", "/tmp/mbb-x.bin", payload); err == nil {
		t.Errorf("Download through failing proxy succeeded")
	}
	if b, _ := os.ReadFile(filepath.Join(d.Dir(), "sftp-batch")); string(b) != "get /tmp/mbb-x.bin payload.bin\n" {
		t.Errorf("sftp batch = %q", b)
	}

	// Context deadline kills the child.
	short, cancelShort := context.WithCancel(context.Background())
	cancelShort()
	if _, _, err := d.Connect(short, "modalbox-b"); err == nil {
		t.Errorf("Connect with cancelled context succeeded")
	}
}
