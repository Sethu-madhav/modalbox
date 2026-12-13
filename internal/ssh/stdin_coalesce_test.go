package ssh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/stream"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// rttStdin models Modal exec stdin (cpStdin in the SDK): each Write is one
// awaited RPC of a fixed latency, and Close sends EOF. It records whether
// Write and Close ever ran concurrently.
type rttStdin struct {
	latency time.Duration
	gate    chan struct{}
	started chan struct{}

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

func newRTTStdin(latency time.Duration) *rttStdin {
	return &rttStdin{latency: latency, closed: make(chan struct{})}
}

func (s *rttStdin) Write(p []byte) (int, error) {
	if s.active.Add(1) != 1 {
		s.overlap.Store(true)
	}
	defer s.active.Add(-1)
	s.writes.Add(1)
	if s.started != nil {
		select {
		case s.started <- struct{}{}:
		default:
		}
	}
	time.Sleep(s.latency)
	if s.gate != nil {
		<-s.gate
	}
	s.mu.Lock()
	s.data.Write(p)
	s.mu.Unlock()
	return len(p), nil
}

func (s *rttStdin) Close() error {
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

// TestRunProxyCoalescesExecStdinWrites pushes an upload through
// RunProxyWithOptions into a stdin whose every Write costs a round trip, with
// coalescing on (the default) and off, and prints both.
func TestRunProxyCoalescesExecStdinWrites(t *testing.T) {
	const (
		rtt  = 5 * time.Millisecond
		size = 2 * 1024 * 1024
	)
	upload := make([]byte, size)
	_, _ = rand.New(rand.NewSource(42)).Read(upload)

	run := func(t *testing.T) (*rttStdin, time.Duration) {
		box := &types.Box{Name: "gpu", SandboxID: "sb-gpu", Status: types.StatusRunning}
		stdin := newRTTStdin(rtt)
		lc := &fakeLifecycle{
			execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
				rOut, wOut := io.Pipe()
				go func() {
					// sshd answers once it has seen stdin EOF.
					<-stdin.closed
					_, _ = wOut.Write([]byte("bye"))
					_ = wOut.Close()
				}()
				return &types.ExecPipes{
					Stdin:           stdin,
					Stdout:          rOut,
					Stderr:          io.NopCloser(bytes.NewReader(nil)),
					WaitContextFunc: func(context.Context) (int, error) { return 0, nil },
				}, nil
			},
		}
		var out, errOut bytes.Buffer
		start := time.Now()
		err := RunProxyWithOptions(context.Background(), "gpu", newFakeStore(box), lc, nil,
			bytes.NewReader(upload), &out, &errOut, ProxyOptions{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("RunProxyWithOptions: %v", err)
		}
		if out.String() != "bye" {
			t.Fatalf("stdout = %q, want bye", out.String())
		}
		stdin.mu.Lock()
		defer stdin.mu.Unlock()
		if !bytes.Equal(stdin.data.Bytes(), upload) {
			t.Fatalf("remote stdin got %d bytes that differ from the %d uploaded", stdin.data.Len(), size)
		}
		if stdin.lenAtClose != size {
			t.Fatalf("EOF sent after %d bytes, want after all %d", stdin.lenAtClose, size)
		}
		if n := stdin.closes.Load(); n != 1 {
			t.Fatalf("remote stdin closed %d times, want 1", n)
		}
		if stdin.overlap.Load() {
			t.Fatal("remote stdin Write and Close overlapped")
		}
		return stdin, elapsed
	}

	t.Setenv(stream.ExecStdinChunkEnv, "off")
	off, offDur := run(t)
	t.Setenv(stream.ExecStdinChunkEnv, "")
	on, onDur := run(t)

	mib := float64(size) / (1 << 20)
	t.Logf("ssh-proxy upload of %d KiB, %v per stdin Write:", size/1024, rtt)
	t.Logf("  coalescing off: %3d stdin writes, %8v, %6.2f MiB/s", off.writes.Load(), offDur.Round(time.Millisecond), mib/offDur.Seconds())
	t.Logf("  coalescing on:  %3d stdin writes, %8v, %6.2f MiB/s", on.writes.Load(), onDur.Round(time.Millisecond), mib/onDur.Seconds())

	if got, want := off.writes.Load(), int32(size/copyBufSize); got != want {
		t.Fatalf("uncoalesced stdin writes = %d, want %d (one per 32 KiB read)", got, want)
	}
	if got, max := on.writes.Load(), int32(size/stream.DefaultExecStdinChunk+3); got > max {
		t.Fatalf("coalesced stdin writes = %d, want <= %d", got, max)
	}
}

// TestRunProxyCancelDoesNotCloseStdinUnderInFlightWrite cancels a session
// while a stdin RPC is hung. ssh-proxy must return promptly, and EOF must
// follow the hung write instead of racing it (cpStdin's offset is not
// synchronized in the SDK).
func TestRunProxyCancelDoesNotCloseStdinUnderInFlightWrite(t *testing.T) {
	t.Setenv(stream.ExecStdinChunkEnv, "")
	box := &types.Box{Name: "api", SandboxID: "sx-api", Status: types.StatusRunning}
	stdin := newRTTStdin(0)
	stdin.gate = make(chan struct{})
	stdin.started = make(chan struct{}, 1)

	rOut, wOut := io.Pipe()
	defer wOut.Close()
	lc := &fakeLifecycle{
		execStreamFn: func(ctx context.Context, b *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
			return &types.ExecPipes{
				Stdin:  stdin,
				Stdout: rOut,
				WaitContextFunc: func(ctx context.Context) (int, error) {
					<-ctx.Done()
					return 255, nil
				},
			}, nil
		},
	}

	localR, localW := io.Pipe()
	defer localW.Close()
	go func() {
		_, _ = localW.Write(bytes.Repeat([]byte{0xAB}, 256*1024))
	}()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		var out, errOut bytes.Buffer
		errCh <- RunProxyWithOptions(ctx, "api", newFakeStore(box), lc, nil, localR, &out, &errOut, ProxyOptions{})
	}()

	select {
	case <-stdin.started:
	case <-time.After(2 * time.Second):
		t.Fatal("no stdin write started")
	}
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunProxyWithOptions = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunProxyWithOptions hung on a stdin write in flight")
	}
	if stdin.closes.Load() != 0 {
		t.Fatal("remote stdin was closed while a write was still in flight")
	}

	close(stdin.gate)
	select {
	case <-stdin.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("remote stdin was never closed after the in-flight write returned")
	}
	if n := stdin.writes.Load(); n != 1 {
		t.Fatalf("stdin writes = %d, want only the one in flight at cancel", n)
	}
	if stdin.overlap.Load() {
		t.Fatal("remote stdin Write and Close overlapped")
	}
}
