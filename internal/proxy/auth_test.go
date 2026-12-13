package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const testHubToken = "hub-token-0123456789abcdef"

func expectedSessionCookie(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("modalbox-session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

// remoteRequest builds a request that the proxy must treat as remote: it
// arrives from loopback (as Tailscale Serve connects) but carries forwarding
// headers that Tailscale Serve adds.
func remoteRequest(method, target string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set("X-Forwarded-For", "100.64.0.7")
	req.Header.Set("Tailscale-User-Login", "someone@example.com")
	return req
}

type capturedUpstream struct {
	mu      sync.Mutex
	headers http.Header
	hits    int
}

func (c *capturedUpstream) handler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.headers = r.Header.Clone()
		c.hits++
		c.mu.Unlock()
		_, _ = w.Write([]byte(body))
	}
}

func (c *capturedUpstream) last() (http.Header, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.headers, c.hits
}

func newAuthTestServer(t *testing.T, hubToken string) (*Server, *capturedUpstream, *capturedUpstream) {
	t.Helper()
	primary := &capturedUpstream{}
	preview := &capturedUpstream{}
	primaryTS := httptest.NewServer(primary.handler("primary-ok"))
	t.Cleanup(primaryTS.Close)
	previewTS := httptest.NewServer(preview.handler("preview-ok"))
	t.Cleanup(previewTS.Close)

	store := newMemStore(&types.Box{
		Name:          "app",
		SandboxID:     "sx-app",
		Status:        types.StatusRunning,
		EncryptedPort: types.DefaultEncryptedPort,
		ExtraPorts:    []int{3000},
		TunnelURL:     primaryTS.URL,
		TunnelURLs: map[int]string{
			types.DefaultEncryptedPort: primaryTS.URL,
			3000:                       previewTS.URL,
		},
		AuthToken: "box-token-secret",
	})
	srv, err := NewServer(ServerConfig{
		HubToken:   hubToken,
		Store:      store,
		Lifecycle:  &mockLifecycle{},
		HTTPClient: primaryTS.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, primary, preview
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
		{name: "loopback v4 + port box.localhost", remoteAddr: "127.0.0.1:5000", host: "app-3000.localhost", want: true},
		{name: "loopback + 127.0.0.1 host", remoteAddr: "127.0.0.1:5000", host: "127.0.0.1:4321", want: true},
		{name: "loopback 127.0.0.2", remoteAddr: "127.0.0.2:5000", host: "127.0.0.1:4321", want: true},
		{name: "loopback v6 + [::1] host", remoteAddr: "[::1]:5000", host: "[::1]:4321", want: true},
		{name: "loopback + uppercase LOCALHOST", remoteAddr: "127.0.0.1:5000", host: "APP.LOCALHOST:4321", want: true},
		{name: "loopback + trailing dot", remoteAddr: "127.0.0.1:5000", host: "app.localhost.:4321", want: true},

		{name: "non-loopback v4", remoteAddr: "100.64.0.2:5000", host: "app.localhost:4321", want: false},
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

func TestSessionCookieValue(t *testing.T) {
	got := sessionCookieValueFor(testHubToken)
	if got != expectedSessionCookie(testHubToken) {
		t.Fatalf("session cookie = %q, want HMAC-SHA256(token, modalbox-session-v1)", got)
	}
	if got == testHubToken || strings.Contains(got, testHubToken) {
		t.Fatal("session cookie must not contain the raw hub token")
	}
	if sessionCookieValueFor("other-token") == got {
		t.Fatal("rotating the hub token must change the session cookie")
	}
	if sessionCookieValueFor("") != "" {
		t.Fatal("no hub token must yield no session cookie value")
	}
}

func TestLocalRequestsKeepExistingBehaviour(t *testing.T) {
	// No hub token: local box routes and API are open.
	srv, primary, _ := newAuthTestServer(t, "")
	req := newLocalRequest(http.MethodGet, "http://app.localhost:4321/", nil)
	if rr := serve(srv, req); rr.Code != http.StatusOK || rr.Body.String() != "primary-ok" {
		t.Fatalf("local box route without token: status=%d body=%q", rr.Code, rr.Body.String())
	}
	if _, hits := primary.last(); hits != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits)
	}
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil)
	if rr := serve(srv, req); rr.Code != http.StatusOK {
		t.Fatalf("local API without configured token: status=%d body=%s", rr.Code, rr.Body.String())
	}

	// Hub token configured: local box routes still need nothing, local API needs the header.
	srv, _, _ = newAuthTestServer(t, testHubToken)
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/m/app/", nil)
	if rr := serve(srv, req); rr.Code != http.StatusOK {
		t.Fatalf("local /m route with token configured: status=%d body=%s", rr.Code, rr.Body.String())
	}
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
	srv, primary, _ := newAuthTestServer(t, "")
	lc := srv.lifecycle.(*mockLifecycle)

	for _, target := range []string{
		"http://hub.my-tailnet.ts.net/m/app/",
		"http://hub.my-tailnet.ts.net/api/v1/boxes",
		"http://hub.my-tailnet.ts.net/api/v1/boxes/app/wake",
		"http://hub.my-tailnet.ts.net" + LoginPath,
	} {
		req := remoteRequest(http.MethodGet, target)
		req.Header.Set("Accept", "text/html")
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
	if _, hits := primary.last(); hits != 0 {
		t.Fatalf("upstream hit %d times by unauthenticated remote requests", hits)
	}

	// Non-loopback client with a .localhost Host is remote too.
	req = httptest.NewRequest(http.MethodGet, "http://app.localhost:4321/", nil)
	req.RemoteAddr = "192.168.1.30:6000"
	if rr := serve(srv, req); rr.Code != http.StatusForbidden {
		t.Fatalf("LAN client to app.localhost: status=%d, want 403", rr.Code)
	}
}

func TestHealthStaysOpen(t *testing.T) {
	for _, token := range []string{"", testHubToken} {
		srv, _, _ := newAuthTestServer(t, token)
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
	srv, _, _ := newAuthTestServer(t, testHubToken)
	cookie := expectedSessionCookie(testHubToken)

	type cred struct {
		name  string
		apply func(*http.Request)
	}
	creds := []cred{
		{"bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testHubToken) }},
		{"bearer lowercase scheme", func(r *http.Request) { r.Header.Set("Authorization", "bearer "+testHubToken) }},
		{"x-modalbox-auth", func(r *http.Request) { r.Header.Set("X-Modalbox-Auth", testHubToken) }},
		{"session cookie", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookie}) }},
	}
	bad := []cred{
		{"none", func(r *http.Request) {}},
		{"wrong bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") }},
		{"basic auth", func(r *http.Request) { r.SetBasicAuth("x", testHubToken) }},
		{"wrong x-modalbox-auth", func(r *http.Request) { r.Header.Set("X-Modalbox-Auth", "nope") }},
		{"raw token as cookie", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: testHubToken}) }},
		{"wrong cookie", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: strings.Repeat("0", 64)})
		}},
		{"cookie for other token", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: expectedSessionCookie("rotated")})
		}},
		{"token prefix", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testHubToken[:10]) }},
	}

	boxTargets := []string{
		"http://hub.my-tailnet.ts.net/m/app/",
		"http://app.my-tailnet.ts.net/", // 4-label ts.net host route
		"http://hub.my-tailnet.ts.net/m/app:3000/",
	}
	for _, target := range boxTargets {
		// All requests come from one client; start each target with a fresh
		// failed-attempt limiter so the wrong credentials below (6 counted
		// per target) stay under authFailureLimit. Limiting is covered in
		// ratelimit_test.go.
		srv.authLimiter = newAuthLimiter(authFailureLimit, authFailureWindow, authLimiterMaxEntries, time.Now)
		for _, c := range creds {
			req := remoteRequest(http.MethodGet, target)
			c.apply(req)
			if rr := serve(srv, req); rr.Code != http.StatusOK {
				t.Fatalf("%s with %s: status=%d, want 200 (body=%s)", target, c.name, rr.Code, rr.Body.String())
			}
		}
		for _, c := range bad {
			req := remoteRequest(http.MethodGet, target)
			c.apply(req)
			rr := serve(srv, req)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("%s with %s: status=%d, want 401 (body=%s)", target, c.name, rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer") {
				t.Fatalf("%s with %s: WWW-Authenticate = %q, want Bearer", target, c.name, got)
			}
		}
	}

	// API: header credentials accepted, cookie rejected.
	for _, c := range creds {
		req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/api/v1/boxes")
		c.apply(req)
		rr := serve(srv, req)
		want := http.StatusOK
		if c.name == "session cookie" {
			want = http.StatusUnauthorized
		}
		if rr.Code != want {
			t.Fatalf("API with %s: status=%d, want %d (body=%s)", c.name, rr.Code, want, rr.Body.String())
		}
	}
}

func TestSessionCookieRejectedOnAPI(t *testing.T) {
	srv, _, _ := newAuthTestServer(t, testHubToken)
	lc := srv.lifecycle.(*mockLifecycle)
	cookie := &http.Cookie{Name: SessionCookieName, Value: expectedSessionCookie(testHubToken)}

	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/boxes"},
		{http.MethodGet, "/api/v1/boxes/app"},
		{http.MethodPost, "/api/v1/boxes/app/wake"},
		{http.MethodPost, "/api/v1/boxes/app/pause"},
	} {
		// Remote and local: the API never accepts the cookie.
		for _, req := range []*http.Request{
			remoteRequest(tc.method, "http://hub.my-tailnet.ts.net"+tc.path),
			newLocalRequest(tc.method, "http://127.0.0.1:4321"+tc.path, nil),
		} {
			req.AddCookie(cookie)
			rr := serve(srv, req)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with cookie only: status=%d, want 401", tc.method, tc.path, rr.Code)
			}
		}
	}
	if lc.EnsureCalls() != 0 || lc.PauseCalls() != 0 {
		t.Fatalf("lifecycle called via cookie-only API requests (ensure=%d pause=%d)", lc.EnsureCalls(), lc.PauseCalls())
	}
}

func TestDNSRebindingPathRouteRejected(t *testing.T) {
	for _, token := range []string{"", testHubToken} {
		srv, primary, _ := newAuthTestServer(t, token)
		req := httptest.NewRequest(http.MethodGet, "http://evil.example/m/app/", nil)
		req.RemoteAddr = "127.0.0.1:5555"
		req.Host = "evil.example"
		rr := serve(srv, req)
		want := http.StatusForbidden
		if token != "" {
			want = http.StatusUnauthorized
		}
		if rr.Code != want {
			t.Fatalf("token=%q DNS-rebound /m/app/: status=%d, want %d", token, rr.Code, want)
		}
		if _, hits := primary.last(); hits != 0 {
			t.Fatalf("token=%q DNS-rebound request reached the box", token)
		}
	}
}

func TestUnauthenticatedRemoteBrowserRedirectsToLogin(t *testing.T) {
	srv, _, _ := newAuthTestServer(t, testHubToken)

	req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/some/page?x=1&y=a%20b")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
	rr := serve(srv, req)
	if rr.Code != http.StatusFound {
		t.Fatalf("browser GET status=%d, want 302", rr.Code)
	}
	loc, err := url.Parse(rr.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if loc.Path != LoginPath || loc.Host != "" || loc.Scheme != "" {
		t.Fatalf("Location = %q, want relative %s", rr.Header().Get("Location"), LoginPath)
	}
	if next := loc.Query().Get("next"); next != "/m/app/some/page?x=1&y=a%20b" {
		t.Fatalf("next = %q, want original path+query", next)
	}

	// HEAD navigations redirect too.
	req = remoteRequest(http.MethodHead, "http://hub.my-tailnet.ts.net/m/app/")
	req.Header.Set("Accept", "text/html")
	if rr := serve(srv, req); rr.Code != http.StatusFound {
		t.Fatalf("HEAD text/html status=%d, want 302", rr.Code)
	}

	// Non-HTML, non-GET, and WebSocket requests get 401.
	for _, tc := range []struct {
		name  string
		build func() *http.Request
	}{
		{"json accept", func() *http.Request {
			r := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
			r.Header.Set("Accept", "application/json")
			return r
		}},
		{"no accept", func() *http.Request {
			return remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
		}},
		{"post html", func() *http.Request {
			r := remoteRequest(http.MethodPost, "http://hub.my-tailnet.ts.net/m/app/")
			r.Header.Set("Accept", "text/html")
			return r
		}},
		{"websocket", func() *http.Request {
			r := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/ws")
			r.Header.Set("Accept", "text/html")
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
			return r
		}},
	} {
		rr := serve(srv, tc.build())
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status=%d, want 401", tc.name, rr.Code)
		}
		if rr.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("%s: missing WWW-Authenticate", tc.name)
		}
	}
}

func TestLoginPageGet(t *testing.T) {
	srv, primary, _ := newAuthTestServer(t, testHubToken)
	req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net"+LoginPath+"?next="+url.QueryEscape("/m/app/x?y=1"))
	rr := serve(srv, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("login GET status=%d, want 200", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	body := rr.Body.String()
	for _, want := range []string{`name="token"`, `type="password"`, `type="hidden" name="next" value="/m/app/x?y=1"`, `<style>`, `action="/__modalbox/login"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("login page missing %q:\n%s", want, body)
		}
	}
	for _, banned := range []string{"<script", "http://", "https://", "<link"} {
		if strings.Contains(body, banned) {
			t.Fatalf("login page must be self-contained; found %q", banned)
		}
	}
	if strings.Contains(body, testHubToken) {
		t.Fatal("login page must not contain the hub token")
	}
	if _, hits := primary.last(); hits != 0 {
		t.Fatal("login path must not be proxied to a box")
	}

	// The login path is reserved on box hosts too, and is served to local requests.
	req = newLocalRequest(http.MethodGet, "http://app.localhost:4321"+LoginPath, nil)
	req.Host = "app.localhost:4321"
	if rr := serve(srv, req); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `name="token"`) {
		t.Fatalf("login on box host: status=%d", rr.Code)
	}
	if _, hits := primary.last(); hits != 0 {
		t.Fatal("login path on a box host must not be proxied")
	}

	// Other /__modalbox/* paths (e.g. the in-box /__modalbox/ssh) are still proxied.
	req = newLocalRequest(http.MethodGet, "http://app.localhost:4321/__modalbox/ssh", nil)
	req.Host = "app.localhost:4321"
	if rr := serve(srv, req); rr.Code != http.StatusOK || rr.Body.String() != "primary-ok" {
		t.Fatalf("/__modalbox/ssh should be proxied: status=%d body=%q", rr.Code, rr.Body.String())
	}

	// Escaping: a hostile next is neutralised and nothing is reflected unescaped.
	req = remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net"+LoginPath+"?next="+url.QueryEscape(`/"><script>alert(1)</script>`))
	rr = serve(srv, req)
	if strings.Contains(rr.Body.String(), "<script>") {
		t.Fatalf("login page reflected unescaped next:\n%s", rr.Body.String())
	}

	// Unsupported method.
	req = remoteRequest(http.MethodPut, "http://hub.my-tailnet.ts.net"+LoginPath)
	if rr := serve(srv, req); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("login PUT status=%d, want 405", rr.Code)
	}
}

func postLogin(srv *Server, form url.Values, mutate func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://hub.my-tailnet.ts.net"+LoginPath, strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set("X-Forwarded-For", "100.64.0.7")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if mutate != nil {
		mutate(req)
	}
	return serve(srv, req)
}

func TestLoginPost(t *testing.T) {
	srv, primary, _ := newAuthTestServer(t, testHubToken)

	rr := postLogin(srv, url.Values{"token": {testHubToken}, "next": {"/m/app/dash?tab=1"}}, nil)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("login POST status=%d, want 303 (body=%s)", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); loc != "/m/app/dash?tab=1" {
		t.Fatalf("Location = %q, want /m/app/dash?tab=1", loc)
	}
	if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	cookies := rr.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %v, want exactly one", cookies)
	}
	c := cookies[0]
	if c.Name != SessionCookieName || c.Value != expectedSessionCookie(testHubToken) {
		t.Fatalf("cookie = %s=%s, want %s=HMAC", c.Name, c.Value, SessionCookieName)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != 30*24*3600 {
		t.Fatalf("cookie attributes = %+v, want HttpOnly SameSite=Lax Path=/ Max-Age=30d", c)
	}
	if c.Secure {
		t.Fatal("cookie must not be Secure over plain HTTP")
	}
	if strings.Contains(rr.Header().Get("Set-Cookie"), testHubToken) {
		t.Fatal("Set-Cookie must not contain the raw hub token")
	}

	// The issued cookie authenticates a remote box request.
	req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/dash")
	req.AddCookie(c)
	if rr := serve(srv, req); rr.Code != http.StatusOK || rr.Body.String() != "primary-ok" {
		t.Fatalf("box request with issued cookie: status=%d body=%q", rr.Code, rr.Body.String())
	}

	// Secure over HTTPS (Tailscale Serve terminates TLS and sets X-Forwarded-Proto).
	rr = postLogin(srv, url.Values{"token": {testHubToken}}, func(r *http.Request) {
		r.Header.Set("X-Forwarded-Proto", "https")
	})
	if rr.Code != http.StatusSeeOther || len(rr.Result().Cookies()) != 1 || !rr.Result().Cookies()[0].Secure {
		t.Fatalf("HTTPS login: status=%d cookies=%v, want Secure cookie", rr.Code, rr.Result().Cookies())
	}
	if loc := rr.Header().Get("Location"); loc != "/" {
		t.Fatalf("missing next: Location = %q, want /", loc)
	}

	// Wrong token: 401, page re-rendered with an error, no cookie.
	rr = postLogin(srv, url.Values{"token": {"wrong"}, "next": {"/m/app/"}}, nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("bad login status=%d, want 401", rr.Code)
	}
	if len(rr.Result().Cookies()) != 0 {
		t.Fatal("bad login must not set a cookie")
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Invalid token") || !strings.Contains(body, `name="token"`) || !strings.Contains(body, `value="/m/app/"`) {
		t.Fatalf("bad login page missing error/form:\n%s", body)
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("bad login missing Cache-Control: no-store")
	}

	// Empty token.
	if rr := postLogin(srv, url.Values{"token": {""}}, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("empty token status=%d, want 401", rr.Code)
	}

	// Oversized body is refused without setting a cookie.
	huge := url.Values{"token": {testHubToken}, "pad": {strings.Repeat("a", 64<<10)}}
	rr = postLogin(srv, huge, nil)
	if rr.Code == http.StatusSeeOther || len(rr.Result().Cookies()) != 0 {
		t.Fatalf("oversized login body accepted: status=%d", rr.Code)
	}

	if _, hits := primary.last(); hits != 1 {
		t.Fatalf("upstream hits = %d, want 1 (only the cookie-authenticated request)", hits)
	}
}

func TestLoginOpenRedirectRejected(t *testing.T) {
	cases := map[string]string{
		"":                              "/",
		"/":                             "/",
		"/m/app/":                       "/m/app/",
		"/m/app/x?y=1&z=%2F%2F":         "/m/app/x?y=1&z=%2F%2F",
		"/%2F%2Fevil.com":               "/%2F%2Fevil.com", // a path on this host, not a host
		"//evil.com":                    "/",
		"//evil.com/path":               "/",
		"///evil.com":                   "/",
		"/\\evil.com":                   "/",
		"\\\\evil.com":                  "/",
		"/a\\b":                         "/",
		"https://evil.com":              "/",
		"http://evil.com/m/app":         "/",
		"javascript:alert(1)":           "/",
		"evil.com":                      "/",
		"m/app":                         "/",
		"/m/app\r\nSet-Cookie: x=1":     "/",
		"/m/app\t":                      "/",
		"/m/\x00app":                    "/",
		"/m/\x7fapp":                    "/",
		" /m/app":                       "/",
		"/" + strings.Repeat("a", 5000): "/",
	}
	for in, want := range cases {
		if got := sanitizeNext(in); got != want {
			t.Errorf("sanitizeNext(%q) = %q, want %q", in, got, want)
		}
	}

	srv, _, _ := newAuthTestServer(t, testHubToken)
	for _, next := range []string{"//evil.com", "https://evil.com/", "/\\evil.com", "javascript:alert(1)"} {
		rr := postLogin(srv, url.Values{"token": {testHubToken}, "next": {next}}, nil)
		if rr.Code != http.StatusSeeOther {
			t.Fatalf("next=%q: status=%d, want 303", next, rr.Code)
		}
		if loc := rr.Header().Get("Location"); loc != "/" {
			t.Fatalf("next=%q: Location = %q, want /", next, loc)
		}
		// GET renders the sanitised value into the hidden field.
		req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net"+LoginPath+"?next="+url.QueryEscape(next))
		body := serve(srv, req).Body.String()
		if !strings.Contains(body, `name="next" value="/"`) {
			t.Fatalf("next=%q: GET hidden field not reset to /:\n%s", next, body)
		}
	}
}

func TestCredentialStrippingUpstream(t *testing.T) {
	srv, primary, preview := newAuthTestServer(t, testHubToken)
	session := expectedSessionCookie(testHubToken)

	// Primary port: Authorization replaced by box token, hub creds stripped, other cookies kept.
	req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
	req.Header.Set("Authorization", "Bearer "+testHubToken)
	req.Header.Set("X-Modalbox-Auth", testHubToken)
	req.Header.Set("Cookie", "a=1; "+SessionCookieName+"="+session+"; b=2")
	if rr := serve(srv, req); rr.Code != http.StatusOK {
		t.Fatalf("primary: status=%d body=%s", rr.Code, rr.Body.String())
	}
	h, _ := primary.last()
	if got := h.Get("Authorization"); got != "Bearer box-token-secret" {
		t.Fatalf("primary upstream Authorization = %q, want box token", got)
	}
	if got := h.Get("X-Modalbox-Auth"); got != "" {
		t.Fatalf("primary upstream X-Modalbox-Auth = %q, want stripped", got)
	}
	if got := strings.Join(h.Values("Cookie"), "; "); got != "a=1; b=2" {
		t.Fatalf("primary upstream Cookie = %q, want a=1; b=2", got)
	}
	assertNoHubSecret(t, "primary", h, session)

	// Non-primary port: hub bearer dropped, session cookie dropped, Cookie header removed when empty.
	req = remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app:3000/")
	req.Header.Set("Authorization", "Bearer "+testHubToken)
	req.Header.Set("Cookie", SessionCookieName+"="+session)
	if rr := serve(srv, req); rr.Code != http.StatusOK || rr.Body.String() != "preview-ok" {
		t.Fatalf("preview: status=%d body=%q", rr.Code, rr.Body.String())
	}
	h, _ = preview.last()
	if got := h.Get("Authorization"); got != "" {
		t.Fatalf("preview upstream Authorization = %q, want hub bearer dropped", got)
	}
	if vals := h.Values("Cookie"); len(vals) != 0 {
		t.Fatalf("preview upstream Cookie = %v, want header removed", vals)
	}
	assertNoHubSecret(t, "preview", h, session)

	// Non-primary port: a client's own Authorization is preserved (auth via cookie).
	req = remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app:3000/")
	req.Header.Set("Authorization", "Bearer app-user-jwt")
	req.AddCookie(&http.Cookie{Name: "app_session", Value: "keep"})
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: session})
	if rr := serve(srv, req); rr.Code != http.StatusOK {
		t.Fatalf("preview with app auth: status=%d", rr.Code)
	}
	h, _ = preview.last()
	if got := h.Get("Authorization"); got != "Bearer app-user-jwt" {
		t.Fatalf("preview upstream Authorization = %q, want client token preserved", got)
	}
	if got := h.Get("Cookie"); got != "app_session=keep" {
		t.Fatalf("preview upstream Cookie = %q, want app_session=keep", got)
	}
	assertNoHubSecret(t, "preview app auth", h, session)

	// Local requests are stripped too.
	req = newLocalRequest(http.MethodGet, "http://app-3000.localhost:4321/", nil)
	req.Host = "app-3000.localhost:4321"
	req.Header.Set("X-Modalbox-Auth", testHubToken)
	req.Header.Set("Authorization", "Bearer "+testHubToken)
	req.Header.Set("Cookie", SessionCookieName+"="+session+"; c=3")
	if rr := serve(srv, req); rr.Code != http.StatusOK {
		t.Fatalf("local preview: status=%d", rr.Code)
	}
	h, _ = preview.last()
	if h.Get("Cookie") != "c=3" || h.Get("Authorization") != "" {
		t.Fatalf("local preview upstream Cookie=%q Authorization=%q", h.Get("Cookie"), h.Get("Authorization"))
	}
	assertNoHubSecret(t, "local preview", h, session)
}

func assertNoHubSecret(t *testing.T, label string, h http.Header, session string) {
	t.Helper()
	for k, vals := range h {
		for _, v := range vals {
			if strings.Contains(v, testHubToken) || strings.Contains(v, session) {
				t.Fatalf("%s: upstream header %s leaks hub credential: %q", label, k, v)
			}
		}
	}
}

func TestStripSessionCookie(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"a=1"}, "a=1"},
		{[]string{SessionCookieName + "=x"}, ""},
		{[]string{"a=1; " + SessionCookieName + "=x; b=2"}, "a=1; b=2"},
		{[]string{"a=1", SessionCookieName + "=x", "b=2"}, "a=1; b=2"},
		{[]string{SessionCookieName + "=x;" + SessionCookieName + "=y"}, ""},
		{[]string{"modalbox_session_other=1; " + SessionCookieName + "=x"}, "modalbox_session_other=1"},
		{[]string{" ; ;a=1;;"}, "a=1"},
	}
	for _, tc := range cases {
		if got := stripSessionCookie(tc.in); got != tc.want {
			t.Errorf("stripSessionCookie(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRemoteWebSocketWithAndWithoutCookie(t *testing.T) {
	var (
		mu         sync.Mutex
		gotCookie  []string
		gotAuth    string
		gotModAuth string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotCookie = r.Header.Values("Cookie")
		gotAuth = r.Header.Get("Authorization")
		gotModAuth = r.Header.Get("X-Modalbox-Auth")
		mu.Unlock()
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		typ, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		_ = c.Write(r.Context(), typ, data)
	}))
	defer upstream.Close()

	lc := &mockLifecycle{}
	store := newMemStore(&types.Box{
		Name:          "app",
		SandboxID:     "sx-app",
		Status:        types.StatusRunning,
		EncryptedPort: types.DefaultEncryptedPort,
		TunnelURL:     upstream.URL,
		AuthToken:     "box-token-secret",
	})
	srv, err := NewServer(ServerConfig{
		HubToken:   testHubToken,
		Store:      store,
		Lifecycle:  lc,
		HTTPClient: upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	proxyTS := httptest.NewServer(srv.Handler())
	defer proxyTS.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/m/app/ws"
	// Simulate Tailscale Serve: loopback TCP connection, tailnet Host, forwarding headers.
	remoteHeaders := func() http.Header {
		return http.Header{
			"X-Forwarded-For":      []string{"100.64.0.7"},
			"X-Forwarded-Proto":    []string{"https"},
			"Tailscale-User-Login": []string{"someone@example.com"},
			"Origin":               []string{"https://hub.my-tailnet.ts.net"},
		}
	}

	// Without cookie: refused with 401 before any upstream dial.
	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{Host: "hub.my-tailnet.ts.net", HTTPHeader: remoteHeaders()})
	if err == nil {
		t.Fatal("expected unauthenticated remote WebSocket to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated remote WS: resp=%v err=%v, want 401", resp, err)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	mu.Lock()
	if gotCookie != nil || gotAuth != "" {
		mu.Unlock()
		t.Fatal("unauthenticated WS reached upstream")
	}
	mu.Unlock()

	// With cookie but a cross-site Origin: still 403 from the Origin check.
	h := remoteHeaders()
	h.Set("Origin", "https://evil.example")
	h.Set("Cookie", SessionCookieName+"="+expectedSessionCookie(testHubToken))
	_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{Host: "hub.my-tailnet.ts.net", HTTPHeader: h})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cookie + evil Origin: resp=%v err=%v, want 403", resp, err)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}

	// With cookie and same-host Origin: proxied, hub credential stripped upstream.
	h = remoteHeaders()
	h.Set("Cookie", "ui=dark; "+SessionCookieName+"="+expectedSessionCookie(testHubToken))
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{Host: "hub.my-tailnet.ts.net", HTTPHeader: h})
	if err != nil {
		t.Fatalf("cookie-authenticated remote WS dial: %v", err)
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatalf("ws write: %v", err)
	}
	typ, data, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageText || string(data) != "ping" {
		t.Fatalf("ws echo = (%v, %q, %v), want ping", typ, data, err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(gotCookie, "; ") != "ui=dark" {
		t.Fatalf("upstream WS Cookie = %v, want ui=dark only", gotCookie)
	}
	if gotAuth != "Bearer box-token-secret" {
		t.Fatalf("upstream WS Authorization = %q, want box token", gotAuth)
	}
	if gotModAuth != "" {
		t.Fatalf("upstream WS X-Modalbox-Auth = %q, want stripped", gotModAuth)
	}
}
