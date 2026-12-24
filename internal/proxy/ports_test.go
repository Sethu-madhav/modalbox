package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func getHost(t *testing.T, srv *Server, host string) *httptest.ResponseRecorder {
	t.Helper()
	req := newLocalRequest(http.MethodGet, "http://"+host+":4321/", nil)
	req.Host = host + ":4321"
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	return rr
}

// The auth proxy in a box from an older version needs the box's token, and
// nothing else in the box may see it.
func TestHubSendsTheTokenOfAnOlderBoxToItsMainPortOnly(t *testing.T) {
	echoAuth := func(name string) *httptest.Server {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(name + " got " + r.Header.Get("Authorization")))
		}))
		t.Cleanup(ts.Close)
		return ts
	}
	mainTS, previewTS := echoAuth("main"), echoAuth("preview")

	// As v0.1.0 left it: the port and one tunnel URL, which the wake replaces.
	st := newMemStore(&types.Box{Name: "old", SandboxID: "sb-old", Status: types.StatusPaused, EncryptedPort: 3773,
		ExtraPorts: []int{3000}, TunnelURL: "http://127.0.0.1:1", AuthToken: "old-token"})
	lc := &mockLifecycle{ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
		b := cloneBox(box)
		b.Status, b.TunnelURL = types.StatusRunning, mainTS.URL
		b.TunnelURLs = map[int]string{3773: mainTS.URL, 3000: previewTS.URL}
		return b, nil
	}}
	srv, err := NewServer(ServerConfig{Store: st, Lifecycle: lc})
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{
		"old.localhost":      "main got Bearer old-token",
		"old-3773.localhost": "main got Bearer old-token",
		"old-3000.localhost": "preview got ",
	} {
		if rr := getHost(t, srv, host); rr.Code != http.StatusOK || rr.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", host, rr.Code, rr.Body.String(), want)
		}
	}
}

// Waking a box is billed, so a request that can never be answered must not do it.
func TestHubDoesNotWakeABoxWithoutAMainPort(t *testing.T) {
	st := newMemStore(
		&types.Box{Name: "plain", SandboxID: "sx-1", Status: types.StatusPaused, AuthToken: "tok"},
		&types.Box{Name: "web", SandboxID: "sx-2", Status: types.StatusPaused, ExtraPorts: []int{3000}, AuthToken: "tok"},
	)
	lc := &mockLifecycle{}
	srv, err := NewServer(ServerConfig{Store: st, Lifecycle: lc})
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{
		"plain.localhost":      "exposes no ports",
		"plain-3773.localhost": "port 3773 is not exposed",
		"web.localhost":        "has no main port",
	} {
		if rr := getHost(t, srv, host); rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), want) {
			t.Errorf("%s: %d %q, want 404 with %q", host, rr.Code, rr.Body.String(), want)
		}
	}
	if n := lc.EnsureCalls(); n != 0 {
		t.Errorf("woke a box %d times", n)
	}
}
