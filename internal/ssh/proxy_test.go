package ssh

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"

	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// --- Test Fakes ---

type fakeStore struct {
	mu                 sync.Mutex
	boxes              map[string]*types.Box
	snapshots          map[string]*types.Snapshot
	events             []types.Event
	getBoxCalls        int
	updateBoxCalls     int
	updateStatusCalls  int
	logEventCalls      int
	forbidAllCalls     bool
	forbidAllCallsTest *testing.T
}

func newFakeStore(boxes ...*types.Box) *fakeStore {
	s := &fakeStore{
		boxes:     make(map[string]*types.Box),
		snapshots: make(map[string]*types.Snapshot),
	}
	for _, b := range boxes {
		cp := *b
		s.boxes[b.Name] = &cp
	}
	return s
}

func (s *fakeStore) checkAllowed(op string) {
	if s.forbidAllCalls && s.forbidAllCallsTest != nil {
		s.forbidAllCallsTest.Errorf("unexpected local store call %s in hub mode", op)
	}
}

func (s *fakeStore) CreateBox(ctx context.Context, box *types.Box) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("CreateBox")
	cp := *box
	s.boxes[box.Name] = &cp
	return nil
}

func (s *fakeStore) GetBox(ctx context.Context, name string) (*types.Box, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("GetBox")
	s.getBoxCalls++
	b, ok := s.boxes[name]
	if !ok {
		return nil, types.ErrBoxNotFound
	}
	cp := *b
	return &cp, nil
}

func (s *fakeStore) ListBoxes(ctx context.Context) ([]*types.Box, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("ListBoxes")
	var res []*types.Box
	for _, b := range s.boxes {
		cp := *b
		res = append(res, &cp)
	}
	return res, nil
}

func (s *fakeStore) UpdateBox(ctx context.Context, box *types.Box) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("UpdateBox")
	s.updateBoxCalls++
	cp := *box
	s.boxes[box.Name] = &cp
	return nil
}

func (s *fakeStore) UpdateBoxStatus(ctx context.Context, box *types.Box, status types.BoxStatus, lastActive time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("UpdateBoxStatus")
	s.updateStatusCalls++
	if b, ok := s.boxes[box.Name]; ok {
		b.Status = status
		b.LastActiveAt = lastActive
	}
	return nil
}

func (s *fakeStore) DeleteBox(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("DeleteBox")
	delete(s.boxes, name)
	return nil
}

func (s *fakeStore) CreateSnapshot(ctx context.Context, snap *types.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("CreateSnapshot")
	if s.snapshots == nil {
		s.snapshots = make(map[string]*types.Snapshot)
	}
	if _, exists := s.snapshots[snap.ID]; exists {
		return types.ErrSnapshotExists
	}
	cp := *snap
	s.snapshots[snap.ID] = &cp
	return nil
}

func (s *fakeStore) GetSnapshot(ctx context.Context, idOrImageID string) (*types.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("GetSnapshot")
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

func (s *fakeStore) ListSnapshots(ctx context.Context, boxName string) ([]*types.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("ListSnapshots")
	var res []*types.Snapshot
	for _, snap := range s.snapshots {
		if boxName != "" && snap.BoxName != boxName {
			continue
		}
		cp := *snap
		res = append(res, &cp)
	}
	return res, nil
}

func (s *fakeStore) DeleteSnapshot(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("DeleteSnapshot")
	if _, ok := s.snapshots[id]; !ok {
		return types.ErrSnapshotNotFound
	}
	delete(s.snapshots, id)
	return nil
}

func (s *fakeStore) LogEvent(ctx context.Context, boxName string, event types.EventType, detail string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("LogEvent")
	s.logEventCalls++
	s.events = append(s.events, types.Event{
		BoxName:   boxName,
		Event:     event,
		Detail:    detail,
		CreatedAt: time.Now().UTC(),
	})
	return nil
}

func (s *fakeStore) ListEvents(ctx context.Context, boxName string, limit int) ([]*types.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkAllowed("ListEvents")
	return nil, nil
}

func (s *fakeStore) Close() error { return nil }

type fakeLifecycle struct {
	mu                 sync.Mutex
	ensureRunningCalls int
	execStreamCalls    int
	lastExecCmd        []string
	ensureRunningFn    func(ctx context.Context, box *types.Box) (*types.Box, error)
	execStreamFn       func(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error)
}

func (l *fakeLifecycle) Create(ctx context.Context, opts types.CreateOpts) (*types.Box, error) {
	return nil, errors.New("not implemented")
}

func (l *fakeLifecycle) EnsureRunning(ctx context.Context, box *types.Box) (*types.Box, error) {
	l.mu.Lock()
	l.ensureRunningCalls++
	fn := l.ensureRunningFn
	l.mu.Unlock()
	if fn != nil {
		return fn(ctx, box)
	}
	cp := *box
	cp.Status = types.StatusRunning
	return &cp, nil
}

func (l *fakeLifecycle) Pause(ctx context.Context, box *types.Box) (*types.Box, error) {
	return nil, errors.New("not implemented")
}

func (l *fakeLifecycle) Snapshot(ctx context.Context, box *types.Box) (string, error) {
	return "", errors.New("not implemented")
}

func (l *fakeLifecycle) Terminate(ctx context.Context, box *types.Box) error {
	return errors.New("not implemented")
}

func (l *fakeLifecycle) ExecStream(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
	l.mu.Lock()
	l.execStreamCalls++
	l.lastExecCmd = append([]string(nil), cmd...)
	fn := l.execStreamFn
	l.mu.Unlock()
	if fn != nil {
		return fn(ctx, box, cmd, opts)
	}
	return nil, errors.New("execStreamFn not configured")
}

func (l *fakeLifecycle) RefreshStatus(ctx context.Context, box *types.Box) (types.BoxStatus, error) {
	return box.Status, nil
}

func (l *fakeLifecycle) TunnelURL(ctx context.Context, box *types.Box) (string, error) {
	return box.TunnelURL, nil
}

func (l *fakeLifecycle) CheckAuth(ctx context.Context) error { return nil }

type fakeHub struct {
	mu        sync.Mutex
	wakeCalls int
	lastName  string
	wakeFn    func(ctx context.Context, name string) (*types.Box, error)
}

func (h *fakeHub) Health(ctx context.Context) error                    { return nil }
func (h *fakeHub) ListBoxes(ctx context.Context) ([]*types.Box, error) { return nil, nil }
func (h *fakeHub) GetBox(ctx context.Context, name string) (*types.Box, error) {
	return nil, types.ErrBoxNotFound
}
func (h *fakeHub) PauseBox(ctx context.Context, name string) (*types.Box, error) {
	return nil, errors.New("not implemented")
}
func (h *fakeHub) WakeBox(ctx context.Context, name string) (*types.Box, error) {
	h.mu.Lock()
	h.wakeCalls++
	h.lastName = name
	fn := h.wakeFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, name)
	}
	return nil, types.ErrBoxNotFound
}

// trackingWriteCloser wraps an io.WriteCloser and records when Close() is called.
type trackingWriteCloser struct {
	io.WriteCloser
	closed atomic.Bool
}

func (t *trackingWriteCloser) Close() error {
	t.closed.Store(true)
	return t.WriteCloser.Close()
}

// buildBinarySSHPayload constructs a deterministic binary payload > 96 KiB
// containing SSH protocol banner, NUL bytes (0x00), 0xFF bytes, CRLF, and
// simulated SSH/SFTP binary packet frames.
func buildBinarySSHPayload(size int, seed byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("SSH-2.0-OpenSSH_9.8\r\n")
	// Simulated SFTP binary packet header (length + type + request id + NUL/0xFF pattern).
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint32(hdr[0:4], 65536)
	hdr[4] = 0x06 // SSH_FXP_WRITE
	hdr[5] = 0x00
	hdr[6] = 0xFF
	hdr[7] = '\r'
	hdr[8] = '\n'
	hdr[9] = 0x00
	hdr[10] = 0x7F
	hdr[11] = 0x80
	buf.Write(hdr)

	for i := 0; buf.Len() < size; i++ {
		// Cycle through every possible byte value 0x00..0xFF including NUL, 0xFF, \r, \n.
		buf.WriteByte(byte(i) ^ seed)
	}
	return buf.Bytes()
}

// --- Tests ---

func TestParseHost(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{input: "modalbox-api", want: "api"},
		{input: "api", want: "api"},
		{input: "  MODALBOX-My-Dev01  ", want: "my-dev01"},
		{input: "a", want: "a"},
		{input: "modalbox-gpu-1", want: "gpu-1"},
		{input: "", wantErr: true},
		{input: "   ", wantErr: true},
		{input: "modalbox-", wantErr: true},
		{input: "modalbox--bad", wantErr: true},
		{input: "api-", wantErr: true},
		{input: "modalbox-bad_name", wantErr: true},
		{input: "modalbox-bad.host", wantErr: true},
		{input: "bad/name", wantErr: true},
		{input: strings.Repeat("a", 64), wantErr: true},
	}

	for _, tc := range tests {
		got, err := ParseHost(tc.input)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseHost(%q) = %q, nil; want error", tc.input, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseHost(%q) unexpected error: %v", tc.input, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseHost(%q) = %q; want %q", tc.input, got, tc.want)
		}
	}
}

func TestRunProxyFullDuplexBinaryIntegrity(t *testing.T) {
	clientToServer := buildBinarySSHPayload(96*1024+137, 0xA5)
	serverToClient := buildBinarySSHPayload(96*1024+509, 0x5A)

	box := &types.Box{
		Name:      "api",
		SandboxID: "sx-123456",
		Status:    types.StatusRunning,
		TunnelURL: "https://sx-123456.modal.host",
	}
	store := newFakeStore(box)

	var (
		remoteReceived bytes.Buffer
		stdinTracker   *trackingWriteCloser
		halfCloseSeen  atomic.Bool
	)

	lc := &fakeLifecycle{
		execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
			rIn, wIn := io.Pipe()
			rOut, wOut := io.Pipe()
			rErr, wErr := io.Pipe()
			stdinTracker = &trackingWriteCloser{WriteCloser: wIn}

			doneCh := make(chan struct{})

			// Simulate remote sshd -i -e reading client stream, writing large
			// binary response concurrently, AND emitting >64KiB of remote stderr
			// (which would deadlock if RunProxy failed to drain pipes.Stderr!).
			go func() {
				defer close(doneCh)
				var wg sync.WaitGroup

				wg.Add(1)
				go func() {
					defer wg.Done()
					defer rIn.Close()
					buf := make([]byte, 4096)
					for {
						n, err := rIn.Read(buf)
						if n > 0 {
							remoteReceived.Write(buf[:n])
						}
						if err != nil {
							if errors.Is(err, io.EOF) {
								halfCloseSeen.Store(true)
							}
							return
						}
					}
				}()

				wg.Add(1)
				go func() {
					defer wg.Done()
					// Write >64KiB to remote stderr to prove concurrent draining even with Verbose=false.
					chunk := bytes.Repeat([]byte("debug1: sshd diagnostic line\n"), 256)
					for i := 0; i < 12; i++ {
						_, _ = wErr.Write(chunk)
					}
					_ = wErr.Close()
				}()

				// Write server-to-client payload in varied chunk sizes while client is writing.
				for off := 0; off < len(serverToClient); {
					end := off + 4093
					if end > len(serverToClient) {
						end = len(serverToClient)
					}
					if _, err := wOut.Write(serverToClient[off:end]); err != nil {
						break
					}
					off = end
				}
				// Wait for client half-close before closing remote stdout.
				wg.Wait()
				_ = wOut.Close()
			}()

			return &types.ExecPipes{
				Stdin:  stdinTracker,
				Stdout: rOut,
				Stderr: rErr,
				WaitContextFunc: func(ctx context.Context) (int, error) {
					<-doneCh
					return 0, nil
				},
			}, nil
		},
	}

	localInR, localInW := io.Pipe()
	var localOut bytes.Buffer
	var localErr bytes.Buffer

	// Feed local stdin in multiple binary writes then close to trigger half-close.
	go func() {
		defer localInW.Close()
		for off := 0; off < len(clientToServer); {
			end := off + 5119
			if end > len(clientToServer) {
				end = len(clientToServer)
			}
			if _, err := localInW.Write(clientToServer[off:end]); err != nil {
				return
			}
			off = end
		}
	}()

	err := RunProxyWithOptions(
		context.Background(),
		"modalbox-api",
		store,
		lc,
		nil,
		localInR,
		&localOut,
		&localErr,
		ProxyOptions{Verbose: false},
	)
	if err != nil {
		t.Fatalf("RunProxyWithOptions failed: %v", err)
	}

	// Verify exact remote command: /usr/sbin/sshd -i -e.
	wantCmd := []string{"/usr/sbin/sshd", "-i", "-e"}
	if strings.Join(lc.lastExecCmd, "\x00") != strings.Join(wantCmd, "\x00") {
		t.Fatalf("ExecStream cmd = %v; want %v", lc.lastExecCmd, wantCmd)
	}

	// Verify byte-for-byte integrity in both directions.
	if !bytes.Equal(remoteReceived.Bytes(), clientToServer) {
		t.Fatalf("client->remote payload mismatch: got %d bytes, want %d bytes", remoteReceived.Len(), len(clientToServer))
	}
	if !bytes.Equal(localOut.Bytes(), serverToClient) {
		t.Fatalf("remote->stdout payload mismatch: got %d bytes, want %d bytes", localOut.Len(), len(serverToClient))
	}

	// ABSOLUTE INVARIANT: zero log bytes on stdout!
	if bytes.Contains(localOut.Bytes(), []byte("[modalbox]")) {
		t.Fatalf("stdout must never contain modalbox log lines")
	}
	if bytes.Contains(localOut.Bytes(), []byte("debug1:")) {
		t.Fatalf("stdout must never contain remote sshd stderr")
	}

	// Status logs must appear strictly on stderr, and verbose diagnostics must NOT appear when Verbose=false.
	if !strings.Contains(localErr.String(), "[modalbox] connected to api (sx-123456)") {
		t.Errorf("stderr = %q; want connected status message", localErr.String())
	}
	if strings.Contains(localErr.String(), "debug1:") {
		t.Errorf("stderr unexpectedly received remote sshd debug logs when Verbose=false")
	}

	// Verify clean half-close was delivered to remote stdin.
	if stdinTracker == nil || !stdinTracker.closed.Load() {
		t.Errorf("expected pipes.Stdin.Close() to be called on EOF")
	}
	if !halfCloseSeen.Load() {
		t.Errorf("expected remote process to observe EOF half-close on stdin")
	}

	// Already-running box should update LastActiveAt via UpdateBoxStatus and NOT log EventWoken.
	if store.updateStatusCalls != 1 {
		t.Errorf("updateStatusCalls = %d; want 1", store.updateStatusCalls)
	}
	if store.logEventCalls != 0 {
		t.Errorf("logEventCalls = %d; want 0 for already-running box", store.logEventCalls)
	}
}

func TestRunProxyVerboseStderrForwarding(t *testing.T) {
	t.Setenv("MODALBOX_VERBOSE", "1")
	t.Setenv("MODALBOX_SSH_TRANSPORT", "")

	box := &types.Box{Name: "api", SandboxID: "sx-v1", Status: types.StatusRunning}
	store := newFakeStore(box)

	lc := &fakeLifecycle{
		execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
			return &types.ExecPipes{
				Stdin:  &trackingWriteCloser{WriteCloser: nopWriteCloser{}},
				Stdout: io.NopCloser(bytes.NewReader([]byte("SSH-2.0-OpenSSH_9.8\r\n"))),
				Stderr: io.NopCloser(strings.NewReader("debug1: accepted connection\n")),
				WaitContextFunc: func(ctx context.Context) (int, error) {
					return 0, nil
				},
			}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	err := RunProxy(context.Background(), "api", store, lc, nil, bytes.NewReader(nil), &stdout, &stderr)
	if err != nil {
		t.Fatalf("RunProxy failed: %v", err)
	}
	if stdout.String() != "SSH-2.0-OpenSSH_9.8\r\n" {
		t.Fatalf("stdout = %q; want pure SSH banner only", stdout.String())
	}
	if !strings.Contains(stderr.String(), "debug1: accepted connection") {
		t.Fatalf("stderr = %q; want forwarded remote sshd stderr under MODALBOX_VERBOSE=1", stderr.String())
	}
}

func TestRunProxyWakesPausedBoxAndLogsEvent(t *testing.T) {
	box := &types.Box{
		Name:      "api",
		SandboxID: "sx-paused1",
		Status:    types.StatusPaused,
	}
	store := newFakeStore(box)

	lc := &fakeLifecycle{
		ensureRunningFn: func(ctx context.Context, b *types.Box) (*types.Box, error) {
			cp := *b
			cp.Status = types.StatusRunning
			cp.TunnelURL = "https://sx-paused1.modal.host"
			return &cp, nil
		},
		execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
			if b.Status != types.StatusRunning {
				t.Errorf("ExecStream called with non-running box status %q", b.Status)
			}
			return &types.ExecPipes{
				Stdin:  &trackingWriteCloser{WriteCloser: nopWriteCloser{}},
				Stdout: io.NopCloser(bytes.NewReader([]byte{0x00, 0x01, 0xFF})),
				Stderr: io.NopCloser(bytes.NewReader(nil)),
				WaitContextFunc: func(ctx context.Context) (int, error) {
					return 0, nil
				},
			}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	err := RunProxyWithOptions(
		context.Background(),
		"modalbox-api",
		store,
		lc,
		nil,
		bytes.NewReader(nil),
		&stdout,
		&stderr,
		ProxyOptions{},
	)
	if err != nil {
		t.Fatalf("RunProxyWithOptions failed: %v", err)
	}

	if lc.ensureRunningCalls != 1 {
		t.Fatalf("ensureRunningCalls = %d; want 1", lc.ensureRunningCalls)
	}
	if store.updateBoxCalls != 1 {
		t.Fatalf("updateBoxCalls = %d; want 1", store.updateBoxCalls)
	}
	if store.logEventCalls != 1 {
		t.Fatalf("logEventCalls = %d; want 1", store.logEventCalls)
	}
	if store.events[0].Event != types.EventWoken || store.events[0].BoxName != "api" {
		t.Fatalf("logged event = %+v; want EventWoken for api", store.events[0])
	}
	if updated := store.boxes["api"]; updated.Status != types.StatusRunning {
		t.Fatalf("persisted status = %q; want running", updated.Status)
	}
	if !strings.Contains(stderr.String(), "[modalbox] waking api...") {
		t.Errorf("stderr = %q; want waking message", stderr.String())
	}
	if !bytes.Equal(stdout.Bytes(), []byte{0x00, 0x01, 0xFF}) {
		t.Errorf("stdout = %x; want exact binary bytes only", stdout.Bytes())
	}
}

func TestRunProxyRemoteHubModeNoLocalStoreLookup(t *testing.T) {
	store := &fakeStore{forbidAllCalls: true, forbidAllCallsTest: t}
	hub := &fakeHub{
		wakeFn: func(ctx context.Context, name string) (*types.Box, error) {
			return &types.Box{
				Name:      name,
				SandboxID: "sx-hub99",
				Status:    types.StatusRunning,
				TunnelURL: "https://sx-hub99.modal.host",
			}, nil
		},
	}
	lc := &fakeLifecycle{
		execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
			if b.SandboxID != "sx-hub99" {
				t.Errorf("unexpected sandbox ID %q", b.SandboxID)
			}
			return &types.ExecPipes{
				Stdin:  &trackingWriteCloser{WriteCloser: nopWriteCloser{}},
				Stdout: io.NopCloser(bytes.NewReader([]byte("SSH-2.0-HUB\r\n"))),
				Stderr: io.NopCloser(bytes.NewReader(nil)),
				WaitContextFunc: func(ctx context.Context) (int, error) {
					return 0, nil
				},
			}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	err := RunProxyWithOptions(
		context.Background(),
		"modalbox-api",
		store,
		lc,
		hub,
		bytes.NewReader(nil),
		&stdout,
		&stderr,
		ProxyOptions{},
	)
	if err != nil {
		t.Fatalf("RunProxyWithOptions in hub mode failed: %v", err)
	}
	if hub.wakeCalls != 1 || hub.lastName != "api" {
		t.Fatalf("hub.WakeBox calls=%d name=%q; want 1, api", hub.wakeCalls, hub.lastName)
	}
	if lc.ensureRunningCalls != 0 {
		t.Fatalf("expected lifecycle.EnsureRunning NOT to be called when hub != nil; got %d", lc.ensureRunningCalls)
	}
	if stdout.String() != "SSH-2.0-HUB\r\n" {
		t.Fatalf("stdout = %q; want pure SSH stream", stdout.String())
	}
	if !strings.Contains(stderr.String(), "[modalbox] waking api via hub...") {
		t.Errorf("stderr = %q; want hub wake message", stderr.String())
	}
}

func TestRunProxyContextCancelAndExitCodes(t *testing.T) {
	t.Run("cancel unblocks blocked stream cleanly", func(t *testing.T) {
		box := &types.Box{Name: "api", SandboxID: "sx-cancel", Status: types.StatusRunning}
		store := newFakeStore(box)

		rIn, wIn := io.Pipe()
		rOut, wOut := io.Pipe()
		rErr, wErr := io.Pipe()
		defer wOut.Close()
		defer wErr.Close()
		defer rIn.Close()

		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				return &types.ExecPipes{
					Stdin:  wIn,
					Stdout: rOut,
					Stderr: rErr,
					WaitContextFunc: func(ctx context.Context) (int, error) {
						<-ctx.Done()
						return 255, nil
					},
				}, nil
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		localInR, localInW := io.Pipe()
		defer localInW.Close()

		var stdout, stderr bytes.Buffer
		errCh := make(chan error, 1)
		go func() {
			errCh <- RunProxyWithOptions(ctx, "api", store, lc, nil, localInR, &stdout, &stderr, ProxyOptions{})
		}()

		time.Sleep(25 * time.Millisecond)
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("RunProxyWithOptions error = %v; want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("RunProxyWithOptions hung after context cancellation")
		}
	})

	t.Run("clean stdout EOF with exit 255 on cancel returns nil", func(t *testing.T) {
		box := &types.Box{Name: "api", SandboxID: "sx-hangup", Status: types.StatusRunning}
		store := newFakeStore(box)
		ctx, cancel := context.WithCancel(context.Background())

		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				return &types.ExecPipes{
					Stdin:  nopWriteCloser{},
					Stdout: io.NopCloser(bytes.NewReader([]byte("ok"))),
					Stderr: io.NopCloser(bytes.NewReader(nil)),
					WaitContextFunc: func(ctx context.Context) (int, error) {
						cancel()
						return 255, nil
					},
				}, nil
			},
		}

		var stdout, stderr bytes.Buffer
		err := RunProxyWithOptions(ctx, "api", store, lc, nil, bytes.NewReader(nil), &stdout, &stderr, ProxyOptions{})
		if err != nil {
			t.Fatalf("expected nil on clean EOF + exit 255 after cancel; got %v", err)
		}
		if stdout.String() != "ok" {
			t.Fatalf("stdout = %q; want ok", stdout.String())
		}
	})

	t.Run("non-zero remote exit code propagates ExitError", func(t *testing.T) {
		box := &types.Box{Name: "api", SandboxID: "sx-err", Status: types.StatusRunning}
		store := newFakeStore(box)

		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				return &types.ExecPipes{
					Stdin:  nopWriteCloser{},
					Stdout: io.NopCloser(bytes.NewReader(nil)),
					Stderr: io.NopCloser(bytes.NewReader(nil)),
					WaitContextFunc: func(ctx context.Context) (int, error) {
						return 127, nil
					},
				}, nil
			},
		}

		var stdout, stderr bytes.Buffer
		err := RunProxyWithOptions(context.Background(), "api", store, lc, nil, bytes.NewReader(nil), &stdout, &stderr, ProxyOptions{})
		var exitErr *types.ExitError
		if !errors.As(err, &exitErr) || exitErr.Code != 127 {
			t.Fatalf("error = %v; want *types.ExitError{Code: 127}", err)
		}
	})
}

func TestBuildSSHWebSocketURL(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "https://abc.modal.host", want: "wss://abc.modal.host/__modalbox/ssh"},
		{in: "https://abc.modal.host/", want: "wss://abc.modal.host/__modalbox/ssh"},
		{in: "http://127.0.0.1:8080", want: "ws://127.0.0.1:8080/__modalbox/ssh"},
		{in: "wss://abc.modal.host/__modalbox/ssh", want: "wss://abc.modal.host/__modalbox/ssh"},
		{in: "ws://127.0.0.1:9000", want: "ws://127.0.0.1:9000/__modalbox/ssh"},
		{in: "", wantErr: true},
		{in: "ftp://example.com", wantErr: true},
		{in: "https://", wantErr: true},
	}

	for _, tc := range tests {
		got, err := BuildSSHWebSocketURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("BuildSSHWebSocketURL(%q) = %q, nil; want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("BuildSSHWebSocketURL(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("BuildSSHWebSocketURL(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

func newWSEchoServer(t *testing.T, expectedToken string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var authVerified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wsSSHPath {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		if expectedToken != "" {
			wantHeader := "Bearer " + expectedToken
			if r.Header.Get("Authorization") != wantHeader {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			authVerified.Add(1)
		}

		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(-1)

		for {
			msgType, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if msgType != websocket.MessageBinary {
				_ = conn.Close(websocket.StatusUnsupportedData, "binary only")
				return
			}
			if err := conn.Write(r.Context(), websocket.MessageBinary, data); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &authVerified
}

func TestRunWSBridge(t *testing.T) {
	const token = "secret-modalbox-token-42"
	srv, authVerified := newWSEchoServer(t, token)

	t.Run("full duplex binary echo and auth header", func(t *testing.T) {
		payload := buildBinarySSHPayload(96*1024+333, 0xC3)

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var stderr bytes.Buffer

		bridgeErrCh := make(chan error, 1)
		go func() {
			bridgeErrCh <- RunWSBridge(context.Background(), srv.URL, token, inR, outW, &stderr)
		}()

		// Write full binary payload in chunks.
		writeErrCh := make(chan error, 1)
		go func() {
			for off := 0; off < len(payload); {
				end := off + 7001
				if end > len(payload) {
					end = len(payload)
				}
				if _, err := inW.Write(payload[off:end]); err != nil {
					writeErrCh <- err
					return
				}
				off = end
			}
			writeErrCh <- nil
		}()

		// Read exact echoed payload concurrently.
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(outR, got); err != nil {
			t.Fatalf("read echoed payload failed: %v", err)
		}
		if err := <-writeErrCh; err != nil {
			t.Fatalf("write payload failed: %v", err)
		}

		// Close local stdin to trigger clean WebSocket close handshake.
		_ = inW.Close()

		select {
		case err := <-bridgeErrCh:
			if err != nil {
				t.Fatalf("RunWSBridge returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("RunWSBridge hung on stdin EOF")
		}
		_ = outW.Close()

		if !bytes.Equal(got, payload) {
			t.Fatalf("echoed binary payload mismatch (len=%d)", len(got))
		}
		if authVerified.Load() < 1 {
			t.Fatalf("expected server to verify Authorization header")
		}
	})

	t.Run("rejects wrong bearer token", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := RunWSBridge(context.Background(), srv.URL, "wrong-token", bytes.NewReader(nil), &stdout, &stderr)
		if err == nil {
			t.Fatal("expected dial error with wrong auth token, got nil")
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout must be empty on failed dial, got %q", stdout.String())
		}
	})

	t.Run("fallback triggered automatically when ExecStream fails", func(t *testing.T) {
		t.Setenv("MODALBOX_SSH_TRANSPORT", "fallback")

		box := &types.Box{
			Name:      "api",
			SandboxID: "sx-fb1",
			Status:    types.StatusRunning,
			TunnelURL: srv.URL,
			AuthToken: token,
		}
		store := newFakeStore(box)
		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				return nil, errors.New("tcr unavailable")
			},
		}

		payload := buildBinarySSHPayload(40*1024+17, 0x3C)
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var stderr bytes.Buffer

		errCh := make(chan error, 1)
		go func() {
			errCh <- RunProxy(context.Background(), "modalbox-api", store, lc, nil, inR, outW, &stderr)
		}()

		go func() {
			_, _ = inW.Write(payload)
		}()

		got := make([]byte, len(payload))
		if _, err := io.ReadFull(outR, got); err != nil {
			t.Fatalf("read fallback payload failed: %v", err)
		}
		_ = inW.Close()

		if err := <-errCh; err != nil {
			t.Fatalf("RunProxy fallback failed: %v", err)
		}
		_ = outW.Close()

		if !bytes.Equal(got, payload) {
			t.Fatalf("fallback binary payload mismatch")
		}
		if !strings.Contains(stderr.String(), "falling back to websocket") {
			t.Errorf("stderr = %q; want fallback log message", stderr.String())
		}
		if bytes.Contains(got, []byte("[modalbox]")) {
			t.Errorf("stdout contaminated with log text")
		}
	})

	t.Run("hub mode with nil lifecycle automatically uses WebSocket bridge", func(t *testing.T) {
		store := &fakeStore{forbidAllCalls: true, forbidAllCallsTest: t}
		hub := &fakeHub{
			wakeFn: func(ctx context.Context, name string) (*types.Box, error) {
				return &types.Box{
					Name:      name,
					SandboxID: "sx-hubws",
					Status:    types.StatusRunning,
					TunnelURL: srv.URL,
					AuthToken: token,
				}, nil
			},
		}

		payload := []byte("SSH-2.0-HubWS\r\n\x00\xFF\x01\x02")
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var stderr bytes.Buffer

		errCh := make(chan error, 1)
		go func() {
			errCh <- RunProxyWithOptions(context.Background(), "api", store, nil, hub, inR, outW, &stderr, ProxyOptions{})
		}()

		go func() {
			_, _ = inW.Write(payload)
		}()

		got := make([]byte, len(payload))
		if _, err := io.ReadFull(outR, got); err != nil {
			t.Fatalf("read hub WS payload failed: %v", err)
		}
		_ = inW.Close()

		if err := <-errCh; err != nil {
			t.Fatalf("hub WS RunProxyWithOptions failed: %v", err)
		}
		_ = outW.Close()

		if !bytes.Equal(got, payload) {
			t.Fatalf("hub WS payload mismatch: got %x want %x", got, payload)
		}
	})

	t.Run("MODALBOX_SSH_TRANSPORT=ws forces WebSocket without calling ExecStream", func(t *testing.T) {
		t.Setenv("MODALBOX_SSH_TRANSPORT", "ws")

		box := &types.Box{
			Name:      "api",
			SandboxID: "sx-forcews",
			Status:    types.StatusRunning,
			TunnelURL: srv.URL,
			AuthToken: token,
		}
		store := newFakeStore(box)
		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				t.Error("ExecStream must not be called when MODALBOX_SSH_TRANSPORT=ws")
				return nil, errors.New("unexpected exec call")
			},
		}

		payload := []byte("SSH-2.0-ForceWS\r\n\x00\xFF")
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var stderr bytes.Buffer

		errCh := make(chan error, 1)
		go func() {
			errCh <- RunProxy(context.Background(), "api", store, lc, nil, inR, outW, &stderr)
		}()

		go func() {
			_, _ = inW.Write(payload)
		}()

		got := make([]byte, len(payload))
		if _, err := io.ReadFull(outR, got); err != nil {
			t.Fatalf("read forced WS payload failed: %v", err)
		}
		_ = inW.Close()

		if err := <-errCh; err != nil {
			t.Fatalf("RunProxy ForceWS failed: %v", err)
		}
		_ = outW.Close()

		if !bytes.Equal(got, payload) {
			t.Fatalf("forced WS payload mismatch: got %x want %x", got, payload)
		}
		if lc.execStreamCalls != 0 {
			t.Fatalf("execStreamCalls = %d; want 0", lc.execStreamCalls)
		}
	})

	t.Run("server normal closure exits cleanly while stdin remains open", func(t *testing.T) {
		oneShotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			_ = conn.Write(r.Context(), websocket.MessageBinary, []byte("SSH-2.0-DONE\r\n"))
			_ = conn.Close(websocket.StatusNormalClosure, "session ended")
		}))
		defer oneShotSrv.Close()

		inR, inW := io.Pipe()
		defer inW.Close()
		var stdout, stderr bytes.Buffer

		err := RunWSBridge(context.Background(), oneShotSrv.URL, "", inR, &stdout, &stderr)
		if err != nil {
			t.Fatalf("RunWSBridge returned error on normal server close: %v", err)
		}
		if stdout.String() != "SSH-2.0-DONE\r\n" {
			t.Fatalf("stdout = %q; want SSH-2.0-DONE\\r\\n", stdout.String())
		}
	})

	t.Run("context cancellation unblocks idle WebSocket bridge", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		inR, inW := io.Pipe()
		defer inW.Close()
		var stdout, stderr bytes.Buffer

		errCh := make(chan error, 1)
		go func() {
			errCh <- RunWSBridge(ctx, srv.URL, token, inR, &stdout, &stderr)
		}()

		time.Sleep(25 * time.Millisecond)
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("RunWSBridge error = %v; want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("RunWSBridge hung on context cancel")
		}
	})
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

func TestBuildHubSSHWebSocketURL(t *testing.T) {
	tests := []struct {
		hubURL  string
		boxName string
		want    string
		wantErr bool
	}{
		{
			hubURL:  "https://mac-mini.tailnet.ts.net",
			boxName: "api",
			want:    "wss://mac-mini.tailnet.ts.net/api/v1/boxes/api/ssh",
		},
		{
			hubURL:  "https://mac-mini.tailnet.ts.net/",
			boxName: "api",
			want:    "wss://mac-mini.tailnet.ts.net/api/v1/boxes/api/ssh",
		},
		{
			hubURL:  "http://127.0.0.1:4321",
			boxName: "dev-1",
			want:    "ws://127.0.0.1:4321/api/v1/boxes/dev-1/ssh",
		},
		{
			hubURL:  "https://hub.example.com/modalbox/v2",
			boxName: "api",
			want:    "wss://hub.example.com/modalbox/v2/api/v1/boxes/api/ssh",
		},
		{
			hubURL:  "https://hub.example.com/modalbox/v2/",
			boxName: "api",
			want:    "wss://hub.example.com/modalbox/v2/api/v1/boxes/api/ssh",
		},
		{
			hubURL:  "wss://hub.example.com",
			boxName: "gpu-0",
			want:    "wss://hub.example.com/api/v1/boxes/gpu-0/ssh",
		},
		{
			hubURL:  "ws://127.0.0.1:4321/sub/",
			boxName: "api",
			want:    "ws://127.0.0.1:4321/sub/api/v1/boxes/api/ssh",
		},
		{
			hubURL:  "wss://hub.example.com/api/v1/boxes/api/ssh",
			boxName: "api",
			want:    "wss://hub.example.com/api/v1/boxes/api/ssh",
		},
		{
			hubURL:  "https://hub.example.com/base",
			boxName: "a/b c",
			want:    "wss://hub.example.com/base/api/v1/boxes/a%2Fb%20c/ssh",
		},
		{
			hubURL:  "https://hub.example.com/#frag",
			boxName: "api",
			want:    "wss://hub.example.com/api/v1/boxes/api/ssh",
		},
		{hubURL: "", boxName: "api", wantErr: true},
		{hubURL: "https://hub.example.com", boxName: "", wantErr: true},
		{hubURL: "ftp://hub.example.com", boxName: "api", wantErr: true},
		{hubURL: "https://", boxName: "api", wantErr: true},
		{hubURL: "hub.example.com", boxName: "api", wantErr: true},
		{hubURL: "://bad", boxName: "api", wantErr: true},
	}

	for _, tc := range tests {
		got, err := BuildHubSSHWebSocketURL(tc.hubURL, tc.boxName)
		if tc.wantErr {
			if err == nil {
				t.Errorf("BuildHubSSHWebSocketURL(%q, %q) = %q, nil; want error", tc.hubURL, tc.boxName, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("BuildHubSSHWebSocketURL(%q, %q) unexpected error: %v", tc.hubURL, tc.boxName, err)
			continue
		}
		if got != tc.want {
			t.Errorf("BuildHubSSHWebSocketURL(%q, %q) = %q; want %q", tc.hubURL, tc.boxName, got, tc.want)
		}
	}
}

func newHubWSEchoServer(t *testing.T, expectedPath, expectedToken string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var verified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != expectedPath {
			http.Error(w, "wrong path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if expectedToken != "" {
			if r.Header.Get("Authorization") != "Bearer "+expectedToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		verified.Add(1)

		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(-1)

		for {
			msgType, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if msgType != websocket.MessageBinary {
				_ = conn.Close(websocket.StatusUnsupportedData, "binary only")
				return
			}
			if err := conn.Write(r.Context(), websocket.MessageBinary, data); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &verified
}

func TestRunProxyHubWebSocketSSH(t *testing.T) {
	const hubToken = "hub-secret-bearer-token-99"

	t.Run("hub mode with HubURL and nil lifecycle dials hub WS endpoint directly", func(t *testing.T) {
		srv, verified := newHubWSEchoServer(t, "/api/v1/boxes/api/ssh", hubToken)

		store := &fakeStore{forbidAllCalls: true, forbidAllCallsTest: t}
		hub := &fakeHub{
			wakeFn: func(ctx context.Context, name string) (*types.Box, error) {
				t.Errorf("unexpected hub.WakeBox(%q) call when dialing hub WS SSH directly", name)
				return nil, errors.New("unexpected WakeBox")
			},
		}

		payload := buildBinarySSHPayload(96*1024+211, 0x77)
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var stderr bytes.Buffer

		errCh := make(chan error, 1)
		go func() {
			errCh <- RunProxyWithOptions(
				context.Background(),
				"modalbox-api",
				store,
				nil,
				hub,
				inR,
				outW,
				&stderr,
				ProxyOptions{
					HubURL:   srv.URL,
					HubToken: hubToken,
				},
			)
		}()

		writeErrCh := make(chan error, 1)
		go func() {
			for off := 0; off < len(payload); {
				end := off + 6143
				if end > len(payload) {
					end = len(payload)
				}
				if _, err := inW.Write(payload[off:end]); err != nil {
					writeErrCh <- err
					return
				}
				off = end
			}
			writeErrCh <- nil
		}()

		got := make([]byte, len(payload))
		if _, err := io.ReadFull(outR, got); err != nil {
			t.Fatalf("read hub WS payload failed: %v", err)
		}
		if err := <-writeErrCh; err != nil {
			t.Fatalf("write hub WS payload failed: %v", err)
		}
		_ = inW.Close()

		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("RunProxyWithOptions hub WS failed: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("RunProxyWithOptions hub WS hung on stdin EOF")
		}
		_ = outW.Close()

		if !bytes.Equal(got, payload) {
			t.Fatalf("hub WS binary payload mismatch (len=%d)", len(got))
		}
		if bytes.Contains(got, []byte("[modalbox]")) {
			t.Fatalf("stdout contaminated with modalbox log text")
		}
		if verified.Load() != 1 {
			t.Fatalf("hub WS endpoint verified count = %d; want 1", verified.Load())
		}
		if hub.wakeCalls != 0 {
			t.Fatalf("hub.WakeBox calls = %d; want 0 for direct hub WS", hub.wakeCalls)
		}
		if !strings.Contains(stderr.String(), "[modalbox] connecting to api via hub...") {
			t.Errorf("stderr = %q; want hub connecting log", stderr.String())
		}
		if !strings.Contains(stderr.String(), "[modalbox] connected to api via hub") {
			t.Errorf("stderr = %q; want hub connected log", stderr.String())
		}
	})

	t.Run("hub mode with ForceWS dials hub WS endpoint even when lifecycle is non-nil", func(t *testing.T) {
		srv, verified := newHubWSEchoServer(t, "/prefix/api/v1/boxes/api/ssh", hubToken)

		store := &fakeStore{forbidAllCalls: true, forbidAllCallsTest: t}
		hub := &fakeHub{
			wakeFn: func(ctx context.Context, name string) (*types.Box, error) {
				t.Errorf("unexpected hub.WakeBox(%q) call when ForceWS dials hub directly", name)
				return nil, errors.New("unexpected WakeBox")
			},
		}
		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				t.Error("ExecStream must not be called when ForceWS is true with HubURL")
				return nil, errors.New("unexpected ExecStream")
			},
		}

		payload := buildBinarySSHPayload(48*1024+99, 0x91)
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var stderr bytes.Buffer

		errCh := make(chan error, 1)
		go func() {
			errCh <- RunProxyWithOptions(
				context.Background(),
				"api",
				store,
				lc,
				hub,
				inR,
				outW,
				&stderr,
				ProxyOptions{
					ForceWS:  true,
					HubURL:   srv.URL + "/prefix/",
					HubToken: hubToken,
				},
			)
		}()

		go func() {
			_, _ = inW.Write(payload)
		}()

		got := make([]byte, len(payload))
		if _, err := io.ReadFull(outR, got); err != nil {
			t.Fatalf("read ForceWS hub payload failed: %v", err)
		}
		_ = inW.Close()

		if err := <-errCh; err != nil {
			t.Fatalf("RunProxyWithOptions ForceWS hub failed: %v", err)
		}
		_ = outW.Close()

		if !bytes.Equal(got, payload) {
			t.Fatalf("ForceWS hub payload mismatch")
		}
		if bytes.Contains(got, []byte("[modalbox]")) {
			t.Fatalf("stdout contaminated with log bytes")
		}
		if verified.Load() != 1 {
			t.Fatalf("hub WS endpoint verified count = %d; want 1", verified.Load())
		}
		if lc.execStreamCalls != 0 || lc.ensureRunningCalls != 0 {
			t.Fatalf("expected zero lifecycle calls, got exec=%d ensure=%d", lc.execStreamCalls, lc.ensureRunningCalls)
		}
	})

	t.Run("ExecStream failure with FallbackWS and HubURL falls back to hub WS", func(t *testing.T) {
		srv, verified := newHubWSEchoServer(t, "/api/v1/boxes/api/ssh", hubToken)

		store := &fakeStore{forbidAllCalls: true, forbidAllCallsTest: t}
		hub := &fakeHub{
			wakeFn: func(ctx context.Context, name string) (*types.Box, error) {
				return &types.Box{
					Name:      name,
					SandboxID: "sx-hubfb",
					Status:    types.StatusRunning,
				}, nil
			},
		}
		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				return nil, errors.New("modal exec unavailable")
			},
		}

		payload := []byte("SSH-2.0-HubFallback\r\n\x00\xFF\x7F")
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var stderr bytes.Buffer

		errCh := make(chan error, 1)
		go func() {
			errCh <- RunProxyWithOptions(
				context.Background(),
				"modalbox-api",
				store,
				lc,
				hub,
				inR,
				outW,
				&stderr,
				ProxyOptions{
					FallbackWS: true,
					HubURL:     srv.URL,
					HubToken:   hubToken,
				},
			)
		}()

		go func() {
			_, _ = inW.Write(payload)
		}()

		got := make([]byte, len(payload))
		if _, err := io.ReadFull(outR, got); err != nil {
			t.Fatalf("read hub fallback payload failed: %v", err)
		}
		_ = inW.Close()

		if err := <-errCh; err != nil {
			t.Fatalf("RunProxyWithOptions hub fallback failed: %v", err)
		}
		_ = outW.Close()

		if !bytes.Equal(got, payload) {
			t.Fatalf("hub fallback payload mismatch: got %x want %x", got, payload)
		}
		if verified.Load() != 1 {
			t.Fatalf("hub WS endpoint verified count = %d; want 1", verified.Load())
		}
		if !strings.Contains(stderr.String(), "falling back to hub websocket") {
			t.Errorf("stderr = %q; want hub websocket fallback message", stderr.String())
		}
	})

	t.Run("rejects wrong hub bearer token without polluting stdout", func(t *testing.T) {
		srv, _ := newHubWSEchoServer(t, "/api/v1/boxes/api/ssh", hubToken)
		wsURL, err := BuildHubSSHWebSocketURL(srv.URL, "api")
		if err != nil {
			t.Fatalf("BuildHubSSHWebSocketURL failed: %v", err)
		}

		var stdout, stderr bytes.Buffer
		err = RunWSBridgeURL(context.Background(), wsURL, "wrong-hub-token", bytes.NewReader(nil), &stdout, &stderr)
		if err == nil {
			t.Fatal("expected dial error for wrong hub token, got nil")
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout must be empty on dial failure, got %q", stdout.String())
		}
	})
}

func TestRunProxyBoundedShutdownWait(t *testing.T) {
	prevTimeout := shutdownWaitTimeout
	shutdownWaitTimeout = 60 * time.Millisecond
	defer func() { shutdownWaitTimeout = prevTimeout }()

	t.Run("WaitContext blocking until ctx.Done returns cleanly after timeout", func(t *testing.T) {
		box := &types.Box{Name: "api", SandboxID: "sx-wait1", Status: types.StatusRunning}
		store := newFakeStore(box)

		var waitCtxErr error
		var waitMu sync.Mutex

		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				rErr, wErr := io.Pipe()
				t.Cleanup(func() { _ = wErr.Close() })
				return &types.ExecPipes{
					Stdin:  nopWriteCloser{},
					Stdout: io.NopCloser(bytes.NewReader([]byte("SSH-2.0-EOF\r\n\x00\xFF"))),
					Stderr: rErr,
					WaitContextFunc: func(wctx context.Context) (int, error) {
						<-wctx.Done()
						waitMu.Lock()
						waitCtxErr = wctx.Err()
						waitMu.Unlock()
						return -1, wctx.Err()
					},
				}, nil
			},
		}

		var stdout, stderr bytes.Buffer
		start := time.Now()
		err := RunProxyWithOptions(
			context.Background(),
			"modalbox-api",
			store,
			lc,
			nil,
			bytes.NewReader(nil),
			&stdout,
			&stderr,
			ProxyOptions{Verbose: false},
		)
		elapsed := time.Since(start)

		if err != nil {
			t.Fatalf("expected clean nil return on bounded shutdown timeout; got %v", err)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("RunProxyWithOptions took %v; expected bounded return near %v", elapsed, shutdownWaitTimeout)
		}
		if !bytes.Equal(stdout.Bytes(), []byte("SSH-2.0-EOF\r\n\x00\xFF")) {
			t.Fatalf("stdout = %x; want exact SSH bytes only", stdout.Bytes())
		}
		waitMu.Lock()
		gotWaitErr := waitCtxErr
		waitMu.Unlock()
		if !errors.Is(gotWaitErr, context.DeadlineExceeded) {
			t.Fatalf("WaitContext received err = %v; want context.DeadlineExceeded", gotWaitErr)
		}
		if strings.Contains(stderr.String(), "timed out") {
			t.Errorf("stderr unexpectedly logged verbose timeout diagnostic when Verbose=false: %q", stderr.String())
		}
	})

	t.Run("verbose mode logs diagnostic to stderr on shutdown wait timeout", func(t *testing.T) {
		box := &types.Box{Name: "api", SandboxID: "sx-wait2", Status: types.StatusRunning}
		store := newFakeStore(box)

		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				return &types.ExecPipes{
					Stdin:  nopWriteCloser{},
					Stdout: io.NopCloser(bytes.NewReader([]byte("SSH-2.0-VERB\r\n"))),
					Stderr: io.NopCloser(bytes.NewReader(nil)),
					WaitContextFunc: func(wctx context.Context) (int, error) {
						<-wctx.Done()
						return 255, nil
					},
				}, nil
			},
		}

		var stdout, stderr bytes.Buffer
		start := time.Now()
		err := RunProxyWithOptions(
			context.Background(),
			"api",
			store,
			lc,
			nil,
			bytes.NewReader(nil),
			&stdout,
			&stderr,
			ProxyOptions{Verbose: true},
		)
		elapsed := time.Since(start)

		if err != nil {
			t.Fatalf("expected clean nil return; got %v", err)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("RunProxyWithOptions took %v; expected bounded return", elapsed)
		}
		if stdout.String() != "SSH-2.0-VERB\r\n" {
			t.Fatalf("stdout = %q; want pure SSH stream only", stdout.String())
		}
		if !strings.Contains(stderr.String(), "timed out") {
			t.Errorf("stderr = %q; want timeout diagnostic when Verbose=true", stderr.String())
		}
	})

	t.Run("unresponsive WaitFunc still returns cleanly after timeout", func(t *testing.T) {
		box := &types.Box{Name: "api", SandboxID: "sx-wait3", Status: types.StatusRunning}
		store := newFakeStore(box)
		unblock := make(chan struct{})
		defer close(unblock)

		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				return &types.ExecPipes{
					Stdin:  nopWriteCloser{},
					Stdout: io.NopCloser(bytes.NewReader([]byte("ok"))),
					Stderr: io.NopCloser(bytes.NewReader(nil)),
					WaitFunc: func() error {
						<-unblock
						return nil
					},
				}, nil
			},
		}

		var stdout, stderr bytes.Buffer
		start := time.Now()
		err := RunProxyWithOptions(
			context.Background(),
			"api",
			store,
			lc,
			nil,
			bytes.NewReader(nil),
			&stdout,
			&stderr,
			ProxyOptions{Verbose: true},
		)
		elapsed := time.Since(start)

		if err != nil {
			t.Fatalf("expected clean nil return for hung WaitFunc; got %v", err)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("RunProxyWithOptions took %v; expected bounded return", elapsed)
		}
		if stdout.String() != "ok" {
			t.Fatalf("stdout = %q; want ok", stdout.String())
		}
	})
}

// delayedReader sleeps before its first Read, simulating remote sshd latency.
type delayedReader struct {
	r     io.Reader
	delay time.Duration
	slept bool
}

func (d *delayedReader) Read(p []byte) (int, error) {
	if !d.slept {
		d.slept = true
		time.Sleep(d.delay)
	}
	return d.r.Read(p)
}

func TestRunProxyRecordsTimingPhases(t *testing.T) {
	const firstByteDelay = 20 * time.Millisecond
	banner := []byte("SSH-2.0-OpenSSH_9.8\r\n\x00\xff")

	tests := []struct {
		name         string
		withRecorder bool
		withCallback bool
		stdout       []byte
		execErr      error
		wantPhases   []string
		wantCalls    int32
	}{
		{
			name:         "recorder and callback",
			withRecorder: true,
			withCallback: true,
			stdout:       banner,
			wantPhases:   []string{"proxy.wake", "proxy.exec_start", "proxy.first_byte"},
			wantCalls:    1,
		},
		{
			name:         "recorder only",
			withRecorder: true,
			stdout:       banner,
			wantPhases:   []string{"proxy.wake", "proxy.exec_start", "proxy.first_byte"},
		},
		{
			name:         "callback only",
			withCallback: true,
			stdout:       banner,
			wantCalls:    1,
		},
		{
			name:   "neither recorder nor callback",
			stdout: banner,
		},
		{
			name:         "remote stdout closes without bytes",
			withRecorder: true,
			withCallback: true,
			wantPhases:   []string{"proxy.wake", "proxy.exec_start"},
		},
		{
			name:         "exec start fails",
			withRecorder: true,
			withCallback: true,
			execErr:      errors.New("exec refused"),
			wantPhases:   []string{"proxy.wake", "proxy.exec_start"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore(&types.Box{Name: "api", SandboxID: "sx-t1", Status: types.StatusPaused})
			lc := &fakeLifecycle{
				execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
					if tt.execErr != nil {
						return nil, tt.execErr
					}
					// One byte per Read so the hook sees many reads.
					src := &delayedReader{r: iotest.OneByteReader(bytes.NewReader(tt.stdout)), delay: firstByteDelay}
					return &types.ExecPipes{
						Stdin:  &trackingWriteCloser{WriteCloser: nopWriteCloser{}},
						Stdout: io.NopCloser(src),
						Stderr: io.NopCloser(bytes.NewReader(nil)),
						WaitContextFunc: func(ctx context.Context) (int, error) {
							return 0, nil
						},
					}, nil
				},
			}

			ctx := context.Background()
			var rec *timing.Recorder
			if tt.withRecorder {
				rec = timing.NewRecorder()
				ctx = timing.WithRecorder(ctx, rec)
			}
			var calls atomic.Int32
			opts := ProxyOptions{}
			if tt.withCallback {
				opts.OnFirstByte = func() {
					calls.Add(1)
					if rec != nil {
						phases := rec.Phases()
						if len(phases) == 0 || phases[len(phases)-1].Name != "proxy.first_byte" {
							t.Errorf("OnFirstByte ran before proxy.first_byte was recorded: %+v", phases)
						}
					}
				}
			}

			var stdout, stderr bytes.Buffer
			err := RunProxyWithOptions(ctx, "api", store, lc, nil, bytes.NewReader(nil), &stdout, &stderr, opts)
			if tt.execErr != nil {
				if !errors.Is(err, tt.execErr) {
					t.Fatalf("RunProxyWithOptions error = %v, want %v", err, tt.execErr)
				}
			} else if err != nil {
				t.Fatalf("RunProxyWithOptions failed: %v", err)
			}

			if !bytes.Equal(stdout.Bytes(), tt.stdout) {
				t.Fatalf("stdout = %q; want exactly the remote bytes %q", stdout.Bytes(), tt.stdout)
			}
			if got := calls.Load(); got != tt.wantCalls {
				t.Fatalf("OnFirstByte calls = %d, want %d", got, tt.wantCalls)
			}

			var gotPhases []string
			for _, p := range rec.Phases() {
				gotPhases = append(gotPhases, p.Name)
				if p.Name == "proxy.first_byte" && p.Duration() < firstByteDelay {
					t.Errorf("proxy.first_byte = %v, want >= %v", p.Duration(), firstByteDelay)
				}
			}
			if strings.Join(gotPhases, ",") != strings.Join(tt.wantPhases, ",") {
				t.Fatalf("phases = %v, want %v", gotPhases, tt.wantPhases)
			}
		})
	}
}
