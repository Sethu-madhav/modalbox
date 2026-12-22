//go:build !windows

package image_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func recordT3(token string, port int) string {
	return fmt.Sprintf("MODALBOX_AUTH_TOKEN='%s'\nMODALBOX_SERVICES='t3'\nMODALBOX_PORT='%d'\nMODALBOX_RUNTIME='gvisor'\n", token, port)
}

func newT3Box(t *testing.T, record string) *initBox {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found")
	}
	b := newInitBox(t)
	b.write(t, "etc/modalbox/config.env", record)
	return b
}

// proxyStatus is the answer of the auth proxy to a token, or 0 without one.
func proxyStatus(port int, token string) int {
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/_modalbox/health", port), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (b *initBox) bootstrap(t *testing.T, env ...string) {
	t.Helper()
	if out, err := b.command(env, "--bootstrap").CombinedOutput(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, out)
	}
}

func (b *initBox) pid(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(b.dir, "run/modalbox", name+".pid"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// A box cloned from a T3 box starts with the record of its source and then gets
// its own token.
func TestInitScriptBootstrapReplacesTheProxyToken(t *testing.T) {
	port := pickFreePort(t)
	b := newT3Box(t, recordT3("source", port))
	b.boot(t)
	waitForProxyReady(t, port, "source")
	t3 := b.pid(t, "t3")
	b.bootstrap(t, "MODALBOX_AUTH_TOKEN=clone", fmt.Sprintf("MODALBOX_PORT=%d", port), "MODALBOX_SERVICES=t3")
	b.eventually(t, "the proxy accepts the clone's token", func() bool { return proxyStatus(port, "clone") == http.StatusOK })
	if got := proxyStatus(port, "source"); got != http.StatusUnauthorized {
		t.Errorf("the source's token: status %d, want 401", got)
	}
	if got := b.pid(t, "t3"); got != t3 {
		t.Errorf("T3 itself was restarted (pid %s, was %s) although its port is the same", got, t3)
	}
}

// The bootstrap can come at any time while PID 1 is still starting services.
func TestInitScriptBootstrapDuringStart(t *testing.T) {
	for i := range 8 {
		port := pickFreePort(t)
		b := newT3Box(t, recordT3("source", port))
		stop := b.boot(t)
		time.Sleep(time.Duration(i) * 7 * time.Millisecond)
		b.bootstrap(t, "MODALBOX_AUTH_TOKEN=clone", fmt.Sprintf("MODALBOX_PORT=%d", port), "MODALBOX_SERVICES=t3")
		b.eventually(t, "the proxy accepts the clone's token", func() bool { return proxyStatus(port, "clone") == http.StatusOK })
		if got := proxyStatus(port, "source"); got != http.StatusUnauthorized {
			t.Errorf("the source's token: status %d, want 401", got)
		}
		stop()
	}
}

// Something else can hold the port for a moment when the proxy starts.
func TestInitScriptProxyWaitsForItsPort(t *testing.T) {
	port := pickFreePort(t)
	b := newT3Box(t, recordT3("token", port))
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	b.boot(t)
	pidFile := filepath.Join(b.dir, "run/modalbox/service-proxy.pid")
	b.eventually(t, "the proxy is started", func() bool { _, err := os.Stat(pidFile); return err == nil })
	time.Sleep(time.Second) // it has tried by now
	_ = ln.Close()
	b.eventually(t, "the proxy listens once the port is free", func() bool { return proxyStatus(port, "token") == http.StatusOK })
}

func TestInitScriptBootstrapMovesTheProxyPort(t *testing.T) {
	oldPort, port := pickFreePort(t), pickFreePort(t)
	b := newT3Box(t, recordT3("token", oldPort))
	b.boot(t)
	waitForProxyReady(t, oldPort, "token")
	t3 := b.pid(t, "t3")
	b.bootstrap(t, fmt.Sprintf("MODALBOX_PORT=%d", port))
	b.eventually(t, "the proxy listens on the new port", func() bool { return proxyStatus(port, "token") == http.StatusOK })
	if got := proxyStatus(oldPort, "token"); got != 0 {
		t.Errorf("the old port still answers: %d", got)
	}
	if b.pid(t, "t3") == t3 {
		t.Error("T3 was not restarted, so the proxy cannot reach it")
	}
}

// An SSH session through the proxy survives a reload that changes nothing.
func TestInitScriptReloadKeepsOpenSessions(t *testing.T) {
	port := pickFreePort(t)
	b := newT3Box(t, recordT3("token", port))
	b.boot(t, "MODALBOX_SSHD_BIN=/bin/cat", "MODALBOX_SSHD_ARGS=[]")
	waitForProxyReady(t, port, "token")

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprint(conn, "GET /__modalbox/ssh HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer token\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==\r\n\r\n")
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v, %v", resp, err)
	}
	echo := func() {
		t.Helper()
		frame := "\x82\x02hi"
		got := make([]byte, len(frame))
		if _, err := io.WriteString(conn, frame); err != nil {
			t.Fatalf("the session has ended: %v", err)
		}
		if _, err := io.ReadFull(r, got); err != nil || string(got) != frame {
			t.Fatalf("the session has ended: %q, %v", got, err)
		}
	}
	echo()
	for _, env := range [][]string{nil, {"MODALBOX_AUTH_TOKEN=token", fmt.Sprintf("MODALBOX_PORT=%d", port), "MODALBOX_SERVICES=t3"}} {
		b.bootstrap(t, env...)
		time.Sleep(500 * time.Millisecond)
		echo()
	}
}

// Until a cloned box gets its own configuration, it must not start what its
// source has on record: the source's token would open it.
func TestInitScriptCloneWaitsForItsOwnConfig(t *testing.T) {
	port := pickFreePort(t)
	b := newT3Box(t, recordT3("source", port)+"MODALBOX_BOX_ID='source-id'\n")
	stop := b.bootAs(t, "clone-id")
	time.Sleep(time.Second)
	if got := proxyStatus(port, "source"); got != 0 {
		t.Errorf("before the bootstrap the proxy answers the source's token with %d", got)
	}
	b.bootstrap(t, "MODALBOX_BOX_ID=clone-id", "MODALBOX_AUTH_TOKEN=clone", fmt.Sprintf("MODALBOX_PORT=%d", port), "MODALBOX_SERVICES=t3")
	waitForProxyReady(t, port, "clone")
	// A bootstrap by hand must not lose the id, or the box would wait for ever.
	b.bootstrap(t, "MODALBOX_SERVICES=t3")
	stop()

	// A resumed box gets no environment, but the same command.
	b.bootAs(t, "clone-id")
	waitForProxyReady(t, port, "clone")
}
