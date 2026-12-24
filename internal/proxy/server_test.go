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

// newLocalRequest builds a request that the hub classifies as local: it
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

func TestNonAPIRoutesReturn404(t *testing.T) {
	store := newMemStore(&types.Box{
		Name:      "api",
		SandboxID: "sx-api",
		Status:    types.StatusRunning,
		TunnelURL: "https://api.modal.host",
	})
	lc := &mockLifecycle{}
	srv, err := NewServer(ServerConfig{
		HubToken:  "hub-tok",
		Store:     store,
		Lifecycle: lc,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	paths := []struct {
		target string
		host   string
	}{
		{"http://127.0.0.1:4321/", "127.0.0.1:4321"},
		{"http://127.0.0.1:4321/m/api/", "127.0.0.1:4321"},
		{"http://api.localhost:4321/", "api.localhost:4321"},
		{"http://api.my-tailnet.ts.net/", "api.my-tailnet.ts.net"},
		{"http://127.0.0.1:4321/__modalbox/login", "127.0.0.1:4321"},
		{"http://127.0.0.1:4321/api/v1/unknown", "127.0.0.1:4321"},
	}
	for _, tc := range paths {
		req := newLocalRequest(http.MethodGet, tc.target, nil)
		req.Host = tc.host
		req.Header.Set("Authorization", "Bearer hub-tok")
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s (Host=%s): status = %d, want 404 (body=%s)", tc.target, tc.host, rr.Code, rr.Body.String())
		}
		var apiErr types.APIError
		if err := json.Unmarshal(rr.Body.Bytes(), &apiErr); err != nil || apiErr.Error == "" {
			t.Fatalf("%s: expected JSON APIError on 404, got %q", tc.target, rr.Body.String())
		}
	}
	if lc.EnsureCalls() != 0 {
		t.Fatalf("EnsureRunning called %d times on 404 routes, want 0", lc.EnsureCalls())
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
			HubToken:  hubToken,
			Store:     store,
			Lifecycle: lc,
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

func TestHubSSHOriginProtection(t *testing.T) {
	const hubToken = "origin-test-token"
	store := newMemStore(&types.Box{
		Name:      "wsguard",
		SandboxID: "sx-wsguard",
		Status:    types.StatusPaused, // paused so we can verify evil origins NEVER wake the box
	})
	lc := &mockLifecycle{}
	srv, err := NewServer(ServerConfig{
		HubToken:  hubToken,
		Store:     store,
		Lifecycle: lc,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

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
			req := newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes/wsguard/ssh", nil)
			req.Header.Set("Authorization", "Bearer "+hubToken)
			req.Header.Set("Origin", origin)
			rr := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("origin %q status = %d, want 403; body=%s", origin, rr.Code, rr.Body.String())
			}
		})
	}

	// DNS rebinding: matching Host + Origin on an attacker domain must be rejected with 403.
	reqRebind := newLocalRequest(http.MethodGet, "http://rebind.evil.com:4321/api/v1/boxes/wsguard/ssh", nil)
	reqRebind.Host = "rebind.evil.com:4321"
	reqRebind.Header.Set("Authorization", "Bearer "+hubToken)
	reqRebind.Header.Set("Origin", "http://rebind.evil.com:4321")
	rrRebind := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrRebind, reqRebind)
	if rrRebind.Code != http.StatusForbidden {
		t.Fatalf("DNS-rebind status = %d, want 403 (body=%s)", rrRebind.Code, rrRebind.Body.String())
	}

	if lc.EnsureCalls() != 0 {
		t.Fatalf("EnsureRunning called %d times on disallowed origins, want 0", lc.EnsureCalls())
	}

	allowedOrigins := []string{
		"",
		"http://localhost:3000",
		"http://api.localhost:4321",
		"http://127.0.0.1:4321",
		"http://[::1]:4321",
	}
	for _, origin := range allowedOrigins {
		req := newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes/wsguard/ssh", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if !srv.isAllowedOrigin(req) {
			t.Errorf("expected origin %q to be allowed", origin)
		}
	}

	// Same-host >=3 label *.ts.net origin is allowed.
	reqOK := newLocalRequest(http.MethodGet, "https://hub.my-tailnet.ts.net/api/v1/boxes/wsguard/ssh", nil)
	reqOK.Host = "hub.my-tailnet.ts.net"
	reqOK.Header.Set("Origin", "https://hub.my-tailnet.ts.net")
	if !srv.isAllowedOrigin(reqOK) {
		t.Fatal("expected same-host hub.my-tailnet.ts.net origin to be allowed")
	}

	// Cross-host *.ts.net origin must be rejected.
	reqCross := newLocalRequest(http.MethodGet, "https://hub.my-tailnet.ts.net/api/v1/boxes/wsguard/ssh", nil)
	reqCross.Host = "hub.my-tailnet.ts.net"
	reqCross.Header.Set("Origin", "https://attacker.other-tailnet.ts.net")
	if srv.isAllowedOrigin(reqCross) {
		t.Fatal("expected cross-host *.ts.net origin to be rejected")
	}

	// Bare 2-label ts.net must be rejected.
	reqBare := newLocalRequest(http.MethodGet, "https://ts.net/api/v1/boxes/wsguard/ssh", nil)
	reqBare.Host = "ts.net"
	reqBare.Header.Set("Origin", "https://ts.net")
	if srv.isAllowedOrigin(reqBare) {
		t.Fatal("expected 2-label ts.net origin to be rejected")
	}
}
