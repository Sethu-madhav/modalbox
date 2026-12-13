package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"modalbox/internal/types"
)

// --- Mocks ---

type memStore struct {
	mu     sync.Mutex
	boxes  map[string]*types.Box
	events []*types.Event
	nextID int64
}

func newMemStore() *memStore {
	return &memStore{boxes: make(map[string]*types.Box)}
}

func cloneBox(b *types.Box) *types.Box {
	if b == nil {
		return nil
	}
	cp := *b
	if b.Services != nil {
		cp.Services = append([]string(nil), b.Services...)
	}
	return &cp
}

func (s *memStore) CreateBox(_ context.Context, box *types.Box) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.boxes[box.Name]; ok {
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

func (s *memStore) UpdateBoxStatus(_ context.Context, name string, status types.BoxStatus, lastActive time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boxes[name]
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
	createdOpts    []types.CreateOpts
	ensureCalls    int
	pauseCalls     int
	refreshCalls   int
	terminateCalls int
	terminated     []*types.Box
	terminateF     func(ctx context.Context, box *types.Box) error
	ensureRunningF func(ctx context.Context, box *types.Box) (*types.Box, error)
	execStreamF    func(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error)
	refreshStatus  types.BoxStatus
	execCmds       [][]string
	execOpts       []*types.ExecOpts
	execStdout     string
	execStderr     string
	execExitCode   int
}

func (m *mockLifecycle) Create(_ context.Context, opts types.CreateOpts) (*types.Box, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createdOpts = append(m.createdOpts, opts)
	rt := types.RuntimeVM
	if opts.Profile == types.ProfileLite || opts.Profile == types.ProfileGPU {
		rt = types.RuntimeGVisor
	}
	now := time.Now().UTC()
	return &types.Box{
		Name:          opts.Name,
		SandboxID:     "sx-" + opts.Name,
		Profile:       opts.Profile,
		Runtime:       rt,
		GPU:           opts.GPU,
		IdleSecs:      opts.IdleSecs,
		EncryptedPort: types.DefaultEncryptedPort,
		TunnelURL:     "https://" + opts.Name + ".modal.host",
		AuthToken:     "tok-" + opts.Name,
		Services:      opts.Services,
		Status:        types.StatusRunning,
		CreatedAt:     now,
		LastActiveAt:  now,
	}, nil
}

func (m *mockLifecycle) EnsureRunning(ctx context.Context, box *types.Box) (*types.Box, error) {
	m.mu.Lock()
	m.ensureCalls++
	fn := m.ensureRunningF
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, box)
	}
	cp := cloneBox(box)
	cp.Status = types.StatusRunning
	cp.LastActiveAt = time.Now().UTC()
	return cp, nil
}

func (m *mockLifecycle) Pause(_ context.Context, box *types.Box) (*types.Box, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pauseCalls++
	cp := cloneBox(box)
	cp.Status = types.StatusPaused
	return cp, nil
}

func (m *mockLifecycle) Terminate(ctx context.Context, box *types.Box) error {
	m.mu.Lock()
	m.terminateCalls++
	m.terminated = append(m.terminated, cloneBox(box))
	fn := m.terminateF
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, box)
	}
	return nil
}

func (m *mockLifecycle) ExecStream(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
	m.mu.Lock()
	m.execCmds = append(m.execCmds, append([]string(nil), cmd...))
	if opts != nil {
		cp := *opts
		m.execOpts = append(m.execOpts, &cp)
	} else {
		m.execOpts = append(m.execOpts, nil)
	}
	fn := m.execStreamF
	stdout := m.execStdout
	stderr := m.execStderr
	exitCode := m.execExitCode
	m.mu.Unlock()

	if fn != nil {
		return fn(ctx, box, cmd, opts)
	}

	return &types.ExecPipes{
		Stdin:  nopWriteCloser{},
		Stdout: io.NopCloser(strings.NewReader(stdout)),
		Stderr: io.NopCloser(strings.NewReader(stderr)),
		WaitContextFunc: func(_ context.Context) (int, error) {
			return exitCode, nil
		},
	}, nil
}

func (m *mockLifecycle) RefreshStatus(_ context.Context, box *types.Box) (types.BoxStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshCalls++
	if m.refreshStatus != "" {
		return m.refreshStatus, nil
	}
	return box.Status, nil
}

func (m *mockLifecycle) TunnelURL(_ context.Context, box *types.Box) (string, error) {
	return box.TunnelURL, nil
}

func (m *mockLifecycle) CheckAuth(_ context.Context) error { return nil }

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

// --- Helper for decoding JSON-RPC responses ---

type testRPCResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func sendStdio(t *testing.T, w io.Writer, br *bufio.Reader, req any) testRPCResp {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		t.Fatalf("write req: %v", err)
	}
	line, err := br.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read resp: %v", err)
	}
	var resp testRPCResp
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal resp %q: %v", string(line), err)
	}
	return resp
}

func decodeToolResult(t *testing.T, raw json.RawMessage) toolCallResult {
	t.Helper()
	var tr toolCallResult
	if err := json.Unmarshal(raw, &tr); err != nil {
		t.Fatalf("unmarshal toolCallResult %q: %v", string(raw), err)
	}
	if len(tr.Content) == 0 || tr.Content[0].Type != "text" {
		t.Fatalf("expected non-empty text content, got %+v", tr)
	}
	return tr
}

// --- Tests ---

func TestMCPStdioFullLifecycleAndAllSixTools(t *testing.T) {
	store := newMemStore()
	lc := &mockLifecycle{
		execStdout:   "hello from sandbox\n",
		execStderr:   "warn: minor\n",
		execExitCode: 0,
	}
	cfg := &types.Config{
		TailscaleDomain: "tail123.ts.net",
		ProxyAddr:       "127.0.0.1:4321",
		AppName:         "modalbox",
	}

	const testPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey modalbox-test"
	srv := NewServerWithOptions(store, lc, cfg, WithPublicKeyProvider(func(_ *types.Config) (string, error) {
		return testPubKey, nil
	}))

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- srv.ServeStdio(ctx, inR, outW)
	}()

	br := bufio.NewReader(outR)

	// 1. initialize
	resp := sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2024-11-05",
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	})
	if resp.Error != nil {
		t.Fatalf("initialize error: %+v", resp.Error)
	}
	var initRes initializeResult
	if err := json.Unmarshal(resp.Result, &initRes); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	if initRes.ProtocolVersion != "2024-11-05" || initRes.ServerInfo.Name != "modalbox" || initRes.ServerInfo.Version != "0.1.0" {
		t.Fatalf("unexpected initializeResult: %+v", initRes)
	}
	if initRes.Capabilities.Tools == nil {
		t.Fatalf("expected capabilities.tools to be non-nil")
	}

	// 2. notifications/initialized (must produce NO reply; verified by immediately sending ping id=2)
	notif := `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
	if _, err := inW.Write([]byte(notif)); err != nil {
		t.Fatalf("write notification: %v", err)
	}

	// 3. ping -> id MUST be 2 (proving notification produced no response)
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "ping",
	})
	if resp.Error != nil || string(resp.ID) != "2" {
		t.Fatalf("ping failed or misaligned reply: id=%s err=%+v", string(resp.ID), resp.Error)
	}

	// 4. tools/list -> all 6 tools present
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/list",
	})
	if resp.Error != nil {
		t.Fatalf("tools/list error: %+v", resp.Error)
	}
	var listRes toolsListResult
	if err := json.Unmarshal(resp.Result, &listRes); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	wantTools := []string{
		"modalbox_list",
		"modalbox_create",
		"modalbox_wake",
		"modalbox_pause",
		"modalbox_exec",
		"modalbox_status",
	}
	gotTools := make([]string, 0, len(listRes.Tools))
	for _, td := range listRes.Tools {
		gotTools = append(gotTools, td.Name)
		if td.InputSchema == nil || td.InputSchema["type"] != "object" {
			t.Fatalf("tool %q missing object inputSchema: %+v", td.Name, td.InputSchema)
		}
	}
	if !reflect.DeepEqual(gotTools, wantTools) {
		t.Fatalf("tools/list names = %v, want %v", gotTools, wantTools)
	}

	// 5. modalbox_create (default profile="dev")
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "modalbox_create",
			"arguments": map[string]any{
				"name":      "api",
				"idle_secs": 1200,
				"services":  []string{"t3"},
				"secrets":   []string{"openai-key"},
			},
		},
	})
	tr := decodeToolResult(t, resp.Result)
	if tr.IsError {
		t.Fatalf("modalbox_create failed: %s", tr.Content[0].Text)
	}
	var created boxSummary
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &created); err != nil {
		t.Fatalf("unmarshal create summary: %v", err)
	}
	if created.Name != "api" || created.Profile != types.ProfileDev || created.SSHHost != "modalbox-api" || created.ProxyURL != "https://api.tail123.ts.net" {
		t.Fatalf("unexpected created summary: %+v", created)
	}
	lc.mu.Lock()
	gotPubKey := lc.createdOpts[0].SSHPubKey
	lc.mu.Unlock()
	if gotPubKey != testPubKey {
		t.Fatalf("createdOpts[0].SSHPubKey = %q, want %q", gotPubKey, testPubKey)
	}

	// 6. modalbox_list
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "modalbox_list",
			"arguments": map[string]any{},
		},
	})
	tr = decodeToolResult(t, resp.Result)
	if tr.IsError {
		t.Fatalf("modalbox_list failed: %s", tr.Content[0].Text)
	}
	var listed []map[string]any
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &listed); err != nil {
		t.Fatalf("unmarshal list result: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("expected 1 listed box, got %d", len(listed))
	}
	for _, field := range []string{"name", "profile", "gpu", "status", "ssh_host", "proxy_url", "last_active_at"} {
		if _, ok := listed[0][field]; !ok {
			t.Errorf("modalbox_list item missing required field %q: %+v", field, listed[0])
		}
	}

	// 7. modalbox_pause
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "modalbox_pause",
			"arguments": map[string]any{"name": "api"},
		},
	})
	tr = decodeToolResult(t, resp.Result)
	if tr.IsError {
		t.Fatalf("modalbox_pause failed: %s", tr.Content[0].Text)
	}
	var paused boxSummary
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &paused); err != nil || paused.Status != types.StatusPaused {
		t.Fatalf("expected paused box, got %+v (err=%v)", paused, err)
	}

	// 8. modalbox_exec on PAUSED box (command as string) -> auto-wakes & runs!
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "modalbox_exec",
			"arguments": map[string]any{
				"name":         "api",
				"command":      "echo hello && ls",
				"workdir":      "/workspace",
				"timeout_secs": 30,
			},
		},
	})
	tr = decodeToolResult(t, resp.Result)
	if tr.IsError {
		t.Fatalf("modalbox_exec (string) failed: %s", tr.Content[0].Text)
	}
	var execRes execOutput
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &execRes); err != nil {
		t.Fatalf("unmarshal execOutput: %v", err)
	}
	if execRes.ExitCode != 0 || execRes.Stdout != "hello from sandbox\n" || execRes.Stderr != "warn: minor\n" {
		t.Fatalf("unexpected execOutput: %+v", execRes)
	}
	lc.mu.Lock()
	ensureAfterExec := lc.ensureCalls
	firstCmd := append([]string(nil), lc.execCmds[0]...)
	firstOpts := lc.execOpts[0]
	lc.execExitCode = 7
	lc.execStdout = ""
	lc.execStderr = "failing command\n"
	lc.mu.Unlock()

	if ensureAfterExec != 1 {
		t.Fatalf("expected auto-wake EnsureRunning=1, got %d", ensureAfterExec)
	}
	if !reflect.DeepEqual(firstCmd, []string{"sh", "-c", "echo hello && ls"}) {
		t.Fatalf("string command converted to %v, want [sh -c ...]", firstCmd)
	}
	if firstOpts == nil || firstOpts.Workdir != "/workspace" || firstOpts.Timeout != 30*time.Second {
		t.Fatalf("unexpected ExecOpts: %+v", firstOpts)
	}

	// 9. modalbox_exec with command array & non-zero exit code
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "modalbox_exec",
			"arguments": map[string]any{
				"name":    "api",
				"command": []string{"pytest", "-q"},
			},
		},
	})
	tr = decodeToolResult(t, resp.Result)
	if tr.IsError {
		t.Fatalf("modalbox_exec (array) unexpected isError: %s", tr.Content[0].Text)
	}
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &execRes); err != nil {
		t.Fatalf("unmarshal execOutput 2: %v", err)
	}
	if execRes.ExitCode != 7 || execRes.Stderr != "failing command\n" {
		t.Fatalf("unexpected non-zero execOutput: %+v", execRes)
	}

	// 10. modalbox_wake explicitly
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      9,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "modalbox_wake",
			"arguments": map[string]any{"name": "api"},
		},
	})
	tr = decodeToolResult(t, resp.Result)
	if tr.IsError {
		t.Fatalf("modalbox_wake failed: %s", tr.Content[0].Text)
	}
	var woken boxSummary
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &woken); err != nil || woken.Status != types.StatusRunning {
		t.Fatalf("expected running box from wake, got %+v (err=%v)", woken, err)
	}

	// 11. modalbox_status refreshes live status and returns recent events
	lc.mu.Lock()
	lc.refreshStatus = types.StatusPaused
	lc.mu.Unlock()

	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "modalbox_status",
			"arguments": map[string]any{"name": "api"},
		},
	})
	tr = decodeToolResult(t, resp.Result)
	if tr.IsError {
		t.Fatalf("modalbox_status failed: %s", tr.Content[0].Text)
	}
	var statusRes statusOutput
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &statusRes); err != nil {
		t.Fatalf("unmarshal statusOutput: %v", err)
	}
	if statusRes.Box.Status != types.StatusPaused {
		t.Fatalf("expected refreshed status paused, got %s", statusRes.Box.Status)
	}
	if len(statusRes.Events) < 3 {
		t.Fatalf("expected >= 3 audit events (created, paused, woken), got %d", len(statusRes.Events))
	}

	// 12. Tool error returns isError=true without crashing transport
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "modalbox_wake",
			"arguments": map[string]any{"name": "does-not-exist"},
		},
	})
	if resp.Error != nil {
		t.Fatalf("expected MCP tool isError instead of transport JSON-RPC error: %+v", resp.Error)
	}
	tr = decodeToolResult(t, resp.Result)
	if !tr.IsError {
		t.Fatalf("expected isError=true for missing box")
	}

	// 13. GPU profile without gpu arg -> isError=true
	resp = sendStdio(t, inW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      12,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "modalbox_create",
			"arguments": map[string]any{"name": "badgpu", "profile": "gpu"},
		},
	})
	tr = decodeToolResult(t, resp.Result)
	if !tr.IsError {
		t.Fatalf("expected isError=true when gpu profile omits gpu")
	}

	// Close input pipe -> ServeStdio exits cleanly with nil error.
	_ = inW.Close()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("ServeStdio returned error on EOF: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeStdio did not exit after stdin EOF")
	}
}

func TestMCPStdioContentLengthFraming(t *testing.T) {
	srv := NewServer(newMemStore(), &mockLifecycle{}, nil)

	payload := `{"jsonrpc":"2.0","id":"cl-1","method":"ping"}`
	framed := fmt.Sprintf("Content-Length: %d\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n%s", len(payload), payload)

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(framed), &out); err != nil {
		t.Fatalf("ServeStdio Content-Length failed: %v", err)
	}

	var resp testRPCResp
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("unmarshal response %q: %v", out.String(), err)
	}
	if resp.Error != nil || string(resp.ID) != `"cl-1"` {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestMCPServeHTTP(t *testing.T) {
	store := newMemStore()
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:         "web",
		SandboxID:    "sx-web",
		Profile:      types.ProfileLite,
		Status:       types.StatusRunning,
		LastActiveAt: time.Now().UTC(),
	})

	lc := &mockLifecycle{
		execStdout: "ok-http\n",
	}
	srv := NewServer(store, lc, &types.Config{ProxyAddr: "127.0.0.1:4321"})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. GET rejected with 405
	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", resp.StatusCode)
	}

	// 2. Notification returns 202 Accepted
	resp, err = http.Post(ts.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if err != nil {
		t.Fatalf("POST notification: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", resp.StatusCode)
	}

	// 3. POST initialize returns 200 JSON
	resp, err = http.Post(ts.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil {
		t.Fatalf("POST initialize: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var rpcResp testRPCResp
	if err := json.Unmarshal(body, &rpcResp); err != nil || rpcResp.Error != nil {
		t.Fatalf("unexpected initialize response: err=%v body=%s", err, string(body))
	}

	// 4. POST tools/call modalbox_exec
	reqBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"modalbox_exec","arguments":{"name":"web","command":["echo","ok"]}}}`
	resp, err = http.Post(ts.URL, "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST modalbox_exec: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exec status = %d, want 200; body=%s", resp.StatusCode, string(body))
	}
	if err := json.Unmarshal(body, &rpcResp); err != nil || rpcResp.Error != nil {
		t.Fatalf("unexpected exec RPC response: err=%v body=%s", err, string(body))
	}
	tr := decodeToolResult(t, rpcResp.Result)
	if tr.IsError || !strings.Contains(tr.Content[0].Text, "ok-http") {
		t.Fatalf("unexpected exec tool result: %+v", tr)
	}

	// 5. Unknown method returns JSON-RPC -32601
	resp, err = http.Post(ts.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"does/not/exist"}`))
	if err != nil {
		t.Fatalf("POST unknown: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err := json.Unmarshal(body, &rpcResp); err != nil || rpcResp.Error == nil || rpcResp.Error.Code != errCodeMethodNotFound {
		t.Fatalf("expected -32601 method not found, got %s", string(body))
	}
}

type failingCreateStore struct {
	*memStore
	createErr error
}

func (s *failingCreateStore) CreateBox(_ context.Context, _ *types.Box) error {
	return s.createErr
}

func TestMCPCreateSSHKeyProviderAndOrphanCleanup(t *testing.T) {
	t.Run("populates SSHPubKey via provider and fails cleanly when provider errors", func(t *testing.T) {
		store := newMemStore()
		lc := &mockLifecycle{}
		const injectedKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIInjectedKey dev@test"

		srv := NewServerWithOptions(store, lc, &types.Config{AppName: "modalbox"},
			WithPublicKeyProvider(func(_ *types.Config) (string, error) {
				return injectedKey + "\n", nil
			}),
		)

		res := srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"keybox"}`))
		if res.IsError {
			t.Fatalf("modalbox_create failed: %s", res.Content[0].Text)
		}
		lc.mu.Lock()
		defer lc.mu.Unlock()
		if len(lc.createdOpts) != 1 || lc.createdOpts[0].SSHPubKey != injectedKey {
			t.Fatalf("SSHPubKey = %q, want %q", lc.createdOpts[0].SSHPubKey, injectedKey)
		}

		// Provider error -> tool error, lifecycle.Create NOT called.
		lc2 := &mockLifecycle{}
		srvErr := NewServerWithOptions(newMemStore(), lc2, nil,
			WithPublicKeyProvider(func(_ *types.Config) (string, error) {
				return "", errors.New("ssh-keygen unavailable")
			}),
		)
		res = srvErr.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"failkey"}`))
		if !res.IsError || !strings.Contains(res.Content[0].Text, "ssh-keygen unavailable") {
			t.Fatalf("expected provider error tool result, got %+v", res)
		}
		lc2.mu.Lock()
		nCreated := len(lc2.createdOpts)
		lc2.mu.Unlock()
		if nCreated != 0 {
			t.Fatalf("lifecycle.Create called %d times when pubKeyProvider failed, want 0", nCreated)
		}
	})

	t.Run("terminates orphan sandbox when store.CreateBox fails", func(t *testing.T) {
		store := &failingCreateStore{
			memStore:  newMemStore(),
			createErr: errors.New("sqlite disk full"),
		}
		var (
			termDeadline time.Duration
			termCtxErr   error
		)
		lc := &mockLifecycle{
			terminateF: func(ctx context.Context, _ *types.Box) error {
				termCtxErr = ctx.Err()
				if dl, ok := ctx.Deadline(); ok {
					termDeadline = time.Until(dl)
				}
				return nil
			},
		}

		srv := NewServerWithOptions(store, lc, nil,
			WithPublicKeyProvider(func(_ *types.Config) (string, error) {
				return "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOrphanTest", nil
			}),
		)

		res := srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"orphan"}`))
		if !res.IsError || !strings.Contains(res.Content[0].Text, "sqlite disk full") {
			t.Fatalf("expected store error tool result, got %+v", res)
		}

		lc.mu.Lock()
		termCalls := lc.terminateCalls
		var termID string
		if len(lc.terminated) > 0 {
			termID = lc.terminated[0].SandboxID
		}
		lc.mu.Unlock()

		if termCalls != 1 {
			t.Fatalf("Terminate calls = %d, want 1", termCalls)
		}
		if termID != "sx-orphan" {
			t.Fatalf("terminated SandboxID = %q, want sx-orphan", termID)
		}
		if termCtxErr != nil {
			t.Fatalf("cleanup context was unexpectedly cancelled: %v", termCtxErr)
		}
		if termDeadline <= 0 || termDeadline > 10*time.Second+500*time.Millisecond {
			t.Fatalf("cleanup Terminate deadline = %v, want bounded ~10s", termDeadline)
		}
	})
}

func TestMCPExecStaleRunningStatusAutoWakeRetry(t *testing.T) {
	store := newMemStore()
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:         "stale",
		SandboxID:    "sx-stale-old",
		Profile:      types.ProfileDev,
		Status:       types.StatusRunning, // stale local SQLite state; Modal paused sandbox on idle
		LastActiveAt: time.Now().UTC().Add(-time.Hour),
	})

	var execAttempts int
	var seenSandboxIDs []string
	lc := &mockLifecycle{
		ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
			cp := cloneBox(box)
			cp.SandboxID = "sx-stale-woken"
			cp.Status = types.StatusRunning
			cp.LastActiveAt = time.Now().UTC()
			return cp, nil
		},
		execStreamF: func(_ context.Context, box *types.Box, _ []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
			execAttempts++
			seenSandboxIDs = append(seenSandboxIDs, box.SandboxID)
			if execAttempts == 1 {
				return nil, fmt.Errorf("remote exec failed: %w", types.ErrSandboxPaused)
			}
			return &types.ExecPipes{
				Stdin:  nopWriteCloser{},
				Stdout: io.NopCloser(strings.NewReader("recovered after wake\n")),
				Stderr: io.NopCloser(strings.NewReader("")),
				WaitContextFunc: func(_ context.Context) (int, error) {
					return 0, nil
				},
			}, nil
		},
	}

	srv := NewServer(store, lc, nil)
	res := srv.callTool(context.Background(), "modalbox_exec", json.RawMessage(`{"name":"stale","command":["echo","hi"]}`))
	if res.IsError {
		t.Fatalf("modalbox_exec failed after stale-status wake: %s", res.Content[0].Text)
	}

	var out execOutput
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal execOutput: %v", err)
	}
	if out.ExitCode != 0 || out.Stdout != "recovered after wake\n" {
		t.Fatalf("unexpected execOutput: %+v", out)
	}

	lc.mu.Lock()
	ensureCalls := lc.ensureCalls
	lc.mu.Unlock()
	if ensureCalls != 1 {
		t.Fatalf("EnsureRunning calls = %d, want 1", ensureCalls)
	}
	if execAttempts != 2 {
		t.Fatalf("ExecStream attempts = %d, want 2", execAttempts)
	}
	if !reflect.DeepEqual(seenSandboxIDs, []string{"sx-stale-old", "sx-stale-woken"}) {
		t.Fatalf("ExecStream sandbox IDs = %v, want [sx-stale-old sx-stale-woken]", seenSandboxIDs)
	}

	updatedBox, err := store.GetBox(context.Background(), "stale")
	if err != nil {
		t.Fatalf("GetBox: %v", err)
	}
	if updatedBox.SandboxID != "sx-stale-woken" || updatedBox.Status != types.StatusRunning {
		t.Fatalf("store box not updated after wake: %+v", updatedBox)
	}

	events, err := store.ListEvents(context.Background(), "stale", 10)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) == 0 || events[0].Event != types.EventWoken {
		t.Fatalf("expected EventWoken logged, got %+v", events)
	}
}
