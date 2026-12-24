package image_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/image"
)

func TestEmbeddedAssetsNonEmpty(t *testing.T) {
	if strings.TrimSpace(image.InitScript) == "" {
		t.Fatal("embedded InitScript is empty")
	}
	if strings.TrimSpace(image.DockerLazyScript) == "" {
		t.Fatal("embedded DockerLazyScript is empty")
	}
}

func TestDockerfileContainsRequiredDirectives(t *testing.T) {
	raw, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(raw)

	required := []string{
		"FROM ubuntu:24.04",
		`ARG GO_VERSION="go1.`,
		"openssh-server",
		"ripgrep",
		"fd-find",
		"procps",
		"docker-ce",
		"PubkeyAuthentication yes",
		"PasswordAuthentication no",
		"PermitRootLogin no",
		"AllowUsers dev",
		"Subsystem sftp internal-sftp",
		"/usr/sbin/sshd -t -h /tmp/modalbox-sshd-test",
		"rm -f /tmp/modalbox-sshd-test /tmp/modalbox-sshd-test.pub",
		"rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub",
		"@anthropic-ai/claude-code",
		"@openai/codex",
		"/usr/local/bin/docker.real",
		"/var/lock/modalbox",
		"chown dev:docker /var/lock/modalbox",
		"chmod 0775 /var/lock/modalbox",
		"/etc/profile.d/modalbox.sh",
		"/home/dev/.bashrc",
		"[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env",
		"COPY docker-lazy.sh /usr/local/bin/docker",
		"COPY init.sh /usr/local/bin/modalbox-init",
		`WORKDIR /home/dev/workspace`,
		`ENTRYPOINT ["/usr/local/bin/modalbox-init"]`,
	}
	for _, want := range required {
		if !strings.Contains(dockerfile, want) {
			t.Errorf("Dockerfile missing expected directive/content: %q", want)
		}
	}

	forbidden := []string{
		"ssh-keygen -A",
		"go.dev/VERSION",
		"npm install -g --prefix /usr/local t3",
		"/home/dev/.t3",
	}
	for _, bad := range forbidden {
		if strings.Contains(dockerfile, bad) {
			t.Errorf("Dockerfile must not contain %q", bad)
		}
	}
}

func TestInitScriptContainsRequiredBehaviors(t *testing.T) {
	required := []string{
		"#!/usr/bin/env bash",
		"--bootstrap",
		"--box-id=",
		"/etc/modalbox/config.env",
		"MODALBOX_AUTH_TOKEN",
		"MODALBOX_SERVICES",
		"MODALBOX_PORT",
		"MODALBOX_SSH_PUBKEY",
		"MODALBOX_USER_ENV_B64",
		"setup_user_env",
		".modalbox_env",
		"unset ENV_USER_ENV_B64 MODALBOX_USER_ENV_B64",
		"authorized_keys",
		"/run/sshd",
		"ssh-keygen -A",
		"/var/lock/modalbox",
		"init.pid",
		"SIGUSR1",
		"handle_reload",
		"SHOULD_EXIT",
		"start_recipe_service",
		"stop_disabled_services",
		"process_tree",
		"SIGTERM",
		"sync",
	}
	for _, want := range required {
		if !strings.Contains(image.InitScript, want) {
			t.Errorf("init.sh missing expected behavior/marker: %q", want)
		}
	}

	forbidden := []string{
		"auth-proxy.js",
		"/__modalbox/ssh",
		"write_node_proxy_script",
		"write_python_fallback_script",
		"start_t3_service",
		"MODALBOX_PORT:-3773",
		"${DEV_HOME}/.t3",
	}
	for _, bad := range forbidden {
		if strings.Contains(image.InitScript, bad) {
			t.Errorf("init.sh must not contain removed auth-proxy/t3 content: %q", bad)
		}
	}

	// Verify persist_config does NOT persist MODALBOX_USER_ENV_B64 into /etc/modalbox/config.env.
	const persistStart = "persist_config() {"
	startIdx := strings.Index(image.InitScript, persistStart)
	if startIdx < 0 {
		t.Fatal("could not find persist_config in init.sh")
	}
	endIdx := strings.Index(image.InitScript[startIdx:], "\n}\n")
	if endIdx < 0 {
		t.Fatal("could not find end of persist_config in init.sh")
	}
	persistBody := image.InitScript[startIdx : startIdx+endIdx]
	if strings.Contains(persistBody, "USER_ENV") {
		t.Errorf("persist_config must NOT store MODALBOX_USER_ENV_B64 in config.env:\n%s", persistBody)
	}
}

func TestInitScriptBashSyntaxAndUserEnvDecode(t *testing.T) {
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found on PATH")
	}

	initPath := filepath.Join(t.TempDir(), "init.sh")
	if err := os.WriteFile(initPath, []byte(image.InitScript), 0o700); err != nil {
		t.Fatalf("write init.sh: %v", err)
	}
	if out, err := exec.Command(bashBin, "-n", initPath).CombinedOutput(); err != nil {
		t.Fatalf("bash -n init.sh failed: %v\n%s", err, string(out))
	}

	// Extract setup_user_env() and verify it decodes MODALBOX_USER_ENV_B64 with 0600 perms,
	// prepends the .modalbox_env hook before .bashrc's interactive guard, and unsets env vars.
	const fnStart = "setup_user_env() {"
	sIdx := strings.Index(image.InitScript, fnStart)
	if sIdx < 0 {
		t.Fatal("setup_user_env not found in init.sh")
	}
	eIdx := strings.Index(image.InitScript[sIdx:], "\n}\n")
	if eIdx < 0 {
		t.Fatal("end of setup_user_env not found in init.sh")
	}
	fnSrc := image.InitScript[sIdx : sIdx+eIdx+3]

	devHome := t.TempDir()
	origBashrc := "case $- in\n  *i*) ;;\n    *) return;;\nesac\necho interactive\n"
	bashrcPath := filepath.Join(devHome, ".bashrc")
	if err := os.WriteFile(bashrcPath, []byte(origBashrc), 0o644); err != nil {
		t.Fatalf("write .bashrc: %v", err)
	}

	wantPayload := "export API_KEY='secret-val'\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(wantPayload))

	harness := strings.Join([]string{
		"set -euo pipefail",
		fmt.Sprintf("DEV_USER='nonexistent_modalbox_test_user'"),
		fmt.Sprintf("DEV_HOME=%q", devHome),
		"ENV_USER_ENV_B64=\"${MODALBOX_USER_ENV_B64:-}\"",
		fnSrc,
		"setup_user_env",
		"if [ -n \"${ENV_USER_ENV_B64:-}\" ] || [ -n \"${MODALBOX_USER_ENV_B64:-}\" ]; then echo 'env vars not unset' >&2; exit 1; fi",
	}, "\n")

	cmd := exec.Command(bashBin, "-c", harness)
	cmd.Env = append(os.Environ(), "MODALBOX_USER_ENV_B64="+encoded)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("setup_user_env harness failed: %v\n%s", err, string(out))
	}

	envPath := filepath.Join(devHome, ".modalbox_env")
	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read .modalbox_env: %v", err)
	}
	if string(data) != wantPayload {
		t.Fatalf(".modalbox_env = %q, want %q", string(data), wantPayload)
	}
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("stat .modalbox_env: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf(".modalbox_env permissions = %04o, want 0600", perm)
	}

	rcData, err := os.ReadFile(bashrcPath)
	if err != nil {
		t.Fatalf("read .bashrc: %v", err)
	}
	rcStr := string(rcData)
	hookIdx := strings.Index(rcStr, "[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env")
	guardIdx := strings.Index(rcStr, "case $- in")
	if hookIdx < 0 || guardIdx < 0 || hookIdx > guardIdx {
		t.Fatalf(".bashrc hook must appear BEFORE interactive guard:\n%s", rcStr)
	}
}

func TestDockerLazyScriptContainsRequiredBehaviors(t *testing.T) {
	required := []string{
		"#!/usr/bin/env bash",
		"set -euo pipefail",
		"/var/run/docker.sock",
		"/usr/local/bin/docker.real",
		"/var/lock/modalbox/dockerd.lock",
		"/tmp/modalbox-dockerd-",
		"MODALBOX_RUNTIME",
		"flock",
		"dockerd requires the 'dev' (vm) profile; recreate with: modalbox up <name> --profile dev",
	}
	for _, want := range required {
		if !strings.Contains(image.DockerLazyScript, want) {
			t.Errorf("docker-lazy.sh missing expected behavior/marker: %q", want)
		}
	}
}

func TestDockerLazyScriptSkipsDaemonForHelpAndVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found on PATH")
	}

	dir := t.TempDir()
	fakeReal := filepath.Join(dir, "docker.real")
	fakeDockerd := filepath.Join(dir, "dockerd")
	fakeSock := filepath.Join(dir, "docker.sock")
	fakeLockDir := filepath.Join(dir, "lock")
	fakeConfigEnv := filepath.Join(dir, "config.env")
	dockerdMarker := filepath.Join(dir, "dockerd-started")

	// Fake docker.real fails loudly if called with "info" (which docker_ready runs).
	realSrc := "#!/usr/bin/env bash\nif [ \"${1:-}\" = \"info\" ]; then echo 'unexpected docker.real info' >&2; exit 99; fi\nprintf 'real:%s\\n' \"$*\"\n"
	if err := os.WriteFile(fakeReal, []byte(realSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	dockerdSrc := "#!/usr/bin/env bash\ntouch " + dockerdMarker + "\nexit 98\n"
	if err := os.WriteFile(fakeDockerd, []byte(dockerdSrc), 0o755); err != nil {
		t.Fatal(err)
	}

	script := image.DockerLazyScript
	script = strings.ReplaceAll(script, `"/usr/local/bin/docker.real"`, fmt.Sprintf("%q", fakeReal))
	script = strings.ReplaceAll(script, `"/var/run/docker.sock"`, fmt.Sprintf("%q", fakeSock))
	script = strings.ReplaceAll(script, `"/usr/bin/dockerd"`, fmt.Sprintf("%q", fakeDockerd))
	script = strings.ReplaceAll(script, `"/var/lock/modalbox"`, fmt.Sprintf("%q", fakeLockDir))
	script = strings.ReplaceAll(script, `"/var/lock/modalbox/dockerd.lock"`, fmt.Sprintf("%q", filepath.Join(fakeLockDir, "dockerd.lock")))
	script = strings.ReplaceAll(script, `"/etc/modalbox/config.env"`, fmt.Sprintf("%q", fakeConfigEnv))

	wrapperPath := filepath.Join(dir, "docker-lazy.sh")
	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "no args", args: nil, want: "real:"},
		{name: "-h", args: []string{"-h"}, want: "real:-h"},
		{name: "--help", args: []string{"--help"}, want: "real:--help"},
		{name: "help", args: []string{"help"}, want: "real:help"},
		{name: "help subcmd", args: []string{"help", "run"}, want: "real:help run"},
		{name: "-v", args: []string{"-v"}, want: "real:-v"},
		{name: "--version", args: []string{"--version"}, want: "real:--version"},
		{name: "subcmd --help", args: []string{"ps", "--help"}, want: "real:ps --help"},
		{name: "subcmd -h", args: []string{"build", "-h"}, want: "real:build -h"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bashBin, append([]string{wrapperPath}, tc.args...)...)
			// Under gVisor, hitting ensure_dockerd fails with exit 1; skipping it must succeed!
			cmd.Env = append(os.Environ(), "MODALBOX_RUNTIME=gvisor")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("docker-lazy.sh %v failed: %v\n%s", tc.args, err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Fatalf("output = %q, want %q", got, tc.want)
			}
			if _, err := os.Stat(dockerdMarker); err == nil {
				t.Fatalf("dockerd was started for %v", tc.args)
			}
		})
	}

	// Sanity check: a real daemon command like `ps` under gVisor DOES hit ensure_dockerd and fails cleanly.
	cmd := exec.Command(bashBin, wrapperPath, "ps")
	cmd.Env = append(os.Environ(), "MODALBOX_RUNTIME=gvisor")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected `docker ps` under gVisor to fail, got output: %s", out)
	}
	if !strings.Contains(string(out), "dockerd requires the 'dev' (vm) profile") {
		t.Fatalf("unexpected error output for `docker ps` under gVisor: %s", out)
	}
}
