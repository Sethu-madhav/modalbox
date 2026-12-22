package proxy

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Sethu-madhav/modalbox/internal/stream"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// rttExecStdin models Modal exec stdin: each Write is one awaited RPC of a
// fixed latency, Close sends EOF.
type rttExecStdin struct {
	latency time.Duration

	active  atomic.Int32
	overlap atomic.Bool
	writes  atomic.Int32
	closes  atomic.Int32

	closedOnce sync.Once
	closed     chan struct{}

	mu         sync.Mutex
	data       bytes.Buffer
	lenAtClose int
}

func (s *rttExecStdin) Write(p []byte) (int, error) {
	if s.active.Add(1) != 1 {
		s.overlap.Store(true)
	}
	defer s.active.Add(-1)
	s.writes.Add(1)
	time.Sleep(s.latency)
	s.mu.Lock()
	s.data.Write(p)
	s.mu.Unlock()
	return len(p), nil
}

func (s *rttExecStdin) Close() error {
	if s.active.Add(1) != 1 {
		s.overlap.Store(true)
	}
	defer s.active.Add(-1)
	s.closes.Add(1)
	s.mu.Lock()
	s.lenAtClose = s.data.Len()
	s.mu.Unlock()
	s.closedOnce.Do(func() { close(s.closed) })
	return nil
}

// TestHubBoxSSHCoalescesExecStdin sends an upload as 32 KiB WebSocket frames
// (what ssh-proxy's WebSocket client sends) through the hub into a stdin whose
// every Write costs a round trip.
func TestHubBoxSSHCoalescesExecStdin(t *testing.T) {
	t.Setenv(stream.ExecStdinChunkEnv, "")
	const (
		hubToken = "hub-ssh-coalesce-token"
		rtt      = 5 * time.Millisecond
		frame    = 32 * 1024
		size     = 2 * 1024 * 1024
	)
	upload := make([]byte, size)
	_, _ = rand.New(rand.NewSource(3)).Read(upload)

	stdin := &rttExecStdin{latency: rtt, closed: make(chan struct{})}
	store := newMemStore(&types.Box{Name: "gpu", SandboxID: "sb-gpu", Status: types.StatusRunning})
	lc := &mockLifecycle{
		execStreamF: func(_ context.Context, _ *types.Box, _ []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
			stdoutR, stdoutW := io.Pipe()
			go func() {
				<-stdin.closed
				_ = stdoutW.Close()
			}()
			return &types.ExecPipes{
				Stdin:           stdin,
				Stdout:          stdoutR,
				WaitContextFunc: func(context.Context) (int, error) { return 0, nil },
			}, nil
		},
	}
	srv, err := NewServer(ServerConfig{HubToken: hubToken, Store: store, Lifecycle: lc})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/boxes/gpu/ssh"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + hubToken}},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	start := time.Now()
	for off := 0; off < size; off += frame {
		if err := conn.Write(ctx, websocket.MessageBinary, upload[off:off+frame]); err != nil {
			t.Fatalf("write frame at %d: %v", off, err)
		}
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	select {
	case <-stdin.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("remote stdin was not closed after the client finished")
	}
	elapsed := time.Since(start)

	stdin.mu.Lock()
	defer stdin.mu.Unlock()
	if !bytes.Equal(stdin.data.Bytes(), upload) {
		t.Fatalf("remote stdin got %d bytes that differ from the %d sent", stdin.data.Len(), size)
	}
	if stdin.lenAtClose != size {
		t.Fatalf("EOF sent after %d bytes, want after all %d", stdin.lenAtClose, size)
	}
	if stdin.closes.Load() != 1 {
		t.Fatalf("remote stdin closed %d times, want 1", stdin.closes.Load())
	}
	if stdin.overlap.Load() {
		t.Fatal("remote stdin Write and Close overlapped")
	}
	t.Logf("hub ssh upload of %d KiB in %d frames, %v per stdin Write: %d stdin writes, %v (uncoalesced would be %d writes, >= %v)",
		size/1024, size/frame, rtt, stdin.writes.Load(), elapsed.Round(time.Millisecond), size/frame, time.Duration(size/frame)*rtt)
	// Full chunks would be size/DefaultExecStdinChunk writes, but on a busy machine
	// the frames arrive too slowly to fill every one.
	if got, max := stdin.writes.Load(), int32(size/frame/2); got > max {
		t.Fatalf("stdin writes = %d, want <= %d", got, max)
	}
}
