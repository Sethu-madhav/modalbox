package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slowStdin stands in for Modal exec stdin: every Write is one blocking round
// trip of a fixed latency (optionally held on a gate), and Close is one more.
// It records what it was given and fails the test's invariants if Write and
// Close ever overlap.
type slowStdin struct {
	latency time.Duration
	gate    chan struct{} // when set, each Write also waits for a receive or close
	failAt  int           // 1-based Write that fails; 0 never
	failErr error

	started chan struct{} // receives once per Write start (non-blocking)

	active  atomic.Int32
	overlap atomic.Bool
	closes  atomic.Int32
	writes  atomic.Int32

	mu         sync.Mutex
	data       bytes.Buffer
	chunks     []int
	lenAtClose int
}

func (s *slowStdin) enter() {
	if s.active.Add(1) != 1 {
		s.overlap.Store(true)
	}
}

func (s *slowStdin) Write(p []byte) (int, error) {
	s.enter()
	defer s.active.Add(-1)
	n := int(s.writes.Add(1))
	if s.started != nil {
		select {
		case s.started <- struct{}{}:
		default:
		}
	}
	if s.latency > 0 {
		time.Sleep(s.latency)
	}
	if s.gate != nil {
		<-s.gate
	}
	if s.failAt > 0 && n >= s.failAt {
		return 0, s.failErr
	}
	s.mu.Lock()
	s.data.Write(p)
	s.chunks = append(s.chunks, len(p))
	s.mu.Unlock()
	return len(p), nil
}

func (s *slowStdin) Close() error {
	s.enter()
	defer s.active.Add(-1)
	s.closes.Add(1)
	s.mu.Lock()
	s.lenAtClose = s.data.Len()
	s.mu.Unlock()
	return nil
}

func (s *slowStdin) snapshot() ([]byte, []int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.data.Bytes()...), append([]int(nil), s.chunks...), s.lenAtClose
}

func payload(n int, seed int64) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewSource(seed))
	_, _ = r.Read(b)
	return b
}

// pump copies src into dst the way ssh-proxy's copyBinary does: one Write per
// Read of at most 32 KiB.
func pump(dst io.Writer, src io.Reader) error {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func waitDone(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestCoalescingWriterKeystrokeIsSentImmediately(t *testing.T) {
	dst := &slowStdin{started: make(chan struct{}, 1)}
	w := NewCoalescingWriter(dst, 64*1024)
	defer w.Close()

	start := time.Now()
	if _, err := w.Write([]byte("a")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case <-dst.started:
	case <-time.After(time.Second):
		t.Fatal("an idle writer did not send a keystroke")
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("keystroke reached dst after %v; want no added delay", d)
	}
}

func TestCoalescingWriterBatchesWhileWriteInFlight(t *testing.T) {
	dst := &slowStdin{gate: make(chan struct{}), started: make(chan struct{}, 4)}
	w := NewCoalescingWriter(dst, 64*1024)

	if _, err := w.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	<-dst.started // "a" is in flight and held on the gate

	for _, s := range []string{"b", "c", "d", "ef"} {
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.Buffered(); got != 5 {
		t.Fatalf("Buffered = %d while a write is in flight, want 5", got)
	}
	close(dst.gate)
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, chunks, _ := dst.snapshot()
	if string(data) != "abcdef" {
		t.Fatalf("data = %q, want abcdef", data)
	}
	if fmt.Sprint(chunks) != "[1 5]" {
		t.Fatalf("dst writes = %v, want [1 5]: the first byte alone, then one batch", chunks)
	}
}

func TestCoalescingWriterOrderingWithMixedSizes(t *testing.T) {
	const maxChunk = 64 * 1024
	dst := &slowStdin{latency: 200 * time.Microsecond}
	w := NewCoalescingWriter(dst, maxChunk)

	r := rand.New(rand.NewSource(7))
	var want bytes.Buffer
	for i := 0; i < 400; i++ {
		var n int
		switch r.Intn(4) {
		case 0:
			n = 1 + r.Intn(700*1024) // larger than maxChunk, must be split
		case 1:
			n = 32 * 1024
		default:
			n = 1 + r.Intn(8) // keystroke-sized
		}
		p := payload(n, int64(i))
		want.Write(p)
		if nw, err := w.Write(p); err != nil || nw != n {
			t.Fatalf("Write #%d = (%d, %v), want (%d, nil)", i, nw, err, n)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, chunks, lenAtClose := dst.snapshot()
	if !bytes.Equal(data, want.Bytes()) {
		t.Fatalf("delivered %d bytes that differ from the %d written", len(data), want.Len())
	}
	for i, c := range chunks {
		if c <= 0 || c > maxChunk {
			t.Fatalf("dst write %d carried %d bytes, want 1..%d", i, c, maxChunk)
		}
	}
	if lenAtClose != want.Len() {
		t.Fatalf("dst closed after %d bytes, want after all %d", lenAtClose, want.Len())
	}
	if dst.closes.Load() != 1 {
		t.Fatalf("dst.Close called %d times, want 1", dst.closes.Load())
	}
	if dst.overlap.Load() {
		t.Fatal("dst.Write/Close overlapped")
	}
}

func TestCoalescingWriterConcurrentWritesStayContiguous(t *testing.T) {
	const (
		writers = 4
		perW    = 50
		size    = 3000
	)
	dst := &slowStdin{latency: 50 * time.Microsecond}
	w := NewCoalescingWriter(dst, 4096) // smaller than one Write: forces splits

	var wg sync.WaitGroup
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perW; i++ {
				p := bytes.Repeat([]byte{byte(g*perW + i)}, size)
				if _, err := w.Write(p); err != nil {
					t.Errorf("Write: %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	data, _, _ := dst.snapshot()
	if len(data) != writers*perW*size {
		t.Fatalf("got %d bytes, want %d", len(data), writers*perW*size)
	}
	seen := map[byte]bool{}
	for off := 0; off < len(data); off += size {
		run := data[off : off+size]
		if !bytes.Equal(run, bytes.Repeat(run[:1], size)) {
			t.Fatalf("Write at offset %d was interleaved with another", off)
		}
		if seen[run[0]] {
			t.Fatalf("Write %d delivered twice", run[0])
		}
		seen[run[0]] = true
	}
}

func TestCoalescingWriterCloseDeliversEOFOnceAfterAllBytes(t *testing.T) {
	dst := &slowStdin{latency: time.Millisecond}
	w := NewCoalescingWriter(dst, 16*1024)
	want := payload(200*1024, 3)
	if err := pump(w, bytes.NewReader(want)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := w.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
	}
	wg.Wait()
	w.Abort(errors.New("late abort")) // after a completed Close: no effect on dst
	if err := w.Close(); err != nil {
		t.Fatalf("repeated Close = %v, want nil", err)
	}

	data, _, lenAtClose := dst.snapshot()
	if !bytes.Equal(data, want) {
		t.Fatal("payload mismatch")
	}
	if lenAtClose != len(want) {
		t.Fatalf("EOF sent after %d bytes, want %d", lenAtClose, len(want))
	}
	if n := dst.closes.Load(); n != 1 {
		t.Fatalf("dst.Close called %d times, want exactly 1", n)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("Write after Close succeeded")
	}
	if dst.overlap.Load() {
		t.Fatal("dst.Write/Close overlapped")
	}
}

func TestCoalescingWriterEmptyClose(t *testing.T) {
	dst := &slowStdin{}
	w := NewCoalescingWriter(dst, 0)
	if n, err := w.Write(nil); n != 0 || err != nil {
		t.Fatalf("Write(nil) = (%d, %v)", n, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if dst.closes.Load() != 1 || dst.writes.Load() != 0 {
		t.Fatalf("closes=%d writes=%d, want 1 and 0", dst.closes.Load(), dst.writes.Load())
	}
}

func TestCoalescingWriterPropagatesMidStreamError(t *testing.T) {
	boom := errors.New("rpc failed")
	dst := &slowStdin{latency: 500 * time.Microsecond, failAt: 3, failErr: boom}
	w := NewCoalescingWriter(dst, 16*1024)

	want := payload(4*1024*1024, 11)
	err := pump(w, bytes.NewReader(want))
	if !errors.Is(err, boom) {
		t.Fatalf("pump error = %v, want the dst error", err)
	}
	if err := w.Close(); !errors.Is(err, boom) {
		t.Fatalf("Close = %v, want the dst error", err)
	}
	if _, err := w.Write([]byte("x")); !errors.Is(err, boom) {
		t.Fatalf("Write after failure = %v, want the dst error", err)
	}

	data, _, _ := dst.snapshot()
	if !bytes.Equal(data, want[:len(data)]) {
		t.Fatal("bytes delivered before the failure are not a prefix of the input")
	}
	if dst.writes.Load() != 3 {
		t.Fatalf("dst saw %d writes, want 3 (none after the failure)", dst.writes.Load())
	}
	if dst.closes.Load() != 1 {
		t.Fatalf("dst.Close called %d times, want 1", dst.closes.Load())
	}
	if dst.overlap.Load() {
		t.Fatal("dst.Write/Close overlapped")
	}
}

func TestCoalescingWriterAbortReleasesBlockedWriter(t *testing.T) {
	const maxChunk = 8 * 1024
	dst := &slowStdin{gate: make(chan struct{}), started: make(chan struct{}, 1)}
	w := NewCoalescingWriter(dst, maxChunk)

	writeErr := make(chan error, 1)
	go func() {
		_, err := w.Write(make([]byte, 10*maxChunk)) // fills the buffer and blocks
		writeErr <- err
	}()
	<-dst.started
	deadline := time.Now().Add(2 * time.Second)
	for w.Buffered() < maxChunk && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	w.Abort(ctx.Err())
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("Abort blocked for %v; it must not wait for the in-flight write", d)
	}

	select {
	case err := <-writeErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("blocked Write returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Abort did not release a Write blocked on backpressure")
	}
	if w.Buffered() != 0 {
		t.Fatalf("Buffered = %d after Abort, want 0", w.Buffered())
	}

	// The in-flight write still holds dst: Close must not overlap it.
	time.Sleep(20 * time.Millisecond)
	if dst.closes.Load() != 0 {
		t.Fatal("dst.Close ran while a dst.Write was still in flight")
	}
	close(dst.gate)
	waitDone(t, w.Done(), "dst.Close after Abort")
	if dst.closes.Load() != 1 {
		t.Fatalf("dst.Close called %d times, want 1", dst.closes.Load())
	}
	if dst.writes.Load() != 1 {
		t.Fatalf("dst saw %d writes after Abort, want only the one in flight", dst.writes.Load())
	}
	if err := w.Close(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close after Abort = %v, want the abort reason", err)
	}
	if dst.overlap.Load() {
		t.Fatal("dst.Write/Close overlapped")
	}
}

// Abort during a write returns at once, and dst is closed after that write.
func TestDirectStdinAbortDuringWrite(t *testing.T) {
	t.Setenv(ExecStdinChunkEnv, "off")
	dst := &slowStdin{gate: make(chan struct{}), started: make(chan struct{}, 1)}
	w := WrapExecStdin(dst)
	inFlight, queued := make(chan error, 1), make(chan error, 1)
	write := func(res chan<- error) { _, err := w.Write([]byte("x")); res <- err }
	go write(inFlight)
	waitDone(t, dst.started, "the first write")
	go write(queued)

	reason := errors.New("session ended")
	step := make(chan struct{})
	go func() {
		defer close(step)
		w.Abort(reason)
		if _, err := w.Write([]byte("late")); !errors.Is(err, reason) {
			t.Errorf("Write after Abort = %v", err)
		}
		w.Abort(nil) // the first reason stays
	}()
	waitDone(t, step, "Abort and a later Write, which must not wait for the write in flight")
	closed := make(chan error, 1)
	go func() { closed <- w.Close() }()
	select {
	case <-w.Done():
		t.Error("Done before the write in flight has returned")
	case <-time.After(20 * time.Millisecond):
	}
	if n := dst.closes.Load(); n != 0 {
		t.Errorf("dst.Close called %d times during a write", n)
	}

	close(dst.gate)
	waitDone(t, w.Done(), "dst.Close after the write")
	if err := <-inFlight; err != nil {
		t.Errorf("the write in flight = %v", err)
	}
	if err := <-queued; !errors.Is(err, reason) {
		t.Errorf("the waiting write = %v", err)
	}
	if err := <-closed; !errors.Is(err, reason) {
		t.Errorf("Close = %v", err)
	}
	if dst.writes.Load() != 1 || dst.closes.Load() != 1 || dst.overlap.Load() {
		t.Errorf("%d writes, %d closes, overlap %v", dst.writes.Load(), dst.closes.Load(), dst.overlap.Load())
	}
}

// unlockedStdin counts bytes without a lock, like the SDK's exec stdin, so the
// race detector sees calls that are not serialized.
type unlockedStdin struct{ offset, closes int }

func (u *unlockedStdin) Write(p []byte) (int, error) {
	if u.closes > 0 {
		return 0, io.ErrClosedPipe
	}
	u.offset += len(p)
	return len(p), nil
}

func (u *unlockedStdin) Close() error { u.offset++; u.closes++; return nil }

func TestDirectStdinSerializesCalls(t *testing.T) {
	t.Setenv(ExecStdinChunkEnv, "0")
	for i := range 200 {
		dst := &unlockedStdin{}
		w := WrapExecStdin(dst)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for {
					if _, err := w.Write([]byte("abc")); err != nil {
						return
					}
				}
			})
		}
		wg.Go(func() { _ = w.Close() })
		if i%2 == 0 {
			wg.Go(func() { w.Abort(nil) })
		}
		wg.Wait()
		waitDone(t, w.Done(), "dst.Close")
		if dst.closes != 1 || dst.offset%3 != 1 {
			t.Fatalf("closed %d times, offset %d", dst.closes, dst.offset)
		}
	}
}

func TestDirectStdinCloseReturnsItsError(t *testing.T) {
	t.Setenv(ExecStdinChunkEnv, "off")
	broken := errors.New("no such exec")
	w := WrapExecStdin(failingClose{broken})
	for range 2 {
		if err := w.Close(); !errors.Is(err, broken) {
			t.Errorf("Close = %v", err)
		}
	}
	if _, err := w.Write(nil); err == nil {
		t.Error("Write after Close succeeded")
	}
}

type failingClose struct{ err error }

func (failingClose) Write(p []byte) (int, error) { return len(p), nil }
func (f failingClose) Close() error              { return f.err }

func TestCoalescingWriterBackpressureBoundsMemory(t *testing.T) {
	const maxChunk = 32 * 1024
	gate := make(chan struct{})
	dst := &slowStdin{gate: gate, started: make(chan struct{}, 1)}
	w := NewCoalescingWriter(dst, maxChunk)

	want := payload(4*1024*1024, 5)
	var accepted atomic.Int64
	pumpDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		src := bytes.NewReader(want)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				nw, werr := w.Write(buf[:n])
				accepted.Add(int64(nw))
				if werr != nil {
					pumpDone <- werr
					return
				}
			}
			if err == io.EOF {
				pumpDone <- nil
				return
			}
		}
	}()

	<-dst.started
	// Let the sender run against a stalled link.
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-pumpDone:
		t.Fatalf("sender finished (%v) against a stalled link: no backpressure", err)
	default:
	}
	if got := accepted.Load(); got > 2*maxChunk {
		t.Fatalf("accepted %d bytes against a stalled link, want <= %d (one in flight + one buffer)", got, 2*maxChunk)
	}
	if got := w.Buffered(); got > maxChunk {
		t.Fatalf("Buffered = %d, want <= %d", got, maxChunk)
	}

	close(gate)
	if err := <-pumpDone; err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, chunks, _ := dst.snapshot()
	if !bytes.Equal(data, want) {
		t.Fatal("payload mismatch")
	}
	for _, c := range chunks {
		if c > maxChunk {
			t.Fatalf("dst write of %d bytes exceeds %d", c, maxChunk)
		}
	}
}

// TestCoalescingWriterSimulatedUpload reproduces the shape of the README's
// SFTP upload: 32 KiB reads pushed into a stdin whose every Write is one
// awaited round trip. It prints before/after throughput.
func TestCoalescingWriterSimulatedUpload(t *testing.T) {
	const (
		rtt  = 5 * time.Millisecond
		size = 2 * 1024 * 1024
	)
	want := payload(size, 9)

	direct := &slowStdin{latency: rtt}
	start := time.Now()
	if err := pump(direct, bytes.NewReader(want)); err != nil {
		t.Fatal(err)
	}
	_ = direct.Close()
	directDur := time.Since(start)

	coalesced := &slowStdin{latency: rtt}
	w := NewCoalescingWriter(coalesced, DefaultExecStdinChunk)
	start = time.Now()
	if err := pump(w, bytes.NewReader(want)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	coalescedDur := time.Since(start)

	gotDirect, _, _ := direct.snapshot()
	gotCoalesced, _, _ := coalesced.snapshot()
	if !bytes.Equal(gotDirect, want) || !bytes.Equal(gotCoalesced, want) {
		t.Fatal("payload mismatch")
	}

	mib := float64(size) / (1 << 20)
	t.Logf("simulated %v per stdin Write, %d KiB payload in 32 KiB reads:", rtt, size/1024)
	t.Logf("  direct:    %3d writes, %8v, %6.2f MiB/s", direct.writes.Load(), directDur.Round(time.Millisecond), mib/directDur.Seconds())
	t.Logf("  coalesced: %3d writes, %8v, %6.2f MiB/s", coalesced.writes.Load(), coalescedDur.Round(time.Millisecond), mib/coalescedDur.Seconds())
	for _, r := range []time.Duration{16 * time.Millisecond, 32 * time.Millisecond, 40 * time.Millisecond} {
		t.Logf("  model at %v per write: 32 KiB -> %.2f MiB/s, %d KiB -> %.2f MiB/s",
			r, 32.0/1024/r.Seconds(), DefaultExecStdinChunk/1024, float64(DefaultExecStdinChunk)/(1<<20)/r.Seconds())
	}

	if want := int32(size / (32 * 1024)); direct.writes.Load() != want {
		t.Fatalf("direct writes = %d, want %d", direct.writes.Load(), want)
	}
	// The first 32 KiB goes out alone; after that each write carries a full
	// chunk, so the count is about size/chunk plus a couple of partial ones.
	if max := int32(size/DefaultExecStdinChunk + 3); coalesced.writes.Load() > max {
		t.Fatalf("coalesced writes = %d, want <= %d", coalesced.writes.Load(), max)
	}
	if coalescedDur*3 > directDur {
		t.Fatalf("coalesced upload took %v vs %v direct; want at least 3x faster", coalescedDur, directDur)
	}
}

func BenchmarkExecStdinUpload(b *testing.B) {
	const (
		rtt  = time.Millisecond
		size = 1024 * 1024
	)
	data := payload(size, 1)
	b.Run("direct-32KiB", func(b *testing.B) {
		b.SetBytes(size)
		for i := 0; i < b.N; i++ {
			dst := &slowStdin{latency: rtt}
			if err := pump(dst, bytes.NewReader(data)); err != nil {
				b.Fatal(err)
			}
			_ = dst.Close()
		}
	})
	b.Run("coalesced-256KiB", func(b *testing.B) {
		b.SetBytes(size)
		for i := 0; i < b.N; i++ {
			w := NewCoalescingWriter(&slowStdin{latency: rtt}, DefaultExecStdinChunk)
			if err := pump(w, bytes.NewReader(data)); err != nil {
				b.Fatal(err)
			}
			if err := w.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestParseChunk(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"", DefaultExecStdinChunk},
		{"off", 0},
		{"0", 0},
		{"1M", 1024 * 1024},
		{"1MiB", 1024 * 1024},
		{"512k", 512 * 1024},
		{"512KB", 512 * 1024},
		{"65536", 65536},
		{"1", MinExecStdinChunk},
		{"64M", MaxExecStdinChunk},
		{"99999999999999M", MaxExecStdinChunk},
		{"junk", DefaultExecStdinChunk},
		{"-5", DefaultExecStdinChunk},
	} {
		if got := parseChunk(tc.in); got != tc.want {
			t.Errorf("parseChunk(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
