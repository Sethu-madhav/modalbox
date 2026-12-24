package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const testHubToken = "hub-token-0123456789abcdef"

// remoteRequest builds a request that the hub must treat as remote: it
// arrives from loopback (as a local reverse proxy like Tailscale Serve connects)
// but carries forwarding headers.
func remoteRequest(method, target string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set("X-Forwarded-For", "100.64.0.7")
	req.Header.Set("Tailscale-User-Login", "someone@example.com")
	return req
}

func newAuthTestServer(t *testing.T, hubToken string) *Server {
	t.Helper()
	store := newMemStore(&types.Box{
		Name:      "app",
		SandboxID: "sx-app",
		Status:    types.StatusRunning,
		AuthToken: "box-token-secret",
	})
	srv, err := NewServer(ServerConfig{
		HubToken:  hubToken,
		Store:     store,
		Lifecycle: &mockLifecycle{},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv
}

func serve(srv *Server, req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	return rr
}

func decodeAPIError(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var e types.APIError
	if err := json.Unmarshal(rr.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode JSON error body %q: %v", rr.Body.String(), err)
	}
	return e.Error
}

func TestIsLocalRequestClassification(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		host       string
		headers    map[string]string
		want       bool
	}{
		{name: "loopback v4 + localhost", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", want: true},
		{name: "loopback v4 + box.localhost", remoteAddr: "127.0.0.1:5000", host: "app.localhost:4321", want: true},
		{name: "loopback + 127.0.0.1 host", remoteAddr: "127.0.0.1:5000", host: "127.0.0.1:4321", want: true},
		{name: "loopback 127.0.0.2", remoteAddr: "127.0.0.2:5000", host: "127.0.0.1:4321", want: true},
		{name: "loopback v6 + [::1] host", remoteAddr: "[::1]:5000", host: "[::1]:4321", want: true},
		{name: "loopback + uppercase LOCALHOST", remoteAddr: "127.0.0.1:5000", host: "APP.LOCALHOST:4321", want: true},
		{name: "loopback + trailing dot", remoteAddr: "127.0.0.1:5000", host: "app.localhost.:4321", want: true},

		{name: "non-loopback v4", remoteAddr: "100.64.0.2:5000", host: "localhost:4321", want: false},
		{name: "default httptest remote", remoteAddr: "192.0.2.1:1234", host: "127.0.0.1:4321", want: false},
		{name: "lan address", remoteAddr: "192.168.1.20:5000", host: "localhost:4321", want: false},
		{name: "unparseable remote", remoteAddr: "garbage", host: "localhost:4321", want: false},
		{name: "empty remote", remoteAddr: "", host: "localhost:4321", want: false},

		{name: "dns rebinding host", remoteAddr: "127.0.0.1:5000", host: "evil.example:4321", want: false},
		{name: "tailnet host", remoteAddr: "127.0.0.1:5000", host: "hub.my-tailnet.ts.net", want: false},
		{name: "localhost lookalike", remoteAddr: "127.0.0.1:5000", host: "localhost.evil.example", want: false},
		{name: "localhostx suffix", remoteAddr: "127.0.0.1:5000", host: "app.notlocalhost", want: false},
		{name: "non-loopback IP literal host", remoteAddr: "127.0.0.1:5000", host: "10.0.0.1:4321", want: false},
		{name: "empty host", remoteAddr: "127.0.0.1:5000", host: "", want: false},

		{name: "x-forwarded-for", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"X-Forwarded-For": "100.64.0.9"}, want: false},
		{name: "x-forwarded-host", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"X-Forwarded-Host": "hub.ts.net"}, want: false},
		{name: "x-forwarded-proto", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"X-Forwarded-Proto": "https"}, want: false},
		{name: "forwarded", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"Forwarded": "for=100.64.0.9"}, want: false},
		{name: "x-real-ip", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"X-Real-Ip": "100.64.0.9"}, want: false},
		{name: "x-real-ip lowercase", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"x-real-ip": "100.64.0.9"}, want: false},
		{name: "tailscale-user-login", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"Tailscale-User-Login": "a@b"}, want: false},
		{name: "tailscale-anything", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"Tailscale-Headers-Info": "x"}, want: false},
		{name: "empty forwarding header still counts", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"X-Forwarded-For": ""}, want: false},
		{name: "unrelated header ok", remoteAddr: "127.0.0.1:5000", host: "localhost:4321", headers: map[string]string{"X-Request-Id": "1"}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://placeholder/", nil)
			req.RemoteAddr = tc.remoteAddr
			req.Host = tc.host
			for k, v := range tc.headers {
				req.Header[k] = []string{v}
			}
			if got := isLocalRequest(req); got != tc.want {
				t.Fatalf("isLocalRequest(remote=%q host=%q headers=%v) = %v, want %v", tc.remoteAddr, tc.host, tc.headers, got, tc.want)
			}
		})
	}
}

func TestLocalRequestsKeepExistingBehaviour(t *testing.T) {
	// No hub token: local API is open.
	srv := newAuthTestServer(t, "")
	req := newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil)
	if rr := serve(srv, req); rr.Code != http.StatusOK {
		t.Fatalf("local API without configured token: status=%d body=%s", rr.Code, rr.Body.String())
	}

	// Hub token configured: local API needs the header.
	srv = newAuthTestServer(t, testHubToken)
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil)
	if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
		t.Fatalf("local API without header: status=%d, want 401", rr.Code)
	}
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil)
	req.Header.Set("Authorization", "Bearer "+testHubToken)
	if rr := serve(srv, req); rr.Code != http.StatusOK {
		t.Fatalf("local API with bearer: status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestRemoteWithoutHubTokenIsForbidden(t *testing.T) {
	srv := newAuthTestServer(t, "")
	lc := srv.lifecycle.(*mockLifecycle)

	for _, target := range []string{
		"http://hub.my-tailnet.ts.net/api/v1/boxes",
		"http://hub.my-tailnet.ts.net/api/v1/boxes/app",
		"http://hub.my-tailnet.ts.net/api/v1/boxes/app/wake",
		"http://hub.my-tailnet.ts.net/api/v1/boxes/app/ssh",
	} {
		req := remoteRequest(http.MethodGet, target)
		rr := serve(srv, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("%s: status=%d, want 403 (body=%s)", target, rr.Code, rr.Body.String())
		}
		if msg := decodeAPIError(t, rr); !strings.Contains(msg, "hub token") || !strings.Contains(msg, "modalbox serve --hub-token") {
			t.Fatalf("%s: error = %q, want hint about modalbox serve --hub-token", target, msg)
		}
	}
	// A POST to wake must not reach the lifecycle either.
	req := remoteRequest(http.MethodPost, "http://hub.my-tailnet.ts.net/api/v1/boxes/app/wake")
	if rr := serve(srv, req); rr.Code != http.StatusForbidden {
		t.Fatalf("remote wake: status=%d, want 403", rr.Code)
	}
	if lc.EnsureCalls() != 0 {
		t.Fatalf("EnsureRunning called %d times, want 0", lc.EnsureCalls())
	}

	// Non-loopback client with a localhost Host is remote too.
	req = httptest.NewRequest(http.MethodGet, "http://localhost:4321/api/v1/boxes", nil)
	req.RemoteAddr = "192.168.1.30:6000"
	if rr := serve(srv, req); rr.Code != http.StatusForbidden {
		t.Fatalf("LAN client to localhost API: status=%d, want 403", rr.Code)
	}
}

func TestHealthStaysOpen(t *testing.T) {
	for _, token := range []string{"", testHubToken} {
		srv := newAuthTestServer(t, token)
		for _, req := range []*http.Request{
			remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/api/v1/health"),
			newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/health", nil),
		} {
			rr := serve(srv, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("token=%q health status=%d, want 200 (body=%s)", token, rr.Code, rr.Body.String())
			}
		}
	}
}

func TestRemoteCredentialTypes(t *testing.T) {
	srv := newAuthTestServer(t, testHubToken)

	type cred struct {
		name  string
		apply func(*http.Request)
	}
	good := []cred{
		{"bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testHubToken) }},
		{"bearer lowercase scheme", func(r *http.Request) { r.Header.Set("Authorization", "bearer "+testHubToken) }},
		{"x-modalbox-auth", func(r *http.Request) { r.Header.Set("X-Modalbox-Auth", testHubToken) }},
	}
	bad := []cred{
		{"none", func(r *http.Request) {}},
		{"wrong bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") }},
		{"basic auth", func(r *http.Request) { r.SetBasicAuth("x", testHubToken) }},
		{"wrong x-modalbox-auth", func(r *http.Request) { r.Header.Set("X-Modalbox-Auth", "nope") }},
		{"token prefix", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testHubToken[:10]) }},
	}

	const api = "http://hub.my-tailnet.ts.net/api/v1/boxes"
	srv.authLimiter = newAuthLimiter(authFailureLimit, authFailureWindow, authLimiterMaxEntries, time.Now)

	for _, c := range good {
		req := remoteRequest(http.MethodGet, api)
		c.apply(req)
		if rr := serve(srv, req); rr.Code != http.StatusOK {
			t.Fatalf("API with %s: status=%d, want 200 (body=%s)", c.name, rr.Code, rr.Body.String())
		}
	}
	for _, c := range bad {
		req := remoteRequest(http.MethodGet, api)
		c.apply(req)
		rr := serve(srv, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("API with %s: status=%d, want 401 (body=%s)", c.name, rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer") {
			t.Fatalf("API with %s: WWW-Authenticate = %q, want Bearer", c.name, got)
		}
	}
}

func TestDNSRebindingAPIRejected(t *testing.T) {
	for _, token := range []string{"", testHubToken} {
		srv := newAuthTestServer(t, token)
		req := httptest.NewRequest(http.MethodGet, "http://evil.example/api/v1/boxes", nil)
		req.RemoteAddr = "127.0.0.1:5555"
		req.Host = "evil.example"
		rr := serve(srv, req)
		want := http.StatusForbidden
		if token != "" {
			want = http.StatusUnauthorized
		}
		if rr.Code != want {
			t.Fatalf("token=%q DNS-rebound /api/v1/boxes: status=%d, want %d", token, rr.Code, want)
		}
	}
}
