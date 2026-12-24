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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// --- Mocks ---

type memStore struct {
	mu        sync.Mutex
	boxes     map[string]*types.Box
	snapshots map[string]*types.Snapshot
	events    []*types.Event
	nextID    int64
}

func newMemStore() *memStore {
	return &memStore{
		boxes:     make(map[string]*types.Box),
		snapshots: make(map[string]*types.Snapshot),
	}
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
	s.boxes[box.Name].Warning = "" // as in the real store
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
	if _, ok := s.boxes[name]; !ok {
		return types.ErrBoxNotFound
	}
	delete(s.boxes, name)
	return nil
}

func (s *memStore) CreateSnapshot(_ context.Context, snap *types.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshots == nil {
		s.snapshots = make(map[string]*types.Snapshot)
	}
	id := strings.TrimSpace(snap.ID)
	if id == "" {
		id = strings.TrimSpace(snap.ImageID)
	}
	if _, exists := s.snapshots[id]; exists {
		return types.ErrSnapshotExists
	}
	cp := *snap
	cp.ID = id
	s.snapshots[id] = &cp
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
	createdOpts    []types.CreateOpts
	ensureCalls    int
	pauseCalls     int
	createdF       func(box *types.Box) // changes what Create returns
	pausedWarning  string
	snapshotCalls  int
	refreshCalls   int
	terminateCalls int
	terminated     []*types.Box
	terminateF     func(ctx context.Context, box *types.Box) error
	ensureRunningF func(ctx context.Context, box *types.Box) (*types.Box, error)
	snapshotF      func(ctx context.Context, box *types.Box) (string, error)
	execStreamF    func(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error)
	refreshStatus  types.BoxStatus
	refreshF       func(box *types.Box) types.BoxStatus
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
	var tunnelURL string
	var tunnelURLs map[int]string
	if opts.EncryptedPort > 0 || len(opts.ExtraPorts) > 0 {
		tunnelURLs = make(map[int]string, len(opts.ExtraPorts)+1)
		if opts.EncryptedPort > 0 {
			tunnelURL = "https://" + opts.Name + ".modal.host"
			tunnelURLs[opts.EncryptedPort] = tunnelURL
		}
		for _, p := range opts.ExtraPorts {
			tunnelURLs[p] = fmt.Sprintf("https://%s-%d.modal.host", opts.Name, p)
		}
	}
	box := &types.Box{
		Name:          opts.Name,
		SandboxID:     "sx-" + opts.Name,
		Profile:       opts.Profile,
		Runtime:       rt,
		GPU:           opts.GPU,
		IdleSecs:      opts.IdleSecs,
		EncryptedPort: opts.EncryptedPort,
		ExtraPorts:    append([]int(nil), opts.ExtraPorts...),
		TunnelURL:     tunnelURL,
		TunnelURLs:    tunnelURLs,
		AuthToken:     "tok-" + opts.Name,
		Services:      append([]string(nil), opts.Services...),
		Secrets:       append([]string(nil), opts.Secrets...),
		Volumes:       append([]types.VolumeMount(nil), opts.Volumes...),
		RepoURL:       opts.RepoURL,
		Status:        types.StatusRunning,
		CreatedAt:     now,
		LastActiveAt:  now,
	}
	if m.createdF != nil {
		m.createdF(box)
	}
	return box, nil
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
	cp.Warning = m.pausedWarning
	return cp, nil
}

func (m *mockLifecycle) Snapshot(ctx context.Context, box *types.Box) (string, error) {
	m.mu.Lock()
	m.snapshotCalls++
	fn := m.snapshotF
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, box)
	}
	return "im-snap-" + box.Name, nil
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
	if m.refreshF != nil {
		return m.refreshF(box), nil
	}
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

	// 4. tools/list -> all 8 tools present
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
		"modalbox_snapshot",
		"modalbox_rm",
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
	// The box exposes no port, so there is no URL to offer.
	if created.Name != "api" || created.Profile != types.ProfileDev || created.SSHHost != "modalbox-api" || created.ProxyURL != "" || created.PreviewURLs != nil {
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
	for _, field := range []string{"name", "profile", "gpu", "status", "ssh_host", "estimated_hourly_usd", "last_active_at"} {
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
	if want := core.DevArgv("/workspace", []string{"sh", "-c", "echo hello && ls"}); !reflect.DeepEqual(firstCmd, want) {
		t.Fatalf("string command converted to %q, want %q", firstCmd, want)
	}
	if firstOpts == nil || firstOpts.Workdir != "" || firstOpts.Timeout != 30*time.Second {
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
	lc.mu.Lock()
	secondCmd := append([]string(nil), lc.execCmds[1]...)
	lc.mu.Unlock()
	if want := core.DevArgv(core.WorkspaceDir, []string{"pytest", "-q"}); !reflect.DeepEqual(secondCmd, want) {
		t.Fatalf("array command = %q, want %q", secondCmd, want)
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
		if termDeadline <= time.Minute || termDeadline > types.SandboxCleanupTimeout {
			t.Fatalf("cleanup Terminate deadline = %v, want %v", termDeadline, types.SandboxCleanupTimeout)
		}
		if strings.Contains(res.Content[0].Text, "may still be running") {
			t.Errorf("a terminated sandbox is reported as running: %s", res.Content[0].Text)
		}
	})

	t.Run("names the sandbox that could not be terminated", func(t *testing.T) {
		store := &failingCreateStore{memStore: newMemStore(), createErr: types.ErrBoxExists}
		lc := &mockLifecycle{terminateF: func(context.Context, *types.Box) error { return errors.New("modal is down") }}
		var log bytes.Buffer
		srv := NewServerWithOptions(store, lc, nil, WithRuns(RunsConfig{Log: &log}),
			WithPublicKeyProvider(func(*types.Config) (string, error) { return "ssh-ed25519 AAAA", nil }))
		res := srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"orphan"}`))
		for where, text := range map[string]string{"answer": res.Content[0].Text, "log": log.String()} {
			if !strings.Contains(text, "may still be running and billing: sandbox sx-orphan") || !strings.Contains(text, "modal is down") {
				t.Errorf("%s: %q", where, text)
			}
		}
		if !res.IsError || !strings.Contains(res.Content[0].Text, types.ErrBoxExists.Error()) {
			t.Errorf("answer: %+v", res)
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
	var seenCmds [][]string
	lc := &mockLifecycle{
		ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
			cp := cloneBox(box)
			cp.SandboxID = "sx-stale-woken"
			cp.Status = types.StatusRunning
			cp.LastActiveAt = time.Now().UTC()
			return cp, nil
		},
		execStreamF: func(_ context.Context, box *types.Box, cmd []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
			execAttempts++
			seenSandboxIDs = append(seenSandboxIDs, box.SandboxID)
			seenCmds = append(seenCmds, append([]string(nil), cmd...))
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
	wantCmd := core.DevArgv(core.WorkspaceDir, []string{"echo", "hi"})
	if !reflect.DeepEqual(seenCmds, [][]string{wantCmd, wantCmd}) {
		t.Fatalf("ExecStream argv per attempt = %q, want the wrapped argv twice", seenCmds)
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

func TestMCPCreateVolumesPortsFromRepoAndPricing(t *testing.T) {
	store := newMemStore()
	lc := &mockLifecycle{}
	cfg := &types.Config{
		TailscaleDomain: "tail99.ts.net",
		ProxyAddr:       "127.0.0.1:4321",
		AppName:         "modalbox",
	}
	srv := NewServerWithOptions(store, lc, cfg, WithPublicKeyProvider(func(_ *types.Config) (string, error) {
		return "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey", nil
	}))

	// 1. Create with volumes, ports, repo, and GPU -> checks opts and enriched boxSummary.
	res := srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{
		"name": "mlbox",
		"profile": "gpu",
		"gpu": "L4",
		"volumes": ["hf-cache:/home/dev/.cache/huggingface/", "datasets:/data"],
		"ports": [3000, 8888, 3000, 3773],
		"repo": "https://github.com/acme/ml-repo.git"
	}`))
	if res.IsError {
		t.Fatalf("modalbox_create failed: %s", res.Content[0].Text)
	}

	var summary boxSummary
	if err := json.Unmarshal([]byte(res.Content[0].Text), &summary); err != nil {
		t.Fatalf("unmarshal boxSummary: %v", err)
	}
	if !reflect.DeepEqual(summary.ExtraPorts, []int{3000, 8888, 3773}) {
		t.Fatalf("ExtraPorts = %v, want [3000 8888 3773]", summary.ExtraPorts)
	}
	wantPreview := map[int]string{
		3000: "https://mlbox-3000.tail99.ts.net",
		3773: "https://mlbox-3773.tail99.ts.net",
		8888: "https://mlbox-8888.tail99.ts.net",
	}
	if !reflect.DeepEqual(summary.PreviewURLs, wantPreview) {
		t.Fatalf("PreviewURLs = %v, want %v", summary.PreviewURLs, wantPreview)
	}
	wantVolumes := []types.VolumeMount{
		{Name: "hf-cache", MountPath: "/home/dev/.cache/huggingface"},
		{Name: "datasets", MountPath: "/data"},
	}
	if !reflect.DeepEqual(summary.Volumes, wantVolumes) {
		t.Fatalf("Volumes = %+v, want %+v", summary.Volumes, wantVolumes)
	}
	if summary.RepoURL != "https://github.com/acme/ml-repo.git" {
		t.Fatalf("RepoURL = %q, want repo url", summary.RepoURL)
	}
	if summary.EstimatedHourlyUSD != 0.7416 {
		t.Fatalf("EstimatedHourlyUSD = %v, want 0.7416", summary.EstimatedHourlyUSD)
	}

	lc.mu.Lock()
	gotOpts := lc.createdOpts[0]
	lc.mu.Unlock()
	if !reflect.DeepEqual(gotOpts.ExtraPorts, []int{3000, 8888, 3773}) || !reflect.DeepEqual(gotOpts.Volumes, wantVolumes) || gotOpts.RepoURL != "https://github.com/acme/ml-repo.git" {
		t.Fatalf("CreateOpts mismatch: %+v", gotOpts)
	}

	// 2. Invalid volume or out-of-range port returns tool error before calling lifecycle.Create.
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"badvol","volumes":["vol:/etc"]}`))
	if !res.IsError {
		t.Fatal("expected error for reserved volume mount /etc")
	}
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"badport","ports":[70000]}`))
	if !res.IsError {
		t.Fatal("expected error for port 70000")
	}

	// 3. `from` with direct im-... image ID.
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"from-img","from":"im-direct-999"}`))
	if res.IsError {
		t.Fatalf("create from im-... failed: %s", res.Content[0].Text)
	}
	lc.mu.Lock()
	if got := lc.createdOpts[len(lc.createdOpts)-1].Image; got != "im-direct-999" {
		lc.mu.Unlock()
		t.Fatalf("from im-... opts.Image = %q, want im-direct-999", got)
	}
	lc.mu.Unlock()

	// 4. `from` with saved snapshot ID in store.
	_ = store.CreateSnapshot(context.Background(), &types.Snapshot{
		ID:        "py312-clean",
		ImageID:   "im-snap-py312",
		BoxName:   "mlbox",
		Note:      "base env",
		CreatedAt: time.Now().UTC(),
	})
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"from-snap","from":"py312-clean"}`))
	if res.IsError {
		t.Fatalf("create from snapshot failed: %s", res.Content[0].Text)
	}
	lc.mu.Lock()
	if got := lc.createdOpts[len(lc.createdOpts)-1].Image; got != "im-snap-py312" {
		lc.mu.Unlock()
		t.Fatalf("from snapshot opts.Image = %q, want im-snap-py312", got)
	}
	snapCallsAfterSnap := lc.snapshotCalls
	lc.mu.Unlock()
	if snapCallsAfterSnap != 0 {
		t.Fatalf("expected 0 lifecycle.Snapshot calls when cloning saved snapshot, got %d", snapCallsAfterSnap)
	}

	// 5. `from` with paused box that already has SnapshotImageID -> uses it without calling lifecycle.Snapshot.
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:            "paused-src",
		SandboxID:       "sb-paused",
		Profile:         types.ProfileGPU,
		GPU:             "T4",
		Status:          types.StatusPaused,
		SnapshotImageID: "im-paused-saved-77",
	})
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"from-paused","from":"paused-src"}`))
	if res.IsError {
		t.Fatalf("create from paused box failed: %s", res.Content[0].Text)
	}
	lc.mu.Lock()
	if got := lc.createdOpts[len(lc.createdOpts)-1].Image; got != "im-paused-saved-77" {
		lc.mu.Unlock()
		t.Fatalf("from paused box opts.Image = %q, want im-paused-saved-77", got)
	}
	snapCallsAfterPaused := lc.snapshotCalls
	lc.mu.Unlock()
	if snapCallsAfterPaused != 0 {
		t.Fatalf("expected 0 lifecycle.Snapshot calls for paused box with SnapshotImageID, got %d", snapCallsAfterPaused)
	}

	// 6. `from` with running box -> calls lifecycle.Snapshot(ctx, srcBox) and uses returned image ID!
	lc.mu.Lock()
	lc.snapshotF = func(_ context.Context, box *types.Box) (string, error) {
		return "im-live-clone-" + box.Name, nil
	}
	lc.mu.Unlock()

	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"from-live","from":"mlbox"}`))
	if res.IsError {
		t.Fatalf("create from running box failed: %s", res.Content[0].Text)
	}
	lc.mu.Lock()
	if got := lc.createdOpts[len(lc.createdOpts)-1].Image; got != "im-live-clone-mlbox" {
		lc.mu.Unlock()
		t.Fatalf("from live box opts.Image = %q, want im-live-clone-mlbox", got)
	}
	snapCallsAfterLive := lc.snapshotCalls
	lc.mu.Unlock()
	if snapCallsAfterLive != 1 {
		t.Fatalf("expected 1 lifecycle.Snapshot call for running source box, got %d", snapCallsAfterLive)
	}

	// 6b. `from` with a paused persistent (sx-*) box ignores its stored SnapshotImageID,
	// which native pause never refreshes, and takes a live snapshot instead.
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:            "paused-persistent",
		SandboxID:       "sx-paused",
		Profile:         types.ProfileDev,
		Status:          types.StatusPaused,
		SnapshotImageID: "im-stale-old",
	})
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"from-persistent","from":"paused-persistent"}`))
	if res.IsError {
		t.Fatalf("create from paused persistent box failed: %s", res.Content[0].Text)
	}
	lc.mu.Lock()
	if got := lc.createdOpts[len(lc.createdOpts)-1].Image; got != "im-live-clone-paused-persistent" {
		lc.mu.Unlock()
		t.Fatalf("from paused persistent box opts.Image = %q, want a live snapshot, not the stale stored image", got)
	}
	snapCallsAfterPersistent := lc.snapshotCalls
	lc.mu.Unlock()
	if snapCallsAfterPersistent != 2 {
		t.Fatalf("expected a second lifecycle.Snapshot call for the paused persistent source, got %d total", snapCallsAfterPersistent)
	}

	// 6c. The image on record of a box whose sandbox stopped by itself is older
	// than its last state, so the lifecycle client is asked for that.
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:            "stopped-itself",
		SandboxID:       "sb-second",
		Profile:         types.ProfileGPU,
		GPU:             "T4",
		Status:          types.StatusPaused,
		SnapshotImageID: "im-first-pause",
		SnapshotInfo:    &types.ImageInfo{ImageID: "im-first-pause", SandboxID: "sb-first"},
	})
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"from-stopped","from":"stopped-itself"}`))
	if res.IsError {
		t.Fatalf("create from a box that stopped by itself failed: %s", res.Content[0].Text)
	}
	lc.mu.Lock()
	if got := lc.createdOpts[len(lc.createdOpts)-1].Image; got != "im-live-clone-stopped-itself" {
		t.Errorf("from a box that stopped by itself opts.Image = %q, want its last state", got)
	}
	lc.mu.Unlock()

	var fromStopped boxSummary
	if err := json.Unmarshal([]byte(res.Content[0].Text), &fromStopped); err != nil || fromStopped.Warnings != nil {
		t.Errorf("warnings = %q, %v", fromStopped.Warnings, err)
	}
	// When Modal has no snapshot of that state, the older image is used and the
	// answer says so.
	lc.mu.Lock()
	lc.snapshotF = func(context.Context, *types.Box) (string, error) { return "im-first-pause", nil }
	lc.mu.Unlock()
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"from-older","from":"stopped-itself"}`))
	if err := json.Unmarshal([]byte(res.Content[0].Text), &fromStopped); err != nil || len(fromStopped.Warnings) != 1 || !strings.Contains(fromStopped.Warnings[0], "im-first-pause was taken before that") {
		t.Errorf("warnings = %q, %v", fromStopped.Warnings, err)
	}

	// 7. `from` with unknown source -> returns clear tool error.
	res = srv.callTool(context.Background(), "modalbox_create", json.RawMessage(`{"name":"from-missing","from":"does-not-exist"}`))
	if !res.IsError || !strings.Contains(res.Content[0].Text, "does-not-exist") {
		t.Fatalf("expected missing source error, got %+v", res)
	}
}

func TestMCPSnapshotTool(t *testing.T) {
	store := newMemStore()
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:      "api",
		SandboxID: "sx-api",
		Profile:   types.ProfileDev,
		Status:    types.StatusRunning,
	})

	lc := &mockLifecycle{
		snapshotF: func(_ context.Context, box *types.Box) (string, error) {
			return "im-modal-abc123", nil
		},
	}
	srv := NewServer(store, lc, nil)

	// 1. Snapshot with explicit label and note.
	res := srv.callTool(context.Background(), "modalbox_snapshot", json.RawMessage(`{
		"name": "api",
		"label": "pre-migration",
		"note": "before postgres upgrade"
	}`))
	if res.IsError {
		t.Fatalf("modalbox_snapshot failed: %s", res.Content[0].Text)
	}

	var out snapshotOutput
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal snapshotOutput: %v", err)
	}
	if out.ID != "pre-migration" || out.ImageID != "im-modal-abc123" || out.BoxName != "api" || out.Note != "before postgres upgrade" {
		t.Fatalf("unexpected snapshotOutput: %+v", out)
	}
	if !strings.Contains(out.CloneCommand, "--from pre-migration") {
		t.Fatalf("unexpected clone_command: %q", out.CloneCommand)
	}

	persisted, err := store.GetSnapshot(context.Background(), "pre-migration")
	if err != nil {
		t.Fatalf("GetSnapshot: %v", err)
	}
	if persisted.ImageID != "im-modal-abc123" || persisted.BoxName != "api" || persisted.Note != "before postgres upgrade" {
		t.Fatalf("persisted snapshot mismatch: %+v", persisted)
	}

	events, err := store.ListEvents(context.Background(), "api", 5)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) == 0 || events[0].Event != types.EventSnapshot {
		t.Fatalf("expected EventSnapshot logged, got %+v", events)
	}

	// 2. Duplicate label fails cleanly before taking another snapshot.
	res = srv.callTool(context.Background(), "modalbox_snapshot", json.RawMessage(`{"name":"api","label":"pre-migration"}`))
	if !res.IsError {
		t.Fatal("expected error for duplicate snapshot label")
	}
	lc.mu.Lock()
	callsAfterDup := lc.snapshotCalls
	lc.mu.Unlock()
	if callsAfterDup != 1 {
		t.Fatalf("lifecycle.Snapshot called %d times after duplicate label, want 1", callsAfterDup)
	}

	// 3. Snapshot without label defaults ID to returned im-... image ID.
	lc.mu.Lock()
	lc.snapshotF = func(_ context.Context, _ *types.Box) (string, error) {
		return "im-modal-default-456", nil
	}
	lc.mu.Unlock()

	res = srv.callTool(context.Background(), "modalbox_snapshot", json.RawMessage(`{"name":"api"}`))
	if res.IsError {
		t.Fatalf("modalbox_snapshot default label failed: %s", res.Content[0].Text)
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal default snapshotOutput: %v", err)
	}
	if out.ID != "im-modal-default-456" || out.ImageID != "im-modal-default-456" {
		t.Fatalf("expected ID to default to im-modal-default-456, got %+v", out)
	}
}

func TestMCPRmTool(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("MODALBOX_DIR", stateDir)

	knownHostsPath := filepath.Join(stateDir, "known_hosts")
	initialKnownHosts := "modalbox-victim ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIVictim\n" +
		"modalbox-keep ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKeep\n" +
		"modalbox-forced ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIForced\n"
	if err := os.WriteFile(knownHostsPath, []byte(initialKnownHosts), 0o600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}

	store := newMemStore()
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:      "victim",
		SandboxID: "sx-victim",
		Profile:   types.ProfileDev,
		Status:    types.StatusRunning,
	})
	_ = store.CreateBox(context.Background(), &types.Box{
		Name:      "forced",
		SandboxID: "sx-forced",
		Profile:   types.ProfileDev,
		Status:    types.StatusRunning,
	})

	lc := &mockLifecycle{}
	srv := NewServer(store, lc, nil)

	// 1. Missing confirm -> rejected without calling Terminate or deleting box.
	res := srv.callTool(context.Background(), "modalbox_rm", json.RawMessage(`{"name":"victim"}`))
	if !res.IsError || !strings.Contains(res.Content[0].Text, "confirm: true") {
		t.Fatalf("expected confirm required error, got %+v", res)
	}

	// 2. Explicit confirm: false -> rejected without calling Terminate or deleting box.
	res = srv.callTool(context.Background(), "modalbox_rm", json.RawMessage(`{"name":"victim","confirm":false}`))
	if !res.IsError || !strings.Contains(res.Content[0].Text, "confirm: true") {
		t.Fatalf("expected confirm: false error, got %+v", res)
	}
	lc.mu.Lock()
	if lc.terminateCalls != 0 {
		lc.mu.Unlock()
		t.Fatalf("Terminate called %d times without confirm: true, want 0", lc.terminateCalls)
	}
	lc.mu.Unlock()

	// 3. confirm: true succeeds, terminates sandbox, deletes from store, cleans known_hosts, logs EventRemoved.
	res = srv.callTool(context.Background(), "modalbox_rm", json.RawMessage(`{"name":"victim","confirm":true}`))
	if res.IsError {
		t.Fatalf("modalbox_rm confirm:true failed: %s", res.Content[0].Text)
	}
	var out rmOutput
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal rmOutput: %v", err)
	}
	if out.Removed != "victim" || out.SandboxID != "sx-victim" {
		t.Fatalf("unexpected rmOutput: %+v", out)
	}
	if _, err := store.GetBox(context.Background(), "victim"); !errors.Is(err, types.ErrBoxNotFound) {
		t.Fatalf("expected victim removed from store, got err=%v", err)
	}
	events, _ := store.ListEvents(context.Background(), "victim", 5)
	if len(events) == 0 || events[0].Event != types.EventRemoved {
		t.Fatalf("expected EventRemoved logged for victim, got %+v", events)
	}

	khBytes, err := os.ReadFile(knownHostsPath)
	if err != nil {
		t.Fatalf("read known_hosts: %v", err)
	}
	if strings.Contains(string(khBytes), "modalbox-victim") {
		t.Fatalf("expected modalbox-victim removed from known_hosts, got:\n%s", string(khBytes))
	}
	if !strings.Contains(string(khBytes), "modalbox-keep") {
		t.Fatalf("expected modalbox-keep preserved in known_hosts, got:\n%s", string(khBytes))
	}

	// 4. Terminate failure with force: false returns error and keeps box in store.
	lc.mu.Lock()
	lc.terminateF = func(_ context.Context, _ *types.Box) error {
		return errors.New("modal api unavailable")
	}
	lc.mu.Unlock()

	res = srv.callTool(context.Background(), "modalbox_rm", json.RawMessage(`{"name":"forced","confirm":true}`))
	if !res.IsError || !strings.Contains(res.Content[0].Text, "modal api unavailable") {
		t.Fatalf("expected terminate failure error, got %+v", res)
	}
	if _, err := store.GetBox(context.Background(), "forced"); err != nil {
		t.Fatalf("expected forced box to remain in store when force=false, got err=%v", err)
	}

	// 5. Terminate failure with confirm: true AND force: true removes box locally and cleans known_hosts.
	res = srv.callTool(context.Background(), "modalbox_rm", json.RawMessage(`{"name":"forced","confirm":true,"force":true}`))
	if res.IsError {
		t.Fatalf("modalbox_rm force:true failed: %s", res.Content[0].Text)
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal forced rmOutput: %v", err)
	}
	if out.Removed != "forced" || out.SandboxID != "sx-forced" {
		t.Fatalf("unexpected forced rmOutput: %+v", out)
	}
	if _, err := store.GetBox(context.Background(), "forced"); !errors.Is(err, types.ErrBoxNotFound) {
		t.Fatalf("expected forced box removed from store, got err=%v", err)
	}
	khBytes, _ = os.ReadFile(knownHostsPath)
	if strings.Contains(string(khBytes), "modalbox-forced") {
		t.Fatalf("expected modalbox-forced removed from known_hosts, got:\n%s", string(khBytes))
	}
	if !strings.Contains(string(khBytes), "modalbox-keep") {
		t.Fatalf("expected modalbox-keep still preserved in known_hosts, got:\n%s", string(khBytes))
	}
}

func TestMCPRmSaysWhatMayStillRun(t *testing.T) {
	t.Setenv("MODALBOX_DIR", t.TempDir())
	const running = "may still be running and billing"
	for name, tc := range map[string]struct {
		termErr error
		force   bool
		isErr   bool
		running bool
		kept    bool
	}{
		"terminated":           {},
		"already gone":         {termErr: fmt.Errorf("x: %w", types.ErrSandboxStopped)},
		"already gone, forced": {termErr: fmt.Errorf("x: %w", types.ErrSandboxStopped), force: true},
		"failed":               {termErr: errors.New("credentials not found"), isErr: true, running: true, kept: true},
		"failed, forced":       {termErr: errors.New("credentials not found"), force: true, running: true},
	} {
		store := newMemStore()
		_ = store.CreateBox(context.Background(), &types.Box{Name: "b", SandboxID: "sb-b", AuthToken: "one"})
		srv := NewServer(store, &mockLifecycle{terminateF: func(context.Context, *types.Box) error { return tc.termErr }}, nil)
		res := srv.callTool(context.Background(), "modalbox_rm", json.RawMessage(fmt.Sprintf(`{"name":"b","confirm":true,"force":%v}`, tc.force)))
		text := res.Content[0].Text
		if res.IsError != tc.isErr || strings.Contains(text, running) != tc.running || !strings.Contains(text, "sb-b") {
			t.Errorf("%s: error %v: %s", name, res.IsError, text)
		}
		if _, err := store.GetBox(context.Background(), "b"); (err == nil) != tc.kept {
			t.Errorf("%s: record kept: %v", name, err == nil)
		}
	}
}

// The name can be taken by another box while the first one is terminated.
func TestMCPRmKeepsAnotherBoxOfThatName(t *testing.T) {
	t.Setenv("MODALBOX_DIR", t.TempDir())
	ctx := context.Background()
	for _, force := range []bool{false, true} {
		store := newMemStore()
		_ = store.CreateBox(ctx, &types.Box{Name: "b", SandboxID: "sb-old", AuthToken: "one"})
		srv := NewServer(store, &mockLifecycle{terminateF: func(context.Context, *types.Box) error {
			_ = store.DeleteBox(ctx, "b")
			return store.CreateBox(ctx, &types.Box{Name: "b", SandboxID: "sb-new", AuthToken: "two"})
		}}, nil)
		res := srv.callTool(ctx, "modalbox_rm", json.RawMessage(fmt.Sprintf(`{"name":"b","confirm":true,"force":%v}`, force)))
		if cur, err := store.GetBox(ctx, "b"); res.IsError || err != nil || cur.SandboxID != "sb-new" {
			t.Errorf("force %v: %+v; the record of the new box is %+v, %v", force, res, cur, err)
		}
	}
}

func TestMCPExecWrapsCommandAsDevUser(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	_ = store.CreateBox(ctx, &types.Box{
		Name:         "devbox",
		SandboxID:    "sx-devbox",
		Profile:      types.ProfileDev,
		Status:       types.StatusRunning,
		LastActiveAt: time.Now().UTC(),
	})
	lc := &mockLifecycle{execStdout: "out\n", execStderr: "err\n", execExitCode: 3}
	srv := NewServer(store, lc, nil)

	awkward := []string{"printf", "%s\n", "-n", "two words", `it's "quoted"`, "$HOME $(id)", "a\nb", ""}
	awkwardJSON, err := json.Marshal(awkward)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name        string
		args        string
		wantArgv    []string
		wantTimeout time.Duration
	}{
		{
			name:     "string command in default workdir",
			args:     `{"name":"devbox","command":"echo $HOME && ls -la"}`,
			wantArgv: core.DevArgv(core.WorkspaceDir, []string{"sh", "-c", "echo $HOME && ls -la"}),
		},
		{
			name:     "array command passed through untouched",
			args:     `{"name":"devbox","command":` + string(awkwardJSON) + `}`,
			wantArgv: core.DevArgv(core.WorkspaceDir, awkward),
		},
		{
			name:        "explicit workdir and timeout",
			args:        `{"name":"devbox","command":["make","test"],"workdir":"/home/dev/workspace/my repo","timeout_secs":45}`,
			wantArgv:    core.DevArgv("/home/dev/workspace/my repo", []string{"make", "test"}),
			wantTimeout: 45 * time.Second,
		},
		{
			name:     "blank workdir falls back to the workspace",
			args:     `{"name":"devbox","command":"pwd","workdir":"  "}`,
			wantArgv: core.DevArgv(core.WorkspaceDir, []string{"sh", "-c", "pwd"}),
		},
	}
	for i, tc := range cases {
		res := srv.callTool(ctx, "modalbox_exec", json.RawMessage(tc.args))
		if res.IsError {
			t.Fatalf("%s: modalbox_exec error: %s", tc.name, res.Content[0].Text)
		}
		var out execOutput
		if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
			t.Fatalf("%s: unmarshal execOutput: %v", tc.name, err)
		}
		if out.Box != "devbox" || out.ExitCode != 3 || out.Stdout != "out\n" || out.Stderr != "err\n" {
			t.Fatalf("%s: execOutput = %+v", tc.name, out)
		}

		lc.mu.Lock()
		gotArgv := lc.execCmds[i]
		gotOpts := lc.execOpts[i]
		lc.mu.Unlock()
		if !reflect.DeepEqual(gotArgv, tc.wantArgv) {
			t.Fatalf("%s: argv = %q, want %q", tc.name, gotArgv, tc.wantArgv)
		}
		if gotOpts == nil || gotOpts.Workdir != "" || gotOpts.Timeout != tc.wantTimeout {
			t.Fatalf("%s: ExecOpts = %+v, want empty Workdir and Timeout %v", tc.name, gotOpts, tc.wantTimeout)
		}
	}
	if len(lc.execCmds) != len(cases) {
		t.Fatalf("ExecStream calls = %d, want %d", len(lc.execCmds), len(cases))
	}
}

func TestMCPExecSchemaDescribesDevEnvironment(t *testing.T) {
	for _, td := range toolDefinitions() {
		if td.Name != "modalbox_exec" {
			continue
		}
		props := td.InputSchema["properties"].(map[string]any)
		for _, want := range []string{"user dev", "/home/dev/.modalbox_env", "/home/dev/workspace"} {
			if !strings.Contains(td.Description, want) {
				t.Errorf("description %q missing %q", td.Description, want)
			}
		}
		if d := props["workdir"].(map[string]any)["description"].(string); !strings.Contains(d, "/home/dev/workspace") || !strings.Contains(d, "absolute") {
			t.Errorf("workdir description %q missing default or absolute-path note", d)
		}
		if d := props["command"].(map[string]any)["description"].(string); !strings.Contains(d, "dev") {
			t.Errorf("command description %q does not mention the dev user", d)
		}
		if req := td.InputSchema["required"].([]string); !reflect.DeepEqual(req, []string{"name", "command"}) {
			t.Errorf("required = %v, want [name command]", req)
		}
		if len(props) != 4 {
			t.Errorf("properties = %v, want name/command/workdir/timeout_secs only", props)
		}
		return
	}
	t.Fatal("modalbox_exec tool not defined")
}

func TestMCPExecRejectsNonAbsoluteWorkdir(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	// Paused, so any wake attempt would show up as an EnsureRunning call.
	_ = store.CreateBox(ctx, &types.Box{
		Name:      "devbox",
		SandboxID: "sx-devbox",
		Profile:   types.ProfileDev,
		Status:    types.StatusPaused,
	})
	lc := &mockLifecycle{}
	srv := NewServer(store, lc, nil)

	for _, wd := range []string{"relative/dir", "-", "~/x"} {
		args, err := json.Marshal(map[string]any{"name": "devbox", "command": []string{"ls"}, "workdir": wd})
		if err != nil {
			t.Fatal(err)
		}
		res := srv.callTool(ctx, "modalbox_exec", args)
		if !res.IsError || !strings.Contains(res.Content[0].Text, "absolute") {
			t.Fatalf("workdir %q: result = %+v, want an error mentioning absolute", wd, res)
		}
	}

	lc.mu.Lock()
	defer lc.mu.Unlock()
	if len(lc.execCmds) != 0 || lc.ensureCalls != 0 {
		t.Fatalf("ExecStream calls = %d, EnsureRunning calls = %d; want 0 and 0", len(lc.execCmds), lc.ensureCalls)
	}
}

func TestMCPReportsWarnings(t *testing.T) {
	store := newMemStore()
	lc := &mockLifecycle{pausedWarning: "work was lost at pause", createdF: func(b *types.Box) { b.TagsRejected = true }}
	lc.ensureRunningF = func(_ context.Context, box *types.Box) (*types.Box, error) {
		cp := cloneBox(box)
		cp.Status, cp.Warning, cp.ExitSnapshotRejected = types.StatusRunning, "work was lost at wake", true
		return cp, nil
	}
	srv := NewServerWithOptions(store, lc, nil, WithPublicKeyProvider(func(*types.Config) (string, error) { return "ssh-ed25519 AAAA test", nil }))
	warnings := func(tool string) string {
		t.Helper()
		res := srv.callTool(context.Background(), tool, json.RawMessage(`{"name":"ml"}`))
		if res.IsError {
			t.Fatalf("%s: %s", tool, res.Content[0].Text)
		}
		var out struct {
			boxSummary
			Box boxSummary `json:"box"`
		}
		if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
			t.Fatal(err)
		}
		return strings.Join(append(out.Warnings, out.Box.Warnings...), "\n")
	}
	for _, step := range []struct {
		tool string
		want []string
	}{
		{"modalbox_create", []string{"rejected the tags"}},
		{"modalbox_status", []string{"rejected the tags"}},
		{"modalbox_pause", []string{"work was lost at pause"}},
		{"modalbox_status", nil},
		{"modalbox_wake", []string{"work was lost at wake", "rejected the tags", "rejected enable_exit_snapshot"}},
	} {
		got := warnings(step.tool)
		if n := strings.Count(got, "\n") + 1; (len(step.want) == 0) != (got == "") || got != "" && n != len(step.want) {
			t.Errorf("%s: warnings %q, want %d", step.tool, got, len(step.want))
		}
		for _, w := range step.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: warnings %q lack %q", step.tool, got, w)
			}
		}
	}
}

func TestMCPGPUDescriptionsListEveryType(t *testing.T) {
	h := newRunHarness(t)
	seen := 0
	for _, d := range h.srv.allToolDefinitions() {
		props, _ := d.InputSchema["properties"].(map[string]any)
		gpu, ok := props["gpu"].(map[string]any)
		if !ok {
			continue
		}
		seen++
		if !strings.Contains(gpu["description"].(string), strings.Join(types.SupportedGPUs, ", ")) {
			t.Errorf("%s: gpu is described as %q", d.Name, gpu["description"])
		}
	}
	if seen != 2 {
		t.Errorf("%d tools take a gpu, want 2", seen)
	}
}

func TestMCPExecReportsWarningsOfTheWake(t *testing.T) {
	store := newMemStore()
	lc := &mockLifecycle{execExitCode: 3}
	lc.ensureRunningF = func(_ context.Context, box *types.Box) (*types.Box, error) {
		cp := cloneBox(box)
		cp.Status, cp.Warning = types.StatusRunning, "work was lost at wake"
		return cp, nil
	}
	srv := NewServerWithOptions(store, lc, nil)
	exec := func(status types.BoxStatus) toolCallResult {
		t.Helper()
		_ = store.DeleteBox(context.Background(), "ml")
		if err := store.CreateBox(context.Background(), &types.Box{Name: "ml", SandboxID: "sb-1", Status: status}); err != nil {
			t.Fatal(err)
		}
		return srv.callTool(context.Background(), "modalbox_exec", json.RawMessage(`{"name":"ml","command":"x"}`))
	}
	for status, want := range map[types.BoxStatus]int{types.StatusPaused: 1, types.StatusRunning: 0} {
		var out execOutput
		if res := exec(status); json.Unmarshal([]byte(res.Content[0].Text), &out) != nil || out.ExitCode != 3 || len(out.Warnings) != want {
			t.Errorf("%s: %+v, want %d warnings", status, res, want)
		}
	}

	pipes := func(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
		return &types.ExecPipes{WaitContextFunc: func(context.Context) (int, error) { return -1, errors.New("lost connection") }}, nil
	}
	fails := func(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
		return nil, errors.New("no such container")
	}
	for name, f := range map[string]func(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error){"start": fails, "wait": pipes} {
		lc.execStreamF = f
		if res := exec(types.StatusPaused); !res.IsError || !strings.Contains(res.Content[0].Text, "Warning: work was lost at wake") {
			t.Errorf("%s fails: %+v", name, res)
		}
	}
}

func TestMCPSnapshotWarnsAboutOlderState(t *testing.T) {
	store := newMemStore()
	lc := &mockLifecycle{snapshotF: func(context.Context, *types.Box) (string, error) { return "im-first", nil }}
	srv := NewServerWithOptions(store, lc, nil)
	for name, sandbox := range map[string]string{"stopped": "sb-second", "paused": "sb-first"} {
		if err := store.CreateBox(context.Background(), &types.Box{
			Name: name, SandboxID: sandbox, Profile: types.ProfileGPU, Status: types.StatusPaused,
			SnapshotImageID: "im-first", SnapshotInfo: &types.ImageInfo{ImageID: "im-first", SandboxID: "sb-first"},
		}); err != nil {
			t.Fatal(err)
		}
		res := srv.callTool(context.Background(), "modalbox_snapshot", json.RawMessage(`{"name":"`+name+`","label":"l-`+name+`"}`))
		if got := strings.Contains(res.Content[0].Text, "im-first was taken before that"); res.IsError || got != (name == "stopped") {
			t.Errorf("%s: %s", name, res.Content[0].Text)
		}
	}
}

func TestMCPListAndStatusWarnAboutSnapshots(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	lc := &mockLifecycle{}
	srv := NewServerWithOptions(store, lc, nil)
	soon := time.Now().Add(24 * time.Hour)
	paused := func(name, image string, expires time.Time) *types.Box {
		return &types.Box{
			Name: name, SandboxID: "sb-" + name, Profile: types.ProfileGPU, Status: types.StatusPaused, SnapshotImageID: image,
			SnapshotInfo: &types.ImageInfo{ImageID: image, Kind: types.ImageKindPause, SandboxID: "sb-" + name, ExpiresAt: expires},
		}
	}
	running := paused("running", "im-r", soon)
	running.Status = types.StatusRunning
	for _, b := range []*types.Box{paused("expiring", "im-e", soon), paused("fresh", "im-f", soon.AddDate(0, 1, 0)), running} {
		if err := store.CreateBox(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateSnapshot(ctx, &types.Snapshot{ID: "label", ImageID: "im-s", BoxName: "running", CreatedAt: time.Now(), ImageInfo: &types.ImageInfo{ImageID: "im-s", ExpiresAt: soon}}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"expiring": "its pause snapshot im-e expires on", "fresh": "", "running": `saved snapshot "label" expires on`}
	check := func(tool string, b boxSummary) {
		t.Helper()
		got := strings.Join(b.Warnings, "\n")
		if w := want[b.Name]; (w == "") != (got == "") || !strings.Contains(got, w) || len(b.Warnings) > 1 {
			t.Errorf("%s: %s: warnings %q, want %q", tool, b.Name, got, w)
		}
	}

	var list []boxSummary
	if err := json.Unmarshal([]byte(srv.callTool(ctx, "modalbox_list", nil).Content[0].Text), &list); err != nil || len(list) != len(want) {
		t.Fatalf("list = %+v, %v", list, err)
	}
	for _, b := range list {
		check("list", b)
		var out statusOutput
		if err := json.Unmarshal([]byte(srv.callTool(ctx, "modalbox_status", json.RawMessage(`{"name":"`+b.Name+`"}`)).Content[0].Text), &out); err != nil {
			t.Fatal(err)
		}
		check("status", out.Box)
	}

	// The refresh finds that the sandbox stopped and records its last snapshot.
	lc.refreshF = func(box *types.Box) types.BoxStatus {
		if err := store.UpdateBox(ctx, paused("running", "im-exit", soon)); err != nil {
			t.Error(err)
		}
		return types.StatusPaused
	}
	if text := srv.callTool(ctx, "modalbox_status", json.RawMessage(`{"name":"running"}`)).Content[0].Text; !strings.Contains(text, "its pause snapshot im-exit expires on") {
		t.Errorf("status after refresh: %s", text)
	}
}

func TestSummarizeBoxURLs(t *testing.T) {
	s := &Server{cfg: &types.Config{TailscaleDomain: "tail123.ts.net"}}
	got := s.summarizeBox(&types.Box{Name: "web", ExtraPorts: []int{3000}, TunnelURLs: map[int]string{3000: "https://t.example"}})
	if got.ProxyURL != "" || got.PreviewURLs[3000] != "https://web-3000.tail123.ts.net" {
		t.Errorf("box with --port 3000: proxy_url %q, preview_urls %v", got.ProxyURL, got.PreviewURLs)
	}
	// Boxes from older versions have a primary port, which the URL without a port goes to.
	got = s.summarizeBox(&types.Box{Name: "old", EncryptedPort: 3773, TunnelURL: "https://t.example"})
	if got.ProxyURL != "https://old.tail123.ts.net" {
		t.Errorf("box from an older version: proxy_url %q", got.ProxyURL)
	}
}
