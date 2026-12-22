package image_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Sethu-madhav/modalbox/image"
)

func TestEmbeddedAssetsNonEmpty(t *testing.T) {
	if strings.TrimSpace(image.Dockerfile) == "" {
		t.Fatal("embedded Dockerfile is empty")
	}
	if strings.TrimSpace(image.InitScript) == "" {
		t.Fatal("embedded InitScript is empty")
	}
	if strings.TrimSpace(image.DockerLazyScript) == "" {
		t.Fatal("embedded DockerLazyScript is empty")
	}
}

func TestDockerfileContainsRequiredDirectives(t *testing.T) {
	required := []string{
		"FROM ubuntu:24.04",
		"openssh-server",
		"ripgrep",
		"fd-find",
		"docker-ce",
		`[ -n "${GO_VER}" ] || GO_VER="go1.24.2"`,
		"PubkeyAuthentication yes",
		"PasswordAuthentication no",
		"PermitRootLogin no",
		"AllowUsers dev",
		"Subsystem sftp internal-sftp",
		"@anthropic-ai/claude-code",
		"@openai/codex",
		"/usr/local/bin/docker.real",
		"/var/lock/modalbox",
		"chown dev:docker /var/lock/modalbox",
		"chmod 0775 /var/lock/modalbox",
		"/etc/profile.d/modalbox.sh",
		"/home/dev/.bashrc",
		"[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env",
		"/usr/local/bin/modalbox-init",
		`WORKDIR /home/dev/workspace`,
		`ENTRYPOINT ["/usr/local/bin/modalbox-init"]`,
	}
	for _, want := range required {
		if !strings.Contains(image.Dockerfile, want) {
			t.Errorf("Dockerfile missing expected directive/content: %q", want)
		}
	}
}

func TestInitScriptContainsRequiredBehaviors(t *testing.T) {
	required := []string{
		"#!/usr/bin/env bash",
		"--bootstrap",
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
		"/var/lock/modalbox",
		"init.pid",
		"SIGUSR1",
		"handle_reload",
		"SHOULD_EXIT",
		"/__modalbox/ssh",
		"258EAFA5-E914-47DA-95CA-C5AB0DC85B11",
		"/usr/sbin/sshd",
		"502 Bad Gateway",
		"/^Bearer\\s+(.+)$/i",
		"SIGTERM",
		"sync",
		"timingSafeEqual",
	}
	for _, want := range required {
		if !strings.Contains(image.InitScript, want) {
			t.Errorf("init.sh missing expected behavior/marker: %q", want)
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

func extractNodeProxyScript(t *testing.T) string {
	t.Helper()
	const startMarker = "write_node_proxy_script() {\n    local script_path=\"$1\"\n    cat >\"$script_path\" <<'EOF'\n"
	start := strings.Index(image.InitScript, startMarker)
	if start < 0 {
		t.Fatal("could not find write_node_proxy_script heredoc in init.sh")
	}
	rest := image.InitScript[start+len(startMarker):]
	end := strings.Index(rest, "\nEOF\n")
	if end < 0 {
		t.Fatal("could not find end of write_node_proxy_script heredoc in init.sh")
	}
	return rest[:end+1]
}

// pickFreePort returns a port that is free, as is the next one, which init.sh
// gives to T3. It is below the ports that systems hand out by themselves, so that
// the tests of other packages, which run at the same time, do not take it.
func pickFreePort(t *testing.T) int {
	t.Helper()
	free := func(port int) bool {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			return false
		}
		return ln.Close() == nil
	}
	for range 100 {
		if port := 20000 + 2*rand.IntN(6000); free(port) && free(port+1) {
			return port
		}
	}
	t.Fatal("no free port found")
	return 0
}

func waitForProxyReady(t *testing.T, port int, token string) {
	t.Helper()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	url := fmt.Sprintf("http://127.0.0.1:%d/_modalbox/health", port)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("auth-proxy.js did not become ready on port %d", port)
}

func TestInitScriptAuthProxyRFC6455EndToEnd(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found on PATH; skipping embedded auth-proxy.js runtime tests")
	}

	jsSrc := extractNodeProxyScript(t)
	scriptPath := filepath.Join(t.TempDir(), "auth-proxy.js")
	if err := os.WriteFile(scriptPath, []byte(jsSrc), 0o600); err != nil {
		t.Fatalf("write auth-proxy.js: %v", err)
	}

	// 1. Verify syntax via `node --check`.
	if out, err := exec.Command(nodeBin, "--check", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("node --check failed: %v\n%s", err, string(out))
	}

	catBin, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat not found on PATH")
	}

	proxyPort := pickFreePort(t)
	closedUpstreamPort := pickFreePort(t)
	const token = "super-secret-modalbox-token"

	cmd := exec.Command(nodeBin, scriptPath)
	cmd.Env = append(os.Environ(),
		"MODALBOX_PORT="+strconv.Itoa(proxyPort),
		"MODALBOX_UPSTREAM_HOST=127.0.0.1",
		"MODALBOX_UPSTREAM_PORT="+strconv.Itoa(closedUpstreamPort),
		"MODALBOX_AUTH_TOKEN="+token,
		"MODALBOX_PROXY_MODE=proxy",
		"MODALBOX_SSHD_BIN="+catBin,
		`MODALBOX_SSHD_ARGS=[]`,
	)
	var proxyStderr bytes.Buffer
	cmd.Stderr = &proxyStderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start auth-proxy.js: %v", err)
	}
	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGKILL)
		}
	})

	waitForProxyReady(t, proxyPort, token)

	// 2. Verify case-insensitive Bearer matching & unauthorized rejection.
	httpClient := &http.Client{Timeout: 3 * time.Second}
	healthURL := fmt.Sprintf("http://127.0.0.1:%d/_modalbox/health", proxyPort)

	reqUnauth, _ := http.NewRequest(http.MethodGet, healthURL, nil)
	respUnauth, err := httpClient.Do(reqUnauth)
	if err != nil {
		t.Fatalf("health unauth request: %v", err)
	}
	_ = respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauth status = %d, want 401", respUnauth.StatusCode)
	}

	reqLower, _ := http.NewRequest(http.MethodGet, healthURL, nil)
	reqLower.Header.Set("Authorization", "bearer "+token)
	respLower, err := httpClient.Do(reqLower)
	if err != nil {
		t.Fatalf("health lowercase bearer request: %v", err)
	}
	_ = respLower.Body.Close()
	if respLower.StatusCode != http.StatusOK {
		t.Errorf("lowercase bearer status = %d, want 200", respLower.StatusCode)
	}

	// 3. Verify non-SSH WebSocket upgrade returns 502 Bad Gateway when upstream refuses connection.
	{
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", proxyPort), 2*time.Second)
		if err != nil {
			t.Fatalf("dial proxy for 502 test: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		rawReq := fmt.Sprintf(
			"GET /ws HTTP/1.1\r\nHost: 127.0.0.1:%d\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer %s\r\n\r\n",
			proxyPort, token,
		)
		if _, err := io.WriteString(conn, rawReq); err != nil {
			t.Fatalf("write upgrade req: %v", err)
		}
		respBytes, _ := io.ReadAll(conn)
		if !strings.HasPrefix(string(respBytes), "HTTP/1.1 502 Bad Gateway\r\n") {
			t.Errorf("expected 502 Bad Gateway on failed upstream upgrade, got %q", string(respBytes))
		}
	}

	// 4. Verify RFC 6455 binary WebSocket echo on /__modalbox/ssh across 7-bit, 16-bit, and 64-bit lengths + Ping/Pong.
	{
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		wsURL := fmt.Sprintf("ws://127.0.0.1:%d/__modalbox/ssh", proxyPort)
		// Unauthorized must fail with 401.
		_, badResp, badErr := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer wrong"}},
		})
		if badErr == nil {
			t.Fatalf("expected error dialing /__modalbox/ssh with wrong token")
		}
		if badResp != nil {
			_ = badResp.Body.Close()
			if badResp.StatusCode != http.StatusUnauthorized {
				t.Errorf("wrong token ws status = %d, want 401", badResp.StatusCode)
			}
		}

		// Authorized with lowercase "bearer" must succeed.
		wsConn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"bearer " + token}},
		})
		if err != nil {
			t.Fatalf("dial /__modalbox/ssh failed: %v (stderr=%s)", err, proxyStderr.String())
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		wsConn.SetReadLimit(-1)

		// Test payloads exercising 7-bit (<126), 16-bit (126..65535), and 64-bit (>=65536) RFC 6455 frame lengths,
		// alongside concurrent Ping -> Pong (coder/websocket processes Pong frames inside Read).
		sizes := []int{13, 4096, 80000}
		pingErrCh := make(chan error, 1)
		go func() {
			pingErrCh <- wsConn.Ping(ctx)
		}()

		for _, sz := range sizes {
			want := make([]byte, sz)
			for i := range want {
				want[i] = byte((i*31 + 7) & 0xff)
			}
			if err := wsConn.Write(ctx, websocket.MessageBinary, want); err != nil {
				t.Fatalf("ws write (%d bytes): %v", sz, err)
			}

			var got bytes.Buffer
			for got.Len() < len(want) {
				msgType, data, err := wsConn.Read(ctx)
				if err != nil {
					t.Fatalf("ws read (%d bytes, got %d so far): %v", sz, got.Len(), err)
				}
				if msgType != websocket.MessageBinary {
					t.Fatalf("unexpected msgType %v, want binary", msgType)
				}
				got.Write(data)
			}
			if !bytes.Equal(got.Bytes(), want) {
				t.Fatalf("echo mismatch for %d-byte payload", sz)
			}
		}

		if err := <-pingErrCh; err != nil {
			t.Fatalf("websocket Ping failed: %v", err)
		}

		if err := wsConn.Close(websocket.StatusNormalClosure, ""); err != nil {
			t.Fatalf("ws close: %v", err)
		}
	}

	// 5. Verify fragmented binary frame (0x2 FIN=0 + 0x0 FIN=1), pipelined head frame,
	// and Ping (0x9) -> Pong (0xA) mirrored payload on a raw TCP socket.
	{
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", proxyPort), 2*time.Second)
		if err != nil {
			t.Fatalf("dial raw tcp: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		key := "dGhlIHNhbXBsZSBub25jZQ=="
		h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		wantAccept := base64.StdEncoding.EncodeToString(h[:])

		maskFrame := func(firstByte byte, payload []byte) []byte {
			mask := [4]byte{0x12, 0x34, 0x56, 0x78}
			out := make([]byte, 0, 2+4+len(payload))
			out = append(out, firstByte, 0x80|byte(len(payload)))
			out = append(out, mask[:]...)
			for i, b := range payload {
				out = append(out, b^mask[i%4])
			}
			return out
		}

		// Pipeline first fragment right in the upgrade head bytes, interleaved with a Ping and Pong.
		frag1 := maskFrame(0x02, []byte("hello ")) // binary, FIN=0
		ping := maskFrame(0x89, []byte("hb-42"))   // ping, FIN=1
		pong := maskFrame(0x8A, []byte("ignored")) // pong, FIN=1 (should be ignored)
		frag2 := maskFrame(0x80, []byte("ssh!"))   // continuation, FIN=1

		rawReq := fmt.Sprintf(
			"GET /__modalbox/ssh?v=1 HTTP/1.1\r\nHost: 127.0.0.1:%d\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer %s\r\n\r\n",
			proxyPort, key, token,
		)
		var wire bytes.Buffer
		wire.WriteString(rawReq)
		wire.Write(frag1)
		wire.Write(ping)
		wire.Write(pong)
		wire.Write(frag2)
		if _, err := conn.Write(wire.Bytes()); err != nil {
			t.Fatalf("write raw fragmented frames: %v", err)
		}

		br := bufio.NewReader(conn)
		statusLine, err := br.ReadString('\n')
		if err != nil || !strings.HasPrefix(statusLine, "HTTP/1.1 101 ") {
			t.Fatalf("expected 101 Switching Protocols, got %q (err=%v)", statusLine, err)
		}
		gotAccept := ""
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read upgrade headers: %v", err)
			}
			if line == "\r\n" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "sec-websocket-accept:") {
				gotAccept = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
			}
		}
		if gotAccept != wantAccept {
			t.Fatalf("Sec-WebSocket-Accept = %q, want %q", gotAccept, wantAccept)
		}

		// Read unmasked server frames until we get both the Pong ("hb-42") and echoed binary ("hello ssh!").
		var echoed bytes.Buffer
		gotPong := ""
		for echoed.Len() < len("hello ssh!") || gotPong == "" {
			hdr := make([]byte, 2)
			if _, err := io.ReadFull(br, hdr); err != nil {
				t.Fatalf("read frame header: %v", err)
			}
			n := int(hdr[1] & 0x7f)
			payload := make([]byte, n)
			if _, err := io.ReadFull(br, payload); err != nil {
				t.Fatalf("read frame payload: %v", err)
			}
			switch hdr[0] {
			case 0x82:
				echoed.Write(payload)
			case 0x8A:
				gotPong = string(payload)
			default:
				t.Fatalf("unexpected frame first byte 0x%02x", hdr[0])
			}
		}
		if echoed.String() != "hello ssh!" {
			t.Fatalf("fragmented echo = %q, want %q", echoed.String(), "hello ssh!")
		}
		if gotPong != "hb-42" {
			t.Fatalf("pong payload = %q, want %q", gotPong, "hb-42")
		}
	}

	// 6. Verify clean SIGTERM exit (exit code 0).
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("auth-proxy.js exited with error on SIGTERM: %v (stderr=%s)", err, proxyStderr.String())
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("auth-proxy.js did not exit promptly on SIGTERM")
	}
}

func TestInitScriptAuthProxySSHCloseFrameOnChildExit(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found on PATH")
	}
	shBin, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found on PATH")
	}

	jsSrc := extractNodeProxyScript(t)
	scriptPath := filepath.Join(t.TempDir(), "auth-proxy.js")
	if err := os.WriteFile(scriptPath, []byte(jsSrc), 0o600); err != nil {
		t.Fatalf("write auth-proxy.js: %v", err)
	}

	proxyPort := pickFreePort(t)
	const token = "close-frame-token"

	cmd := exec.Command(nodeBin, scriptPath)
	cmd.Env = append(os.Environ(),
		"MODALBOX_PORT="+strconv.Itoa(proxyPort),
		"MODALBOX_AUTH_TOKEN="+token,
		"MODALBOX_PROXY_MODE=fallback",
		"MODALBOX_SSHD_BIN="+shBin,
		`MODALBOX_SSHD_ARGS=["-c","printf 'SSH-2.0-test'"]`,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start auth-proxy.js: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_, _ = cmd.Process.Wait()
		}
	})

	waitForProxyReady(t, proxyPort, token)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Note: MODALBOX_PROXY_MODE=fallback verifies /__modalbox/ssh works even when t3 is not installed!
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/__modalbox/ssh", proxyPort)
	wsConn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		t.Fatalf("dial /__modalbox/ssh in fallback mode: %v", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	var received bytes.Buffer
	var readErr error
	for {
		msgType, data, err := wsConn.Read(ctx)
		if err != nil {
			readErr = err
			break
		}
		if msgType != websocket.MessageBinary {
			t.Fatalf("unexpected msgType %v", msgType)
		}
		received.Write(data)
	}
	if received.String() != "SSH-2.0-test" {
		t.Errorf("received = %q, want %q", received.String(), "SSH-2.0-test")
	}
	if status := websocket.CloseStatus(readErr); status != websocket.StatusNormalClosure {
		t.Errorf("close status = %v (err=%v), want StatusNormalClosure (1000)", status, readErr)
	}
}
