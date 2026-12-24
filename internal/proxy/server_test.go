package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// --- Thread-safe test mocks ---

type memStore struct {
	mu        sync.Mutex
	boxes     map[string]*types.Box
	snapshots map[string]*types.Snapshot
	events    []*types.Event
	nextID    int64
}

// newLocalRequest builds a request that the proxy classifies as local: it
// comes from a loopback RemoteAddr (httptest.NewRequest defaults to
// 192.0.2.1). Tests that exercise remote access override RemoteAddr/Host.
func newLocalRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.RemoteAddr = "127.0.0.1:54321"
	return req
}

func newMemStore(initial ...*types.Box) *memStore {
	s := &memStore{
		boxes:     make(map[string]*types.Box),
		snapshots: make(map[string]*types.Snapshot),
	}
	for _, b := range initial {
		cp := cloneBox(b)
		s.boxes[cp.Name] = cp
	}
	return s
}

func cloneBox(b *types.Box) *types.Box {
	if b == nil {
		return nil
	}
	cp := *b
	if b.Services != nil {
		cp.Services = append([]string(nil), b.Services...)
	}
	if b.Secrets != nil {
		cp.Secrets = append([]string(nil), b.Secrets...)
	}
	if b.ExtraPorts != nil {
		cp.ExtraPorts = append([]int(nil), b.ExtraPorts...)
	}
	if b.TunnelURLs != nil {
		cp.TunnelURLs = make(map[int]string, len(b.TunnelURLs))
		for k, v := range b.TunnelURLs {
			cp.TunnelURLs[k] = v
		}
	}
	if b.Volumes != nil {
		cp.Volumes = append([]types.VolumeMount(nil), b.Volumes...)
	}
	return &cp
}

func (s *memStore) CreateBox(_ context.Context, box *types.Box) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.boxes[box.Name]; exists {
		return types.ErrBoxExists
	}
	s.boxes[box.Name] = cloneBox(box)
	return nil
}

func (s *memStore) GetBox(_ context.Context, name string) (*types.Box, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boxes[name]
	if !ok {
		return nil, types.ErrBoxNotFound
	}
	return cloneBox(b), nil
}

func (s *memStore) ListBoxes(_ context.Context) ([]*types.Box, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*types.Box, 0, len(s.boxes))
	for _, b := range s.boxes {
		out = append(out, cloneBox(b))
	}
	return out, nil
}

func (s *memStore) UpdateBox(_ context.Context, box *types.Box) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.boxes[box.Name]; !ok {
		return types.ErrBoxNotFound
	}
	s.boxes[box.Name] = cloneBox(box)
	return nil
}

func (s *memStore) UpdateBoxStatus(_ context.Context, box *types.Box, status types.BoxStatus, lastActive time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boxes[box.Name]
	if !ok {
		return types.ErrBoxNotFound
	}
	b.Status = status
	b.LastActiveAt = lastActive
	return nil
}

func (s *memStore) DeleteBox(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.boxes, name)
	return nil
}

func (s *memStore) CreateSnapshot(_ context.Context, snap *types.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshots == nil {
		s.snapshots = make(map[string]*types.Snapshot)
	}
	if _, exists := s.snapshots[snap.ID]; exists {
		return types.ErrSnapshotExists
	}
	cp := *snap
	s.snapshots[cp.ID] = &cp
	return nil
}

func (s *memStore) GetSnapshot(_ context.Context, idOrImageID string) (*types.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if snap, ok := s.snapshots[idOrImageID]; ok {
		cp := *snap
		return &cp, nil
	}
	for _, snap := range s.snapshots {
		if snap.ImageID == idOrImageID {
			cp := *snap
			return &cp, nil
		}
	}
	return nil, types.ErrSnapshotNotFound
}

func (s *memStore) ListSnapshots(_ context.Context, boxName string) ([]*types.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*types.Snapshot, 0, len(s.snapshots))
	for _, snap := range s.snapshots {
		if boxName == "" || snap.BoxName == boxName {
			cp := *snap
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (s *memStore) DeleteSnapshot(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.snapshots[id]; ok {
		delete(s.snapshots, id)
		return nil
	}
	for k, snap := range s.snapshots {
		if snap.ImageID == id {
			delete(s.snapshots, k)
			return nil
		}
	}
	return types.ErrSnapshotNotFound
}

func (s *memStore) LogEvent(_ context.Context, boxName string, event types.EventType, detail string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.events = append(s.events, &types.Event{
		ID:        s.nextID,
		BoxName:   boxName,
		Event:     event,
		Detail:    detail,
		CreatedAt: time.Now().UTC(),
	})
	return nil
}

func (s *memStore) ListEvents(_ context.Context, boxName string, limit int) ([]*types.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*types.Event
	for i := len(s.events) - 1; i >= 0; i-- {
		ev := s.events[i]
		if boxName == "" || ev.BoxName == boxName {
			cp := *ev
			out = append(out, &cp)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (s *memStore) Close() error { return nil }

type mockLifecycle struct {
	mu             sync.Mutex
	ensureCalls    int
	pauseCalls     int
	execCalls      int
	ensureRunningF func(ctx context.Context, box *types.Box) (*types.Box, error)
	pauseF         func(ctx context.Context, box *types.Box) (*types.Box, error)
	execStreamF    func(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error)
}

func (m *mockLifecycle) Create(_ context.Context, _ types.CreateOpts) (*types.Box, error) {
	return nil, nil
}

func (m *mockLifecycle) EnsureRunning(ctx context.Context, box *types.Box) (*types.Box, error) {
	m.mu.Lock()
	m.ensureCalls++
	fn := m.ensureRunningF
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, box)
	}
	updated := cloneBox(box)
	updated.Status = types.StatusRunning
	updated.LastActiveAt = time.Now().UTC()
	return updated, nil
}

func (m *mockLifecycle) Pause(ctx context.Context, box *types.Box) (*types.Box, error) {
	m.mu.Lock()
	m.pauseCalls++
	fn := m.pauseF
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, box)
	}
	updated := cloneBox(box)
	updated.Status = types.StatusPaused
	return updated, nil
}

func (m *mockLifecycle) Snapshot(_ context.Context, box *types.Box) (string, error) {
	return "im-snap-" + box.Name, nil
}

func (m *mockLifecycle) Terminate(_ context.Context, _ *types.Box) error { return nil }
func (m *mockLifecycle) ExecStream(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
	m.mu.Lock()
	m.execCalls++
	fn := m.execStreamF
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, box, cmd, opts)
	}
	return nil, nil
}

func (m *mockLifecycle) ExecCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.execCalls
}
func (m *mockLifecycle) RefreshStatus(_ context.Context, box *types.Box) (types.BoxStatus, error) {
	return box.Status, nil
}
func (m *mockLifecycle) CheckAuth(_ context.Context) error { return nil }

func (m *mockLifecycle) EnsureCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureCalls
}

func (m *mockLifecycle) PauseCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pauseCalls
}

// --- Tests ---

func TestBoxProxyURL(t *testing.T) {
	tests := []struct {
		name string
		box  string
		cfg  *types.Config
		want string
	}{
		{
			name: "tailscale domain configured",
			box:  "api",
			cfg:  &types.Config{TailscaleDomain: "my-tailnet.ts.net", ProxyAddr: "127.0.0.1:4321"},
			want: "https://api.my-tailnet.ts.net",
		},
		{
			name: "tailscale domain with trailing dot",
			box:  "gpu-box",
			cfg:  &types.Config{TailscaleDomain: "macmini.tail123.ts.net."},
			want: "https://gpu-box.macmini.tail123.ts.net",
		},
		{
			name: "nil config defaults to localhost:4321",
			box:  "api",
			cfg:  nil,
			want: "http://api.localhost:4321",
		},
		{
			name: "custom proxy port",
			box:  "web",
			cfg:  &types.Config{ProxyAddr: "127.0.0.1:9090"},
			want: "http://web.localhost:9090",
		},
		{
			name: "colon-only proxy addr",
			box:  "web",
			cfg:  &types.Config{ProxyAddr: ":8080"},
			want: "http://web.localhost:8080",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BoxProxyURL(tc.box, tc.cfg); got != tc.want {
				t.Fatalf("BoxProxyURL(%q) = %q, want %q", tc.box, got, tc.want)
			}
		})
	}
}

func TestResolveBoxFromRequest(t *testing.T) {
	tests := []struct {
		name            string
		rawURL          string
		host            string
		tailscaleDomain string
		wantBox         string
		wantPath        string
		wantOK          bool
	}{
		{
			name:            "configured tailscale domain",
			rawURL:          "https://api.tailnet.ts.net/v1/chat?a=1",
			host:            "api.tailnet.ts.net",
			tailscaleDomain: "tailnet.ts.net",
			wantBox:         "api",
			wantPath:        "/v1/chat",
			wantOK:          true,
		},
		{
			name:            "configured tailscale domain with port",
			rawURL:          "https://api.tailnet.ts.net:443/status",
			host:            "api.tailnet.ts.net:443",
			tailscaleDomain: "tailnet.ts.net",
			wantBox:         "api",
			wantPath:        "/status",
			wantOK:          true,
		},
		{
			name:            "localhost subdomain with port",
			rawURL:          "http://api.localhost:4321/foo/bar",
			host:            "api.localhost:4321",
			tailscaleDomain: "",
			wantBox:         "api",
			wantPath:        "/foo/bar",
			wantOK:          true,
		},
		{
			name:            "implicit ts.net 4-label fallback when tailscaleDomain empty",
			rawURL:          "https://api.ts123.ts.net/ws",
			host:            "api.ts123.ts.net",
			tailscaleDomain: "",
			wantBox:         "api",
			wantPath:        "/ws",
			wantOK:          true,
		},
		{
			name:            "implicit ts.net 5-label fallback when tailscaleDomain empty",
			rawURL:          "https://api.macmini.ts123.ts.net/",
			host:            "api.macmini.ts123.ts.net",
			tailscaleDomain: "",
			wantBox:         "api",
			wantPath:        "/",
			wantOK:          true,
		},
		{
			name:            "3-label ts.net is not a box subdomain",
			rawURL:          "https://ts123.ts.net/",
			host:            "ts123.ts.net",
			tailscaleDomain: "",
			wantBox:         "",
			wantPath:        "",
			wantOK:          false,
		},
		{
			name:            "hub own tailscale domain is not routed as a box",
			rawURL:          "https://macmini.ts123.ts.net/",
			host:            "macmini.ts123.ts.net",
			tailscaleDomain: "macmini.ts123.ts.net",
			wantBox:         "",
			wantPath:        "",
			wantOK:          false,
		},
		{
			name:            "path prefix fallback with nested path and query",
			rawURL:          "http://127.0.0.1:4321/m/api/foo?bar=1",
			host:            "127.0.0.1:4321",
			tailscaleDomain: "",
			wantBox:         "api",
			wantPath:        "/foo",
			wantOK:          true,
		},
		{
			name:            "path prefix fallback bare box path preserves root slash",
			rawURL:          "http://127.0.0.1:4321/m/api?bar=1",
			host:            "127.0.0.1:4321",
			tailscaleDomain: "",
			wantBox:         "api",
			wantPath:        "/",
			wantOK:          true,
		},
		{
			name:            "path prefix fallback takes priority over host header",
			rawURL:          "http://other.localhost:4321/m/api/ping",
			host:            "other.localhost:4321",
			tailscaleDomain: "",
			wantBox:         "api",
			wantPath:        "/ping",
			wantOK:          true,
		},
		{
			name:            "plain localhost does not match",
			rawURL:          "http://localhost:4321/hello",
			host:            "localhost:4321",
			tailscaleDomain: "",
			wantBox:         "",
			wantPath:        "",
			wantOK:          false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := newLocalRequest(http.MethodGet, tc.rawURL, nil)
			if tc.host != "" {
				req.Host = tc.host
			}
			gotBox, gotPath, gotOK := ResolveBoxFromRequest(req, tc.tailscaleDomain)
			if gotBox != tc.wantBox || gotPath != tc.wantPath || gotOK != tc.wantOK {
				t.Fatalf("ResolveBoxFromRequest() = (%q, %q, %v), want (%q, %q, %v)",
					gotBox, gotPath, gotOK, tc.wantBox, tc.wantPath, tc.wantOK)
			}
		})
	}
}

func TestProxyAuthHeaderInjectionAndPathFallback(t *testing.T) {
	var (
		gotAuth           string
		gotModalboxHeader string
		gotPath           string
		gotQuery          string
		gotCustom         string
		gotFwdHost        string
		gotFwdProto       string
		gotFwdFor         string
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotModalboxHeader = r.Header.Get("X-Modalbox-Auth")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotCustom = r.Header.Get("X-Client-Trace")
		gotFwdHost = r.Header.Get("X-Forwarded-Host")
		gotFwdProto = r.Header.Get("X-Forwarded-Proto")
		gotFwdFor = r.Header.Get("X-Forwarded-For")
		w.Header().Set("X-Upstream", "ok")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer upstream.Close()

	store := newMemStore(&types.Box{
		Name:      "api",
		SandboxID: "sx-1",
		Status:    types.StatusRunning,
		TunnelURL: upstream.URL,
		AuthToken: "modal-secret-token-123",
	})

	srv, err := NewServer(ServerConfig{
		HubToken:   "hub-secret",
		Store:      store,
		Lifecycle:  &mockLifecycle{},
		HTTPClient: upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// A remote client authenticated via X-Modalbox-Auth: the hub credential is
	// stripped and the client Authorization is replaced by the box token.
	req := newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/m/api/foo/bar?bar=1&x=2", nil)
	req.RemoteAddr = "10.0.0.5:54321"
	req.Header.Set("Authorization", "Bearer client-token-must-not-leak")
	req.Header.Set("X-Modalbox-Auth", "hub-secret")
	req.Header.Set("X-Client-Trace", "trace-42")

	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if rr.Body.String() != "proxied-ok" {
		t.Fatalf("body = %q, want %q", rr.Body.String(), "proxied-ok")
	}
	if gotAuth != "Bearer modal-secret-token-123" {
		t.Fatalf("upstream Authorization = %q, want %q", gotAuth, "Bearer modal-secret-token-123")
	}
	if gotModalboxHeader != "" {
		t.Fatalf("upstream X-Modalbox-Auth = %q, want empty", gotModalboxHeader)
	}
	if gotPath != "/foo/bar" {
		t.Fatalf("upstream path = %q, want /foo/bar", gotPath)
	}
	if gotQuery != "bar=1&x=2" {
		t.Fatalf("upstream query = %q, want bar=1&x=2", gotQuery)
	}
	if gotCustom != "trace-42" {
		t.Fatalf("upstream X-Client-Trace = %q, want trace-42", gotCustom)
	}
	if gotFwdHost != "127.0.0.1:4321" {
		t.Fatalf("upstream X-Forwarded-Host = %q, want 127.0.0.1:4321", gotFwdHost)
	}
	if gotFwdProto != "http" {
		t.Fatalf("upstream X-Forwarded-Proto = %q, want http", gotFwdProto)
	}
	if gotFwdFor != "10.0.0.5" {
		t.Fatalf("upstream X-Forwarded-For = %q, want 10.0.0.5", gotFwdFor)
	}
}

func TestProxyWakeOnRequest_RetryAfter503(t *testing.T) {
	var woken atomic.Bool
	var attempts atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if !woken.Load() || n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("warming up"))
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-wake" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer upstream.Close()

	store := newMemStore(&types.Box{
		Name:      "api",
		SandboxID: "sx-wake",
		Status:    types.StatusRunning, // stale running state while Modal paused sandbox
		TunnelURL: upstream.URL,
		AuthToken: "tok-wake",
	})

	lc := &mockLifecycle{
		ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
			woken.Store(true)
			updated := cloneBox(box)
			updated.Status = types.StatusRunning
			return updated, nil
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:       store,
		Lifecycle:   lc,
		WakeTimeout: 5 * time.Second,
		HTTPClient:  upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	payload := `{"hello":"after-wake"}`
	req := newLocalRequest(http.MethodPost, "http://api.localhost:4321/echo", strings.NewReader(payload))
	req.Host = "api.localhost:4321"
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if rr.Body.String() != payload {
		t.Fatalf("body = %q, want %q", rr.Body.String(), payload)
	}
	if lc.EnsureCalls() != 1 {
		t.Fatalf("EnsureRunning calls = %d, want 1", lc.EnsureCalls())
	}
	if attempts.Load() < 3 {
		t.Fatalf("upstream attempts = %d, want >= 3", attempts.Load())
	}

	events, err := store.ListEvents(context.Background(), "api", 10)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) == 0 || events[0].Event != types.EventWoken {
		t.Fatalf("expected EventWoken logged, got %+v", events)
	}
}

func TestProxyWakeOnRequest_InitiallyPaused(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("awake"))
	}))
	defer upstream.Close()

	store := newMemStore(&types.Box{
		Name:          "gpu1",
		SandboxID:     "sb-old",
		EncryptedPort: 3773,
		Status:        types.StatusPaused,
		TunnelURL:     "",
		AuthToken:     "gpu-tok",
	})

	lc := &mockLifecycle{
		ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
			updated := cloneBox(box)
			updated.SandboxID = "sb-new"
			updated.Status = types.StatusRunning
			updated.TunnelURL = upstream.URL
			return updated, nil
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:      store,
		Lifecycle:  lc,
		HTTPClient: upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	req := newLocalRequest(http.MethodGet, "http://gpu1.localhost:4321/", nil)
	req.Host = "gpu1.localhost:4321"
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK || rr.Body.String() != "awake" {
		t.Fatalf("got status=%d body=%q, want 200 awake", rr.Code, rr.Body.String())
	}
	if lc.EnsureCalls() != 1 {
		t.Fatalf("EnsureRunning calls = %d, want 1", lc.EnsureCalls())
	}
	box, _ := store.GetBox(context.Background(), "gpu1")
	if box.Status != types.StatusRunning || box.SandboxID != "sb-new" || box.TunnelURL != upstream.URL {
		t.Fatalf("persisted box not updated: %+v", box)
	}
}

func TestProxyWebSocketBidirectionalAndWakeRetry(t *testing.T) {
	var woken atomic.Bool
	var dialAttempts atomic.Int32
	var upstreamAuth atomic.Value
	var upstreamSubproto atomic.Value
	var upstreamPath atomic.Value

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := dialAttempts.Add(1)
		if !woken.Load() || n < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("ws sandbox waking"))
			return
		}
		upstreamAuth.Store(r.Header.Get("Authorization"))
		upstreamPath.Store(r.URL.Path + "?" + r.URL.RawQuery)

		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
			Subprotocols:       []string{"chat.v1"},
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(-1)
		upstreamSubproto.Store(c.Subprotocol())

		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, data); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	store := newMemStore(&types.Box{
		Name:      "wsbox",
		SandboxID: "sx-ws",
		Status:    types.StatusRunning, // triggers 503 -> EnsureRunning -> retry
		TunnelURL: upstream.URL,
		AuthToken: "ws-secret-token",
	})

	lc := &mockLifecycle{
		ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
			woken.Store(true)
			updated := cloneBox(box)
			updated.Status = types.StatusRunning
			return updated, nil
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:       store,
		Lifecycle:   lc,
		WakeTimeout: 5 * time.Second,
		HTTPClient:  upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	proxyTS := httptest.NewServer(srv.Handler())
	defer proxyTS.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/m/wsbox/socket?room=42"
	clientConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"chat.v1", "fallback.v1"},
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer client-auth-must-be-scrubbed"},
		},
	})
	if err != nil {
		t.Fatalf("websocket.Dial through proxy failed: %v", err)
	}
	defer clientConn.CloseNow()
	clientConn.SetReadLimit(-1)

	if clientConn.Subprotocol() != "chat.v1" {
		t.Fatalf("client negotiated subprotocol = %q, want chat.v1", clientConn.Subprotocol())
	}
	if got := upstreamAuth.Load(); got != "Bearer ws-secret-token" {
		t.Fatalf("upstream auth = %v, want Bearer ws-secret-token", got)
	}
	if got := upstreamPath.Load(); got != "/socket?room=42" {
		t.Fatalf("upstream path = %v, want /socket?room=42", got)
	}
	if lc.EnsureCalls() != 1 {
		t.Fatalf("EnsureRunning calls = %d, want 1", lc.EnsureCalls())
	}

	// 1. Text frame echo
	if err := clientConn.Write(ctx, websocket.MessageText, []byte("hello modalbox ws")); err != nil {
		t.Fatalf("write text: %v", err)
	}
	typ, data, err := clientConn.Read(ctx)
	if err != nil {
		t.Fatalf("read text: %v", err)
	}
	if typ != websocket.MessageText || string(data) != "hello modalbox ws" {
		t.Fatalf("text echo got (%v, %q), want (MessageText, %q)", typ, string(data), "hello modalbox ws")
	}

	// 2. Large binary frame echo (> 64KB to verify read limit disabled)
	binPayload := bytes.Repeat([]byte{0x00, 0x01, 0xfe, 0xff}, 20000) // 80 KB
	if err := clientConn.Write(ctx, websocket.MessageBinary, binPayload); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	typ, data, err = clientConn.Read(ctx)
	if err != nil {
		t.Fatalf("read binary: %v", err)
	}
	if typ != websocket.MessageBinary || !bytes.Equal(data, binPayload) {
		t.Fatalf("binary echo mismatch: type=%v len=%d want len=%d", typ, len(data), len(binPayload))
	}

	// 3. Clean close
	if err := clientConn.Close(websocket.StatusNormalClosure, "bye"); err != nil {
		t.Fatalf("clean close failed: %v", err)
	}
}

func TestProxyWebSocketUpstreamClosePropagation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, _, _ = c.Read(r.Context())
		_ = c.Close(websocket.StatusGoingAway, "restarting sandbox")
	}))
	defer upstream.Close()

	store := newMemStore(&types.Box{
		Name:      "wsclose",
		SandboxID: "sx-wsclose",
		Status:    types.StatusRunning,
		TunnelURL: upstream.URL,
		AuthToken: "tok",
	})
	srv, err := NewServer(ServerConfig{
		Store:      store,
		Lifecycle:  &mockLifecycle{},
		HTTPClient: upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	proxyTS := httptest.NewServer(srv.Handler())
	defer proxyTS.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/m/wsclose/stream"
	clientConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer clientConn.CloseNow()

	if err := clientConn.Write(ctx, websocket.MessageText, []byte("trigger-close")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	_, _, err = clientConn.Read(ctx)
	if err == nil {
		t.Fatal("expected close error from upstream")
	}
	if status := websocket.CloseStatus(err); status != websocket.StatusGoingAway {
		t.Fatalf("CloseStatus = %v, want StatusGoingAway (%v); err=%v", status, websocket.StatusGoingAway, err)
	}
	if !strings.Contains(err.Error(), "restarting sandbox") {
		t.Fatalf("expected close reason 'restarting sandbox', got %v", err)
	}
}

func TestProxyWakeOnRequest_DialErrorUpdatesTunnelURL(t *testing.T) {
	// Grab and immediately close a local port to force a fast connection-refused dial error.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	newUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("recovered-on-new-tunnel"))
	}))
	defer newUpstream.Close()

	store := newMemStore(&types.Box{
		Name:      "gpu-recreate",
		SandboxID: "sb-old",
		Status:    types.StatusRunning,
		TunnelURL: "http://" + deadAddr,
		AuthToken: "tok",
	})
	lc := &mockLifecycle{
		ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
			updated := cloneBox(box)
			updated.SandboxID = "sb-new"
			updated.TunnelURL = newUpstream.URL
			updated.Status = types.StatusRunning
			return updated, nil
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:       store,
		Lifecycle:   lc,
		WakeTimeout: 5 * time.Second,
		HTTPClient:  newUpstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	req := newLocalRequest(http.MethodGet, "http://gpu-recreate.localhost:4321/check", nil)
	req.Host = "gpu-recreate.localhost:4321"
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK || rr.Body.String() != "recovered-on-new-tunnel" {
		t.Fatalf("got status=%d body=%q, want 200 recovered-on-new-tunnel", rr.Code, rr.Body.String())
	}
	if lc.EnsureCalls() != 1 {
		t.Fatalf("EnsureRunning calls = %d, want 1", lc.EnsureCalls())
	}
}

func TestHubAPI(t *testing.T) {
	store := newMemStore()
	lc := &mockLifecycle{}
	const token = "hub-secret-token-xyz"

	srv, err := NewServer(ServerConfig{
		HubToken:  token,
		Version:   "0.2.0-test",
		Store:     store,
		Lifecycle: lc,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// 1. Health endpoint works without auth
	req := newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/health", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", rr.Code)
	}
	var health types.HealthResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if health.Status != "ok" || health.Version != "0.2.0-test" {
		t.Fatalf("unexpected health: %+v", health)
	}

	// 2. Missing bearer token -> 401
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /boxes status = %d, want 401", rr.Code)
	}
	var apiErr types.APIError
	if err := json.Unmarshal(rr.Body.Bytes(), &apiErr); err != nil || apiErr.Error == "" {
		t.Fatalf("expected APIError JSON, got %q", rr.Body.String())
	}

	// 3. Wrong bearer token -> 401
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token /boxes status = %d, want 401", rr.Code)
	}

	// 4. Empty list returns [] (not null)
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list boxes status = %d, want 200", rr.Code)
	}
	if strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Fatalf("empty list body = %q, want []", rr.Body.String())
	}

	// Seed a box
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:      "api",
		SandboxID: "sx-api",
		Profile:   types.ProfileDev,
		Status:    types.StatusRunning,
		TunnelURL: "https://api.modal.host",
	})

	// 5. GET /api/v1/boxes/api -> 200
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes/api", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("get box status = %d, want 200", rr.Code)
	}
	var gotBox types.Box
	if err := json.Unmarshal(rr.Body.Bytes(), &gotBox); err != nil || gotBox.Name != "api" {
		t.Fatalf("unexpected get box: err=%v box=%+v", err, gotBox)
	}

	// 6. GET /api/v1/boxes/missing -> 404
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes/missing", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("missing box status = %d, want 404", rr.Code)
	}

	// 7. POST /api/v1/boxes/api/pause -> 200, updates store + logs EventPaused
	req = newLocalRequest(http.MethodPost, "http://127.0.0.1:4321/api/v1/boxes/api/pause", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("pause status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &gotBox); err != nil || gotBox.Status != types.StatusPaused {
		t.Fatalf("expected paused box, got %+v (err=%v)", gotBox, err)
	}
	if lc.PauseCalls() != 1 {
		t.Fatalf("PauseCalls = %d, want 1", lc.PauseCalls())
	}

	// 8. POST /api/v1/boxes/api/wake -> 200, updates store + logs EventWoken
	req = newLocalRequest(http.MethodPost, "http://127.0.0.1:4321/api/v1/boxes/api/wake", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("wake status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &gotBox); err != nil || gotBox.Status != types.StatusRunning {
		t.Fatalf("expected running box, got %+v (err=%v)", gotBox, err)
	}
	if lc.EnsureCalls() != 1 {
		t.Fatalf("EnsureCalls = %d, want 1", lc.EnsureCalls())
	}

	events, _ := store.ListEvents(context.Background(), "api", 10)
	if len(events) != 2 || events[0].Event != types.EventWoken || events[1].Event != types.EventPaused {
		t.Fatalf("unexpected audit events: %+v", events)
	}

	// 9. Method not allowed
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes/api/wake", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /wake status = %d, want 405", rr.Code)
	}
}

func TestListenAndServeGracefulShutdown(t *testing.T) {
	// Reserve an available local port briefly so we can pass a real addr.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srv, err := NewServer(ServerConfig{
		Addr:      addr,
		Store:     newMemStore(),
		Lifecycle: &mockLifecycle{},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe(ctx)
	}()

	// Wait for /api/v1/health to become ready.
	var resp *http.Response
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = http.Get("http://" + addr + "/api/v1/health")
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		cancel()
		t.Fatalf("server did not start: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("health status = %d, want 200", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ListenAndServe returned error on graceful shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ListenAndServe did not exit after context cancellation")
	}
}

func TestHubBoxSSHEndpoint(t *testing.T) {
	const hubToken = "hub-ssh-secret-token"

	t.Run("requires bearer auth and rejects untrusted origin before waking", func(t *testing.T) {
		store := newMemStore(&types.Box{
			Name:      "api",
			SandboxID: "sx-api",
			Status:    types.StatusPaused,
		})
		lc := &mockLifecycle{}
		srv, err := NewServer(ServerConfig{
			HubToken:        hubToken,
			TailscaleDomain: "my-tailnet.ts.net",
			Store:           store,
			Lifecycle:       lc,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		// Missing bearer token -> 401
		req := newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes/api/ssh", nil)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("missing token status = %d, want 401", rr.Code)
		}

		// Valid bearer token + untrusted browser Origin -> 403
		req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes/api/ssh", nil)
		req.Header.Set("Authorization", "Bearer "+hubToken)
		req.Header.Set("Origin", "https://evil.example.com")
		rr = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("evil origin status = %d, want 403; body=%s", rr.Code, rr.Body.String())
		}
		var apiErr types.APIError
		if err := json.Unmarshal(rr.Body.Bytes(), &apiErr); err != nil || apiErr.Error == "" {
			t.Fatalf("expected JSON APIError on 403, got %q", rr.Body.String())
		}

		if lc.EnsureCalls() != 0 {
			t.Fatalf("EnsureRunning called %d times on rejected requests, want 0", lc.EnsureCalls())
		}
		if lc.ExecCalls() != 0 {
			t.Fatalf("ExecStream called %d times on rejected requests, want 0", lc.ExecCalls())
		}
	})

	t.Run("auto-wakes paused box and streams binary ssh frames with clean stdin half-close", func(t *testing.T) {
		store := newMemStore(&types.Box{
			Name:      "devbox",
			SandboxID: "sx-devbox",
			Status:    types.StatusPaused,
		})

		var (
			gotCmd     []string
			cmdMu      sync.Mutex
			stdinEOFCh = make(chan struct{})
			waitDoneCh = make(chan time.Duration, 1)
		)

		lc := &mockLifecycle{
			ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
				updated := cloneBox(box)
				updated.Status = types.StatusRunning
				return updated, nil
			},
			execStreamF: func(_ context.Context, box *types.Box, cmd []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
				cmdMu.Lock()
				gotCmd = append([]string(nil), cmd...)
				cmdMu.Unlock()

				stdinR, stdinW := io.Pipe()
				stdoutR, stdoutW := io.Pipe()
				stderrR, stderrW := io.Pipe()

				// Flood stderr concurrently to prove server drains stderr without deadlocking.
				go func() {
					defer stderrW.Close()
					_, _ = stderrW.Write(bytes.Repeat([]byte("debug1: sshd noise\n"), 4000))
				}()

				// Full-duplex binary echo until stdin EOF (half-close).
				go func() {
					defer stdoutW.Close()
					_, _ = io.Copy(stdoutW, stdinR)
					close(stdinEOFCh)
				}()

				return &types.ExecPipes{
					Stdin:  stdinW,
					Stdout: stdoutR,
					Stderr: stderrR,
					WaitContextFunc: func(wctx context.Context) (int, error) {
						dl, ok := wctx.Deadline()
						if !ok {
							waitDoneCh <- -1
						} else {
							waitDoneCh <- time.Until(dl)
						}
						return 0, nil
					},
				}, nil
			},
		}

		srv, err := NewServer(ServerConfig{
			HubToken:  hubToken,
			Store:     store,
			Lifecycle: lc,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/boxes/modalbox-devbox/ssh"
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Authorization": []string{"Bearer " + hubToken},
			},
		})
		if err != nil {
			t.Fatalf("websocket.Dial hub ssh failed: %v", err)
		}
		defer conn.CloseNow()
		conn.SetReadLimit(-1)

		// Verify auto-wake and exact sshd command.
		if lc.EnsureCalls() != 1 {
			t.Fatalf("EnsureRunning calls = %d, want 1", lc.EnsureCalls())
		}
		cmdMu.Lock()
		cmdCopy := append([]string(nil), gotCmd...)
		cmdMu.Unlock()
		wantCmd := []string{"/usr/sbin/sshd", "-i", "-e"}
		if len(cmdCopy) != len(wantCmd) || cmdCopy[0] != wantCmd[0] || cmdCopy[1] != wantCmd[1] || cmdCopy[2] != wantCmd[2] {
			t.Fatalf("ExecStream cmd = %v, want %v", cmdCopy, wantCmd)
		}

		// Stream binary SSH/SFTP payload (>64KiB with NUL & arbitrary binary bytes).
		payload := make([]byte, 96*1024+137)
		for i := range payload {
			payload[i] = byte(i % 256)
		}
		// Ensure NUL bytes are present.
		payload[0] = 0x00
		payload[1] = 0xff
		payload[len(payload)-1] = 0x00

		writeDone := make(chan error, 1)
		go func() {
			writeDone <- conn.Write(ctx, websocket.MessageBinary, payload)
		}()

		var received bytes.Buffer
		for received.Len() < len(payload) {
			msgType, chunk, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("read echoed binary frame (got %d/%d bytes): %v", received.Len(), len(payload), err)
			}
			if msgType != websocket.MessageBinary {
				t.Fatalf("frame type = %v, want MessageBinary", msgType)
			}
			received.Write(chunk)
		}
		if err := <-writeDone; err != nil {
			t.Fatalf("write binary payload: %v", err)
		}
		if !bytes.Equal(received.Bytes(), payload) {
			t.Fatalf("echoed binary payload mismatch: len=%d want %d", received.Len(), len(payload))
		}

		// Close WebSocket cleanly and confirm server half-closes pipes.Stdin & calls WaitContext with bounded 5s deadline.
		if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
			t.Fatalf("close ws: %v", err)
		}

		select {
		case <-stdinEOFCh:
		case <-time.After(3 * time.Second):
			t.Fatal("pipes.Stdin was not closed after client WebSocket close")
		}

		select {
		case rem := <-waitDoneCh:
			if rem <= 0 || rem > sshTeardownTimeout+500*time.Millisecond {
				t.Fatalf("WaitContext deadline remaining = %v, want (0, %v]", rem, sshTeardownTimeout)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("pipes.WaitContext was not called during teardown")
		}
	})

	t.Run("remote stdout EOF closes websocket cleanly", func(t *testing.T) {
		store := newMemStore(&types.Box{
			Name:      "quick",
			SandboxID: "sx-quick",
			Status:    types.StatusRunning,
		})

		banner := []byte("SSH-2.0-OpenSSH_9.6\r\n\x00\x01\xfe\xff")
		lc := &mockLifecycle{
			execStreamF: func(_ context.Context, _ *types.Box, _ []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
				stdinR, stdinW := io.Pipe()
				stdoutR, stdoutW := io.Pipe()
				go func() {
					_, _ = io.Copy(io.Discard, stdinR)
				}()
				go func() {
					_, _ = stdoutW.Write(banner)
					_ = stdoutW.Close()
				}()
				return &types.ExecPipes{
					Stdin:  stdinW,
					Stdout: stdoutR,
					WaitContextFunc: func(_ context.Context) (int, error) {
						return 0, nil
					},
				}, nil
			},
		}

		srv, err := NewServer(ServerConfig{
			HubToken:  hubToken,
			Store:     store,
			Lifecycle: lc,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/boxes/quick/ssh"
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + hubToken}},
		})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer conn.CloseNow()

		msgType, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read banner: %v", err)
		}
		if msgType != websocket.MessageBinary || !bytes.Equal(data, banner) {
			t.Fatalf("got (%v, %x), want (MessageBinary, %x)", msgType, data, banner)
		}

		_, _, err = conn.Read(ctx)
		if status := websocket.CloseStatus(err); status != websocket.StatusNormalClosure {
			t.Fatalf("CloseStatus = %v (err=%v), want StatusNormalClosure", status, err)
		}
	})
}

func TestProxyWebSocketCSWSHProtection(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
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

	store := newMemStore(&types.Box{
		Name:      "wsguard",
		SandboxID: "sx-wsguard",
		Status:    types.StatusPaused, // paused so we can verify evil origins NEVER wake the box
		TunnelURL: upstream.URL,
		AuthToken: "tok",
	})
	lc := &mockLifecycle{}

	srv, err := NewServer(ServerConfig{
		TailscaleDomain: "my-tailnet.ts.net",
		Store:           store,
		Lifecycle:       lc,
		HTTPClient:      upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	proxyTS := httptest.NewServer(srv.Handler())
	defer proxyTS.Close()

	wsURL := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/m/wsguard/ws"

	disallowedOrigins := []string{
		"https://evil.example.com",
		"http://evil.localhost.attacker.com",
		"https://notmy-tailnet.ts.net",
		"https://api.my-tailnet.ts.net.evil.com",
		"null",
		"://invalid-origin",
	}
	for _, origin := range disallowedOrigins {
		t.Run("reject_"+origin, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
				HTTPHeader: http.Header{"Origin": []string{origin}},
			})
			if err == nil {
				t.Fatalf("expected dial with origin %q to fail", origin)
			}
			if resp == nil {
				t.Fatalf("expected HTTP response for origin %q, err=%v", origin, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("origin %q status = %d, want 403; body=%s", origin, resp.StatusCode, string(body))
			}
		})
	}

	if lc.EnsureCalls() != 0 {
		t.Fatalf("EnsureRunning called %d times on disallowed origins, want 0", lc.EnsureCalls())
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("upstream hit %d times on disallowed origins, want 0", upstreamHits.Load())
	}

	allowedOrigins := []string{
		"",
		"http://api.localhost:4321",
		"http://localhost:3000",
		"http://127.0.0.1:4321",
		"http://[::1]:4321",
		"https://api.my-tailnet.ts.net",
		"https://my-tailnet.ts.net",
	}
	for _, origin := range allowedOrigins {
		name := origin
		if name == "" {
			name = "empty"
		}
		t.Run("allow_"+name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			hdr := http.Header{}
			if origin != "" {
				hdr.Set("Origin", origin)
			}
			c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
				HTTPHeader: hdr,
			})
			if err != nil {
				t.Fatalf("expected origin %q to be allowed, dial err: %v", origin, err)
			}
			defer c.CloseNow()

			if err := c.Write(ctx, websocket.MessageText, []byte("ok")); err != nil {
				t.Fatalf("write: %v", err)
			}
			_, got, err := c.Read(ctx)
			if err != nil || string(got) != "ok" {
				t.Fatalf("read = (%q, %v), want (\"ok\", nil)", string(got), err)
			}
			_ = c.Close(websocket.StatusNormalClosure, "")
		})
	}

	t.Run("reject_dns_rebinding_same_host_on_proxy_and_hub_ssh", func(t *testing.T) {
		hubToken := "rebind-hub-token"
		rebindStore := newMemStore(&types.Box{
			Name:      "wsguard",
			SandboxID: "sx-rebind",
			Status:    types.StatusPaused,
			TunnelURL: upstream.URL,
			AuthToken: "tok",
		})
		rebindLC := &mockLifecycle{}

		// Test both with TailscaleDomain unset (most permissive mode) and set.
		for _, tsDomain := range []string{"", "my-tailnet.ts.net"} {
			rebindSrv, err := NewServer(ServerConfig{
				HubToken:        hubToken,
				TailscaleDomain: tsDomain,
				Store:           rebindStore,
				Lifecycle:       rebindLC,
				HTTPClient:      upstream.Client(),
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}

			// 1. /m/<box>/ws with matching DNS-rebound Host + Origin must be rejected with 403.
			reqProxy := newLocalRequest(http.MethodGet, "http://rebind.evil.com:4321/m/wsguard/ws", nil)
			reqProxy.Host = "rebind.evil.com:4321"
			reqProxy.Header.Set("Connection", "Upgrade")
			reqProxy.Header.Set("Upgrade", "websocket")
			reqProxy.Header.Set("Origin", "http://rebind.evil.com:4321")
			// Authenticate so the request reaches the Origin check: the
			// WebSocket Origin guard still applies to authenticated remote requests.
			reqProxy.Header.Set("X-Modalbox-Auth", hubToken)
			recProxy := httptest.NewRecorder()
			rebindSrv.Handler().ServeHTTP(recProxy, reqProxy)
			if recProxy.Code != http.StatusForbidden {
				t.Fatalf("tsDomain=%q /m/wsguard/ws DNS-rebind status = %d, want 403 (body=%s)", tsDomain, recProxy.Code, recProxy.Body.String())
			}

			// 2. /api/v1/boxes/<box>/ssh with valid HubToken + DNS-rebound Host + Origin must be rejected with 403.
			reqHubSSH := newLocalRequest(http.MethodGet, "http://rebind.evil.com:4321/api/v1/boxes/wsguard/ssh", nil)
			reqHubSSH.Host = "rebind.evil.com:4321"
			reqHubSSH.Header.Set("Authorization", "Bearer "+hubToken)
			reqHubSSH.Header.Set("Connection", "Upgrade")
			reqHubSSH.Header.Set("Upgrade", "websocket")
			reqHubSSH.Header.Set("Origin", "http://rebind.evil.com:4321")
			recHubSSH := httptest.NewRecorder()
			rebindSrv.Handler().ServeHTTP(recHubSSH, reqHubSSH)
			if recHubSSH.Code != http.StatusForbidden {
				t.Fatalf("tsDomain=%q /api/v1/boxes/wsguard/ssh DNS-rebind status = %d, want 403 (body=%s)", tsDomain, recHubSSH.Code, recHubSSH.Body.String())
			}
		}

		if rebindLC.EnsureCalls() != 0 {
			t.Fatalf("EnsureRunning called %d times on DNS-rebind attempts, want 0", rebindLC.EnsureCalls())
		}
	})

	t.Run("ts_net_same_host_fallback_when_tailscale_domain_unset", func(t *testing.T) {
		noDomainSrv, err := NewServer(ServerConfig{
			Store:     store,
			Lifecycle: lc,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		// Same-host >=3 label *.ts.net origin is allowed when tailscaleDomain is unset.
		reqOK := newLocalRequest(http.MethodGet, "https://api.my-tailnet.ts.net/ws", nil)
		reqOK.Host = "api.my-tailnet.ts.net"
		reqOK.Header.Set("Origin", "https://api.my-tailnet.ts.net")
		if !noDomainSrv.isAllowedOrigin(reqOK) {
			t.Fatal("expected same-host api.my-tailnet.ts.net origin to be allowed when tailscaleDomain is unset")
		}

		// Cross-host *.ts.net origin must be rejected when tailscaleDomain is unset.
		reqCross := newLocalRequest(http.MethodGet, "https://api.my-tailnet.ts.net/ws", nil)
		reqCross.Host = "api.my-tailnet.ts.net"
		reqCross.Header.Set("Origin", "https://attacker.other-tailnet.ts.net")
		if noDomainSrv.isAllowedOrigin(reqCross) {
			t.Fatal("expected cross-host *.ts.net origin to be rejected when tailscaleDomain is unset")
		}

		// Bare 2-label ts.net must be rejected.
		reqBare := newLocalRequest(http.MethodGet, "https://ts.net/ws", nil)
		reqBare.Host = "ts.net"
		reqBare.Header.Set("Origin", "https://ts.net")
		if noDomainSrv.isAllowedOrigin(reqBare) {
			t.Fatal("expected 2-label ts.net origin to be rejected")
		}
	})
}

type trackingBody struct {
	io.ReadCloser
	onClose func()
	once    sync.Once
}

func (b *trackingBody) Close() error {
	b.once.Do(b.onClose)
	return b.ReadCloser.Close()
}

type trackingRoundTripper struct {
	base   http.RoundTripper
	opened atomic.Int32
	closed atomic.Int32
}

func (rt *trackingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.Body != nil {
		rt.opened.Add(1)
		resp.Body = &trackingBody{
			ReadCloser: resp.Body,
			onClose: func() {
				rt.closed.Add(1)
			},
		}
	}
	return resp, nil
}

func TestProxyWebSocketResponseBodyClosedOnRetry(t *testing.T) {
	var attempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("warming up 503 body"))
			return
		}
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

	rt := &trackingRoundTripper{base: upstream.Client().Transport}
	httpClient := &http.Client{Transport: rt}

	store := newMemStore(&types.Box{
		Name:      "wsleak",
		SandboxID: "sx-wsleak",
		Status:    types.StatusRunning,
		TunnelURL: upstream.URL,
		AuthToken: "tok",
	})
	srv, err := NewServer(ServerConfig{
		Store:        store,
		Lifecycle:    &mockLifecycle{},
		WakeTimeout:  5 * time.Second,
		RetryTimeout: 5 * time.Second,
		HTTPClient:   httpClient,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	proxyTS := httptest.NewServer(srv.Handler())
	defer proxyTS.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/m/wsleak/ws"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil || string(data) != "ping" {
		t.Fatalf("read = (%q, %v), want ping", string(data), err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	if rt.opened.Load() != 2 {
		t.Fatalf("failed dial response bodies opened = %d, want 2", rt.opened.Load())
	}
	if rt.closed.Load() != rt.opened.Load() {
		t.Fatalf("failed dial response bodies closed = %d, opened = %d (body leak!)", rt.closed.Load(), rt.opened.Load())
	}
}

func TestProxySeparatedWakeAndRetryTimeouts(t *testing.T) {
	t.Run("initially paused slow wake exceeds retry timeout but fits wake timeout", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("slow-wake-ok"))
		}))
		defer upstream.Close()

		store := newMemStore(&types.Box{
			Name:          "slowbox",
			SandboxID:     "sx-slow",
			EncryptedPort: 3773,
			Status:        types.StatusPaused,
			TunnelURL:     "",
			AuthToken:     "tok",
		})

		var wakeBudget time.Duration
		lc := &mockLifecycle{
			ensureRunningF: func(ctx context.Context, box *types.Box) (*types.Box, error) {
				if dl, ok := ctx.Deadline(); ok {
					wakeBudget = time.Until(dl)
				}
				select {
				case <-time.After(200 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				updated := cloneBox(box)
				updated.Status = types.StatusRunning
				updated.TunnelURL = upstream.URL
				return updated, nil
			},
		}

		srv, err := NewServer(ServerConfig{
			Store:        store,
			Lifecycle:    lc,
			WakeTimeout:  1 * time.Second,
			RetryTimeout: 100 * time.Millisecond,
			HTTPClient:   upstream.Client(),
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		req := newLocalRequest(http.MethodGet, "http://slowbox.localhost:4321/", nil)
		req.Host = "slowbox.localhost:4321"
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)

		if rr.Code != http.StatusOK || rr.Body.String() != "slow-wake-ok" {
			t.Fatalf("got status=%d body=%q, want 200 slow-wake-ok", rr.Code, rr.Body.String())
		}
		if wakeBudget < 500*time.Millisecond {
			t.Fatalf("EnsureRunning context budget = %v, want ~1s (WakeTimeout, not RetryTimeout)", wakeBudget)
		}
	})

	t.Run("stale running box 503 triggers slow wake exceeding retry timeout then succeeds", func(t *testing.T) {
		var woken atomic.Bool
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !woken.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("paused"))
				return
			}
			if isWebSocketUpgrade(r) {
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
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("stale-wake-ok"))
		}))
		defer upstream.Close()

		// Test HTTP path.
		store := newMemStore(&types.Box{
			Name:      "stalehttp",
			SandboxID: "sx-stale",
			Status:    types.StatusRunning,
			TunnelURL: upstream.URL,
			AuthToken: "tok",
		})
		lc := &mockLifecycle{
			ensureRunningF: func(ctx context.Context, box *types.Box) (*types.Box, error) {
				select {
				case <-time.After(200 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				woken.Store(true)
				updated := cloneBox(box)
				updated.Status = types.StatusRunning
				return updated, nil
			},
		}
		srv, err := NewServer(ServerConfig{
			Store:        store,
			Lifecycle:    lc,
			WakeTimeout:  1 * time.Second,
			RetryTimeout: 100 * time.Millisecond,
			HTTPClient:   upstream.Client(),
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		req := newLocalRequest(http.MethodGet, "http://stalehttp.localhost:4321/ok", nil)
		req.Host = "stalehttp.localhost:4321"
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK || rr.Body.String() != "stale-wake-ok" {
			t.Fatalf("HTTP stale wake got status=%d body=%q, want 200 stale-wake-ok", rr.Code, rr.Body.String())
		}

		// Test WebSocket path with the same short RetryTimeout (100ms) and 200ms slow wake.
		woken.Store(false)
		proxyTS := httptest.NewServer(srv.Handler())
		defer proxyTS.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		wsURL := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/m/stalehttp/ws"
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("WS stale slow wake failed: %v", err)
		}
		defer conn.CloseNow()
		if err := conn.Write(ctx, websocket.MessageText, []byte("ws-ok")); err != nil {
			t.Fatalf("ws write: %v", err)
		}
		_, got, err := conn.Read(ctx)
		if err != nil || string(got) != "ws-ok" {
			t.Fatalf("ws read = (%q, %v), want ws-ok", string(got), err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	})
}

func TestProxyWebSocketStreamLargeBinaryPayload(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(-1)

		for {
			msgType, reader, err := c.Reader(r.Context())
			if err != nil {
				return
			}
			writer, err := c.Writer(r.Context(), msgType)
			if err != nil {
				return
			}
			if _, err := io.Copy(writer, reader); err != nil {
				_ = writer.Close()
				return
			}
			if err := writer.Close(); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	store := newMemStore(&types.Box{
		Name:      "bigws",
		SandboxID: "sx-bigws",
		Status:    types.StatusRunning,
		TunnelURL: upstream.URL,
		AuthToken: "tok",
	})
	srv, err := NewServer(ServerConfig{
		Store:      store,
		Lifecycle:  &mockLifecycle{},
		HTTPClient: upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	proxyTS := httptest.NewServer(srv.Handler())
	defer proxyTS.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/m/bigws/stream"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(-1)

	// 256 KiB (> 128 KiB and spans 8 pooled 32 KiB chunks) with NUL and full byte range.
	payload := make([]byte, 256*1024+77)
	for i := range payload {
		payload[i] = byte((i*31 + 7) % 256)
	}

	if err := conn.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("write large binary message: %v", err)
	}

	msgType, reader, err := conn.Reader(ctx)
	if err != nil {
		t.Fatalf("Reader: %v", err)
	}
	if msgType != websocket.MessageBinary {
		t.Fatalf("msgType = %v, want MessageBinary", msgType)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("large binary payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func TestBoxPortProxyURL(t *testing.T) {
	tests := []struct {
		name string
		box  string
		port int
		cfg  *types.Config
		want string
	}{
		{
			name: "explicit port 3773 maps to <box>-3773 (local)",
			box:  "app",
			port: 3773,
			cfg:  &types.Config{ProxyAddr: "127.0.0.1:4321"},
			want: "http://app-3773.localhost:4321",
		},
		{
			name: "zero port delegates to BoxProxyURL (tailscale)",
			box:  "app",
			port: 0,
			cfg:  &types.Config{TailscaleDomain: "my-tailnet.ts.net"},
			want: "https://app.my-tailnet.ts.net",
		},
		{
			name: "negative port delegates to BoxProxyURL",
			box:  "app",
			port: -1,
			cfg:  nil,
			want: "http://app.localhost:4321",
		},
		{
			name: "extra port local default proxy addr",
			box:  "app",
			port: 3000,
			cfg:  nil,
			want: "http://app-3000.localhost:4321",
		},
		{
			name: "extra port local custom proxy port",
			box:  "app",
			port: 8000,
			cfg:  &types.Config{ProxyAddr: "127.0.0.1:9090"},
			want: "http://app-8000.localhost:9090",
		},
		{
			name: "extra port tailscale domain",
			box:  "app",
			port: 3000,
			cfg:  &types.Config{TailscaleDomain: "macmini.tail123.ts.net.", ProxyAddr: "127.0.0.1:4321"},
			want: "https://app-3000.macmini.tail123.ts.net",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BoxPortProxyURL(tc.box, tc.port, tc.cfg); got != tc.want {
				t.Fatalf("BoxPortProxyURL(%q, %d) = %q, want %q", tc.box, tc.port, got, tc.want)
			}
		})
	}
}

func TestResolveBoxPortFromRequest(t *testing.T) {
	tests := []struct {
		name            string
		rawURL          string
		host            string
		tailscaleDomain string
		wantBox         string
		wantPort        int
		wantPath        string
		wantOK          bool
	}{
		{
			name:     "path prefix with port and subpath",
			rawURL:   "http://127.0.0.1:4321/m/app:3000/api/items?page=2",
			host:     "127.0.0.1:4321",
			wantBox:  "app",
			wantPort: 3000,
			wantPath: "/api/items",
			wantOK:   true,
		},
		{
			name:     "path prefix with port and bare root",
			rawURL:   "http://127.0.0.1:4321/m/app:8888",
			host:     "127.0.0.1:4321",
			wantBox:  "app",
			wantPort: 8888,
			wantPath: "/",
			wantOK:   true,
		},
		{
			name:     "path prefix without port",
			rawURL:   "http://127.0.0.1:4321/m/app/health",
			host:     "127.0.0.1:4321",
			wantBox:  "app",
			wantPort: 0,
			wantPath: "/health",
			wantOK:   true,
		},
		{
			name:   "path prefix with zero port rejected",
			rawURL: "http://127.0.0.1:4321/m/app:0/api",
			host:   "127.0.0.1:4321",
			wantOK: false,
		},
		{
			name:   "path prefix with out-of-range port rejected",
			rawURL: "http://127.0.0.1:4321/m/app:65536/api",
			host:   "127.0.0.1:4321",
			wantOK: false,
		},
		{
			name:   "path prefix with non-numeric port rejected",
			rawURL: "http://127.0.0.1:4321/m/app:http/api",
			host:   "127.0.0.1:4321",
			wantOK: false,
		},
		{
			name:     "host header with port suffix returns full label and port 0 for disambiguation",
			rawURL:   "http://app-3000.localhost:4321/v1/test",
			host:     "app-3000.localhost:4321",
			wantBox:  "app-3000",
			wantPort: 0,
			wantPath: "/v1/test",
			wantOK:   true,
		},
		{
			name:            "tailscale host header with port suffix returns full label and port 0",
			rawURL:          "https://app-3000.my-tailnet.ts.net/dashboard",
			host:            "app-3000.my-tailnet.ts.net",
			tailscaleDomain: "my-tailnet.ts.net",
			wantBox:         "app-3000",
			wantPort:        0,
			wantPath:        "/dashboard",
			wantOK:          true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := newLocalRequest(http.MethodGet, tc.rawURL, nil)
			if tc.host != "" {
				req.Host = tc.host
			}
			gotBox, gotPort, gotPath, gotOK := ResolveBoxPortFromRequest(req, tc.tailscaleDomain)
			if gotBox != tc.wantBox || gotPort != tc.wantPort || gotPath != tc.wantPath || gotOK != tc.wantOK {
				t.Fatalf("ResolveBoxPortFromRequest() = (%q, %d, %q, %v), want (%q, %d, %q, %v)",
					gotBox, gotPort, gotPath, gotOK, tc.wantBox, tc.wantPort, tc.wantPath, tc.wantOK)
			}
		})
	}
}

func TestProxyMultiPortRoutingAuthAndDisambiguation(t *testing.T) {
	var (
		mu              sync.Mutex
		primaryAuth     string
		primaryPath     string
		previewAuth     string
		previewPath     string
		previewQuery    string
		previewModalHdr string
		app2026Auth     string
		app2026Path     string
	)

	primaryUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		primaryAuth = r.Header.Get("Authorization")
		primaryPath = r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("primary-3773"))
	}))
	defer primaryUpstream.Close()

	preview3000Upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		previewAuth = r.Header.Get("Authorization")
		previewPath = r.URL.Path
		previewQuery = r.URL.RawQuery
		previewModalHdr = r.Header.Get("X-Modalbox-Auth")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("preview-3000"))
	}))
	defer preview3000Upstream.Close()

	app2026Upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		app2026Auth = r.Header.Get("Authorization")
		app2026Path = r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("box-app-2026"))
	}))
	defer app2026Upstream.Close()

	store := newMemStore(
		&types.Box{
			Name:          "app",
			SandboxID:     "sx-app",
			Status:        types.StatusRunning,
			EncryptedPort: 3773,
			ExtraPorts:    []int{3000},
			TunnelURL:     primaryUpstream.URL,
			TunnelURLs: map[int]string{
				3773: primaryUpstream.URL,
				3000: preview3000Upstream.URL,
			},
			AuthToken: "modalbox-primary-secret",
		},
		&types.Box{
			Name:          "app-2026",
			SandboxID:     "sx-app-2026",
			Status:        types.StatusRunning,
			EncryptedPort: 3773,
			TunnelURL:     app2026Upstream.URL,
			AuthToken:     "modalbox-app2026-secret",
		},
		&types.Box{
			Name:          "noprimary",
			SandboxID:     "sx-noprimary",
			Status:        types.StatusRunning,
			EncryptedPort: 0,
			ExtraPorts:    []int{3000},
			TunnelURLs: map[int]string{
				3000: preview3000Upstream.URL,
			},
			AuthToken: "modalbox-noprimary-secret",
		},
	)

	srv, err := NewServer(ServerConfig{
		TailscaleDomain: "my-tailnet.ts.net",
		Store:           store,
		Lifecycle:       &mockLifecycle{},
		HTTPClient:      primaryUpstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// 1. Primary port 3773 strips client Authorization and injects box.AuthToken.
	req := newLocalRequest(http.MethodGet, "http://app.localhost:4321/t3", nil)
	req.Host = "app.localhost:4321"
	req.Header.Set("Authorization", "Bearer client-token-must-be-replaced")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "primary-3773" {
		t.Fatalf("primary port got status=%d body=%q, want 200 primary-3773", rr.Code, rr.Body.String())
	}
	mu.Lock()
	gotPrimaryAuth, gotPrimaryPath := primaryAuth, primaryPath
	mu.Unlock()
	if gotPrimaryAuth != "Bearer modalbox-primary-secret" || gotPrimaryPath != "/t3" {
		t.Fatalf("primary upstream got auth=%q path=%q, want Bearer modalbox-primary-secret /t3", gotPrimaryAuth, gotPrimaryPath)
	}

	// 2. Host routing <box>-3000.localhost:4321 preserves client Authorization and never injects box.AuthToken.
	req = newLocalRequest(http.MethodGet, "http://app-3000.localhost:4321/api/items?limit=10", nil)
	req.Host = "app-3000.localhost:4321"
	req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	req.Header.Set("X-Modalbox-Auth", "must-strip")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "preview-3000" {
		t.Fatalf("host preview port got status=%d body=%q, want 200 preview-3000", rr.Code, rr.Body.String())
	}
	mu.Lock()
	gotPreviewAuth, gotPreviewPath, gotPreviewQuery, gotModalHdr := previewAuth, previewPath, previewQuery, previewModalHdr
	mu.Unlock()
	if gotPreviewAuth != "Basic dXNlcjpwYXNz" {
		t.Fatalf("preview upstream Authorization = %q, want Basic dXNlcjpwYXNz", gotPreviewAuth)
	}
	if gotModalHdr != "" {
		t.Fatalf("preview upstream X-Modalbox-Auth = %q, want empty", gotModalHdr)
	}
	if gotPreviewPath != "/api/items" || gotPreviewQuery != "limit=10" {
		t.Fatalf("preview upstream path/query = (%q, %q), want (/api/items, limit=10)", gotPreviewPath, gotPreviewQuery)
	}

	// 3. Path routing /m/<box>:3000/api without client Authorization sends NO Authorization header (does NOT leak box.AuthToken).
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/m/app:3000/api?v=2", nil)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "preview-3000" {
		t.Fatalf("path preview port got status=%d body=%q, want 200 preview-3000", rr.Code, rr.Body.String())
	}
	mu.Lock()
	gotPreviewAuth, gotPreviewPath, gotPreviewQuery = previewAuth, previewPath, previewQuery
	mu.Unlock()
	if gotPreviewAuth != "" {
		t.Fatalf("preview upstream without client auth got Authorization = %q, want empty", gotPreviewAuth)
	}
	if gotPreviewPath != "/api" || gotPreviewQuery != "v=2" {
		t.Fatalf("path preview upstream got (%q, %q), want (/api, v=2)", gotPreviewPath, gotPreviewQuery)
	}

	// 4. Explicit /m/<box>:3773/api targeting primary port STILL strips client auth & injects box.AuthToken.
	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/m/app:3773/primary-explicit", nil)
	req.Header.Set("Authorization", "Bearer user-should-be-stripped")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "primary-3773" {
		t.Fatalf("explicit primary path got status=%d body=%q, want 200 primary-3773", rr.Code, rr.Body.String())
	}
	mu.Lock()
	gotPrimaryAuth, gotPrimaryPath = primaryAuth, primaryPath
	mu.Unlock()
	if gotPrimaryAuth != "Bearer modalbox-primary-secret" || gotPrimaryPath != "/primary-explicit" {
		t.Fatalf("explicit primary upstream got auth=%q path=%q", gotPrimaryAuth, gotPrimaryPath)
	}

	// 5. Hyphenated box name disambiguation: real box "app-2026" still matches first on its default port!
	req = newLocalRequest(http.MethodGet, "http://app-2026.localhost:4321/hello", nil)
	req.Host = "app-2026.localhost:4321"
	req.Header.Set("Authorization", "Bearer client-ignored")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "box-app-2026" {
		t.Fatalf("app-2026 got status=%d body=%q, want 200 box-app-2026", rr.Code, rr.Body.String())
	}
	mu.Lock()
	gotApp2026Auth, gotApp2026Path := app2026Auth, app2026Path
	mu.Unlock()
	if gotApp2026Auth != "Bearer modalbox-app2026-secret" || gotApp2026Path != "/hello" {
		t.Fatalf("app-2026 upstream got auth=%q path=%q", gotApp2026Auth, gotApp2026Path)
	}

	// 6. Unexposed port returns 404 (both host suffix and path prefix).
	req = newLocalRequest(http.MethodGet, "http://app-9999.localhost:4321/", nil)
	req.Host = "app-9999.localhost:4321"
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unexposed host port app-9999 status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}

	req = newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/m/app:9999/api", nil)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unexposed path port /m/app:9999 status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}

	// 7. Box with EncryptedPort=0 and ExtraPorts=[3000] proxies :3000 without leaking box.AuthToken.
	req = newLocalRequest(http.MethodGet, "http://noprimary-3000.localhost:4321/preview", nil)
	req.Host = "noprimary-3000.localhost:4321"
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "preview-3000" {
		t.Fatalf("noprimary preview port got status=%d body=%q, want 200 preview-3000", rr.Code, rr.Body.String())
	}
	mu.Lock()
	gotPreviewAuth, gotPreviewPath = previewAuth, previewPath
	mu.Unlock()
	if gotPreviewAuth != "" || gotPreviewPath != "/preview" {
		t.Fatalf("noprimary preview upstream got auth=%q path=%q, want empty auth and /preview", gotPreviewAuth, gotPreviewPath)
	}
}

func TestProxyMultiPortWakePausedBox(t *testing.T) {
	previewUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer jupyter-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("woke-preview-8888"))
	}))
	defer previewUpstream.Close()

	store := newMemStore(&types.Box{
		Name:          "ml",
		SandboxID:     "sx-ml",
		Status:        types.StatusPaused,
		EncryptedPort: 3773,
		ExtraPorts:    []int{8888},
		AuthToken:     "modalbox-internal-tok",
	})

	lc := &mockLifecycle{
		ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
			updated := cloneBox(box)
			updated.Status = types.StatusRunning
			updated.TunnelURL = "https://primary.unused.local"
			updated.TunnelURLs = map[int]string{
				3773: "https://primary.unused.local",
				8888: previewUpstream.URL,
			}
			return updated, nil
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:      store,
		Lifecycle:  lc,
		HTTPClient: previewUpstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	req := newLocalRequest(http.MethodGet, "http://ml-8888.localhost:4321/lab", nil)
	req.Host = "ml-8888.localhost:4321"
	req.Header.Set("Authorization", "Bearer jupyter-token")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK || rr.Body.String() != "woke-preview-8888" {
		t.Fatalf("paused preview wake got status=%d body=%q, want 200 woke-preview-8888", rr.Code, rr.Body.String())
	}
	if lc.EnsureCalls() != 1 {
		t.Fatalf("EnsureRunning calls = %d, want 1", lc.EnsureCalls())
	}
}

func TestProxyWebSocketExtraPreviewPort(t *testing.T) {
	var upstreamAuth atomic.Value
	var upstreamPath atomic.Value

	previewWSUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamAuth.Store(r.Header.Get("Authorization"))
		upstreamPath.Store(r.URL.Path)

		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(-1)

		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, data); err != nil {
				return
			}
		}
	}))
	defer previewWSUpstream.Close()

	store := newMemStore(&types.Box{
		Name:          "app",
		SandboxID:     "sx-app",
		Status:        types.StatusRunning,
		EncryptedPort: 3773,
		ExtraPorts:    []int{3000},
		TunnelURL:     "http://127.0.0.1:1", // unused primary
		TunnelURLs: map[int]string{
			3773: "http://127.0.0.1:1",
			3000: previewWSUpstream.URL,
		},
		AuthToken: "modalbox-primary-secret-must-not-leak",
	})

	srv, err := NewServer(ServerConfig{
		Store:      store,
		Lifecycle:  &mockLifecycle{},
		HTTPClient: previewWSUpstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	proxyTS := httptest.NewServer(srv.Handler())
	defer proxyTS.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Disallowed browser Origin is still blocked on extra preview port WebSockets (CSWSH protection).
	wsHostURL := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/ws"
	_, resp, err := websocket.Dial(ctx, wsHostURL, &websocket.DialOptions{
		Host: "app-3000.localhost:4321",
		HTTPHeader: http.Header{
			"Origin": []string{"https://evil.example.com"},
		},
	})
	if err == nil {
		t.Fatal("expected evil Origin on preview WS port to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Origin on preview WS status = %v (err=%v), want 403", resp, err)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}

	// 2. Host-routed ws://app-3000.localhost:4321/ws succeeds and preserves client Authorization.
	conn, _, err := websocket.Dial(ctx, wsHostURL, &websocket.DialOptions{
		Host: "app-3000.localhost:4321",
		HTTPHeader: http.Header{
			"Origin":        []string{"http://app-3000.localhost:4321"},
			"Authorization": []string{"Bearer user-ws-jwt"},
		},
	})
	if err != nil {
		t.Fatalf("preview WS dial failed: %v", err)
	}
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageText, []byte("hello-port-3000")); err != nil {
		t.Fatalf("ws write: %v", err)
	}
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	if typ != websocket.MessageText || string(data) != "hello-port-3000" {
		t.Fatalf("ws echo = (%v, %q), want (MessageText, hello-port-3000)", typ, string(data))
	}
	if got := upstreamAuth.Load(); got != "Bearer user-ws-jwt" {
		t.Fatalf("preview WS upstream Authorization = %v, want Bearer user-ws-jwt", got)
	}
	if got := upstreamPath.Load(); got != "/ws" {
		t.Fatalf("preview WS upstream path = %v, want /ws", got)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func TestHubAPIDoesNotLeakAuthToken(t *testing.T) {
	const (
		hubToken  = "hub-secret-token-xyz"
		boxSecret = "box-bearer-secret-must-never-leak-777"
	)

	store := newMemStore(&types.Box{
		Name:          "api",
		SandboxID:     "sx-api-1",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		EncryptedPort: 3773,
		TunnelURL:     "https://api.modal.host",
		AuthToken:     boxSecret,
		Services:      []string{"t3"},
		Status:        types.StatusRunning,
		CreatedAt:     time.Now().UTC(),
		LastActiveAt:  time.Now().UTC(),
	})
	lc := &mockLifecycle{}

	srv, err := NewServer(ServerConfig{
		HubToken:  hubToken,
		Version:   "0.2.0-test",
		Store:     store,
		Lifecycle: lc,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	endpoints := []struct {
		name   string
		method string
		path   string
		isList bool
	}{
		{name: "list boxes", method: http.MethodGet, path: "/api/v1/boxes", isList: true},
		{name: "get box", method: http.MethodGet, path: "/api/v1/boxes/api"},
		{name: "pause box", method: http.MethodPost, path: "/api/v1/boxes/api/pause"},
		{name: "wake box", method: http.MethodPost, path: "/api/v1/boxes/api/wake"},
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			req := newLocalRequest(ep.method, "http://127.0.0.1:4321"+ep.path, nil)
			req.Header.Set("Authorization", "Bearer "+hubToken)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("%s %s status = %d, want 200; body=%s", ep.method, ep.path, rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			if strings.Contains(body, "auth_token") || strings.Contains(body, boxSecret) {
				t.Fatalf("%s %s leaked auth_token in response:\n%s", ep.method, ep.path, body)
			}

			if ep.isList {
				var items []map[string]any
				if err := json.Unmarshal(rr.Body.Bytes(), &items); err != nil {
					t.Fatalf("unmarshal list: %v", err)
				}
				if len(items) != 1 {
					t.Fatalf("len(items) = %d, want 1", len(items))
				}
				if _, ok := items[0]["auth_token"]; ok {
					t.Fatalf("list response contains auth_token key: %v", items[0])
				}
			} else {
				var item map[string]any
				if err := json.Unmarshal(rr.Body.Bytes(), &item); err != nil {
					t.Fatalf("unmarshal box: %v", err)
				}
				if _, ok := item["auth_token"]; ok {
					t.Fatalf("box response contains auth_token key: %v", item)
				}
			}
		})
	}

	// Ensure pause/wake preserved AuthToken in the store for server-side proxy injection.
	stored, err := store.GetBox(context.Background(), "api")
	if err != nil {
		t.Fatalf("store.GetBox: %v", err)
	}
	if stored.AuthToken != boxSecret {
		t.Fatalf("stored AuthToken = %q, want %q", stored.AuthToken, boxSecret)
	}
}
