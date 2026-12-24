// Package stream holds small, transport-agnostic I/O helpers shared by the
// SSH proxy and the hub's SSH bridge.
package stream

import (
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

const (
	// DefaultExecStdinChunk is the largest single Write a CoalescingWriter
	// issues to Modal exec stdin by default. It matches the message size the
	// Modal Go SDK v0.12.0 itself sends to the same Task Command Router when it
	// streams stdin (streamingStdinChunkSize in task_command_router_client.go).
	// The router's limit for the unary TaskExecStdinWrite that exec stdin uses
	// is not documented; this keeps to the size the SDK already relies on.
	DefaultExecStdinChunk = 256 * 1024

	// MinExecStdinChunk and MaxExecStdinChunk clamp the env override. The
	// upper bound stays under the 4 MiB that gRPC servers accept by default.
	MinExecStdinChunk = 4 * 1024
	MaxExecStdinChunk = 3 * 1024 * 1024

	// ExecStdinChunkEnv overrides the chunk size ("512K", "1M", "1048576").
	// "0" or "off" disables coalescing so the old one-RPC-per-read path can be
	// measured against the new one.
	ExecStdinChunkEnv = "MODALBOX_EXEC_STDIN_CHUNK"
)

// ErrAborted is the error Write and Close return after Abort(nil).
var ErrAborted = errors.New("stream: writer aborted")

// ExecStdinChunk returns the coalescing bound for exec stdin from
// MODALBOX_EXEC_STDIN_CHUNK, or DefaultExecStdinChunk. It returns 0 when
// coalescing is turned off.
func ExecStdinChunk() int {
	return parseChunk(os.Getenv(ExecStdinChunkEnv))
}

func parseChunk(raw string) int {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "":
		return DefaultExecStdinChunk
	case "0", "off", "false", "no", "none":
		return 0
	}
	mult := 1
	s = strings.TrimSuffix(strings.TrimSuffix(s, "ib"), "b")
	switch {
	case strings.HasSuffix(s, "k"):
		mult, s = 1024, strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult, s = 1024*1024, strings.TrimSuffix(s, "m")
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return DefaultExecStdinChunk
	}
	if n > MaxExecStdinChunk/mult {
		return MaxExecStdinChunk
	}
	n *= mult
	if n < MinExecStdinChunk {
		return MinExecStdinChunk
	}
	return n
}

// StdinPipe is how the SSH bridges feed an exec's stdin.
type StdinPipe interface {
	io.Writer
	// Close delivers everything written so far, then closes the exec's stdin
	// (EOF), and waits for both.
	Close() error
	// Abort is for teardown: it stops delivery, closes the exec's stdin, and
	// fails later Writes. It does not wait for a write already in flight.
	Abort(reason error)
	// Done is closed once the exec's stdin has been closed.
	Done() <-chan struct{}
}

// WrapExecStdin returns the StdinPipe to write dst through: a CoalescingWriter
// sized by ExecStdinChunk, or, with coalescing turned off, a pass-through that
// writes and closes dst directly as modalbox did before.
func WrapExecStdin(dst io.WriteCloser) StdinPipe {
	if n := ExecStdinChunk(); n > 0 {
		return NewCoalescingWriter(dst, n)
	}
	return &directStdin{dst: dst, done: make(chan struct{})}
}

// directStdin is the uncoalesced path: one dst.Write per Write. Like
// CoalescingWriter it never calls dst.Write and dst.Close at the same time: exec
// stdin counts a byte offset without a lock, and an EOF sent during a write
// would carry the wrong one.
type directStdin struct {
	dst  io.WriteCloser
	done chan struct{}

	ioMu sync.Mutex // held during dst.Write and dst.Close

	mu      sync.Mutex // never held during dst calls, so Abort does not wait
	closing bool       // dst.Close has been called or is about to be
	err     error      // the Abort reason, or else dst.Close's error
}

// writable returns why nothing more may be written, if so.
func (d *directStdin) writable() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closing && d.err == nil {
		return io.ErrClosedPipe
	}
	return d.err
}

func (d *directStdin) Write(p []byte) (int, error) {
	// Before ioMu too, so that a Write after Abort does not wait for one in flight.
	if err := d.writable(); err != nil {
		return 0, err
	}
	d.ioMu.Lock()
	defer d.ioMu.Unlock()
	if err := d.writable(); err != nil {
		return 0, err
	}
	return d.dst.Write(p)
}

// beginClose reports whether the caller is the first to close, and so has to
// call closeDst.
func (d *directStdin) beginClose(reason error) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closing {
		return false
	}
	d.closing, d.err = true, reason
	return true
}

func (d *directStdin) closeDst() {
	defer close(d.done)
	d.ioMu.Lock()
	err := d.dst.Close()
	d.ioMu.Unlock()

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err == nil {
		d.err = err
	}
}

func (d *directStdin) Close() error {
	if d.beginClose(nil) {
		d.closeDst()
	}
	<-d.done
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// Abort leaves dst.Close to a goroutine that waits for the Write in flight. If
// that never returns, neither does the goroutine and Done stays open, as with
// CoalescingWriter; callers bound how long they wait for Done.
func (d *directStdin) Abort(reason error) {
	if reason == nil {
		reason = ErrAborted
	}
	if d.beginClose(reason) {
		go d.closeDst()
	}
}

func (d *directStdin) Done() <-chan struct{} { return d.done }

// CoalescingWriter sits in front of a writer whose every Write is a blocking
// round trip, such as Modal exec stdin, where each Write is one awaited
// TaskExecStdinWrite RPC. A single goroutine owns dst:
//
//   - When no Write to dst is in flight, data is handed over at once, so a
//     keystroke never waits for a timer or for more data.
//   - While one is in flight, Writes are accepted into a buffer, and the next
//     Write to dst carries everything that arrived, up to maxChunk bytes.
//   - The buffer never holds more than maxChunk bytes. Write blocks while it is
//     full, so a sender that outruns the link is slowed to the link's pace.
//   - Bytes reach dst in exactly the order Write accepted them; Writes from
//     several goroutines are serialized and never interleave.
//   - dst.Write and dst.Close are never called concurrently. dst.Close is
//     called exactly once: after the last buffered byte on Close, or after the
//     in-flight Write returns on Abort or on a Write error.
//
// Write returns once its bytes are buffered, not once they are delivered. A
// delivery error is reported by the next Write and by Close, and later Writes
// fail fast with it.
type CoalescingWriter struct {
	dst      io.WriteCloser
	maxChunk int

	wmu sync.Mutex // serializes Write calls so one Write's bytes stay contiguous

	mu       sync.Mutex
	cond     *sync.Cond
	buf      []byte // accepted, not yet handed to dst
	spare    []byte // recycled buffer from the last dst.Write
	closing  bool   // Close requested: drain buf, then close dst
	final    bool   // nothing more will be written to dst; dst.Close is next
	err      error  // sticky: first dst.Write error, or the Abort reason
	closeErr error  // dst.Close result
	done     chan struct{}
}

// NewCoalescingWriter starts the goroutine that owns dst. maxChunk bounds both
// the size of one dst.Write and the bytes held in memory waiting for it (at
// most two buffers of maxChunk exist). A non-positive maxChunk means
// DefaultExecStdinChunk.
func NewCoalescingWriter(dst io.WriteCloser, maxChunk int) *CoalescingWriter {
	if maxChunk <= 0 {
		maxChunk = DefaultExecStdinChunk
	}
	w := &CoalescingWriter{
		dst:      dst,
		maxChunk: maxChunk,
		done:     make(chan struct{}),
	}
	w.cond = sync.NewCond(&w.mu)
	go w.run()
	return w
}

// Write buffers p for delivery. It blocks only while the buffer is full.
func (w *CoalescingWriter) Write(p []byte) (int, error) {
	w.wmu.Lock()
	defer w.wmu.Unlock()

	w.mu.Lock()
	defer w.mu.Unlock()

	n := 0
	for {
		if w.err != nil {
			return n, w.err
		}
		if w.closing {
			return n, io.ErrClosedPipe
		}
		if n == len(p) {
			return n, nil
		}
		room := w.maxChunk - len(w.buf)
		if room <= 0 {
			w.cond.Wait()
			continue
		}
		k := min(room, len(p)-n)
		if w.buf == nil && w.spare != nil {
			w.buf, w.spare = w.spare[:0], nil
		}
		w.buf = append(w.buf, p[n:n+k]...)
		n += k
		w.cond.Broadcast()
	}
}

// Close delivers everything already accepted, then closes dst, and waits for
// both. It returns the first delivery error, the Abort reason if Abort came
// first, or dst.Close's error. Calling it again returns the same result.
func (w *CoalescingWriter) Close() error {
	w.mu.Lock()
	if !w.closing {
		w.closing = true
		w.cond.Broadcast()
	}
	w.mu.Unlock()

	<-w.done

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	return w.closeErr
}

// Abort drops whatever is buffered, fails pending and future Writes with
// reason (ErrAborted if nil), and returns without waiting. It does nothing
// once every accepted byte has been delivered and dst is being closed. A Write to dst that
// is already in flight is left to finish; dst.Close follows it, once. Use Done
// to wait for that.
func (w *CoalescingWriter) Abort(reason error) {
	if reason == nil {
		reason = ErrAborted
	}
	w.mu.Lock()
	if w.final {
		// Everything accepted was already delivered (or the writer already
		// failed); there is nothing left to abort.
		w.mu.Unlock()
		return
	}
	if w.err == nil {
		w.err = reason
	}
	w.buf = w.buf[:0]
	w.cond.Broadcast()
	w.mu.Unlock()
}

// Done is closed once dst.Close has returned.
func (w *CoalescingWriter) Done() <-chan struct{} { return w.done }

// Buffered reports how many accepted bytes have not yet been handed to dst.
func (w *CoalescingWriter) Buffered() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.buf)
}

func (w *CoalescingWriter) run() {
	defer close(w.done)

	w.mu.Lock()
	for {
		for len(w.buf) == 0 && !w.closing && w.err == nil {
			w.cond.Wait()
		}
		if w.err != nil || len(w.buf) == 0 {
			// Aborted, failed, or closing with nothing left: close dst.
			w.buf = nil
			w.final = true
			break
		}

		chunk := w.buf
		w.buf = nil
		w.cond.Broadcast() // the buffer is empty again: wake blocked writers
		w.mu.Unlock()

		nw, err := w.dst.Write(chunk)
		if err == nil && nw != len(chunk) {
			err = io.ErrShortWrite
		}

		w.mu.Lock()
		w.spare = chunk[:0]
		if err != nil && w.err == nil {
			w.err = err
			w.cond.Broadcast()
		}
	}
	w.cond.Broadcast()
	w.mu.Unlock()

	cerr := w.dst.Close()

	w.mu.Lock()
	w.closeErr = cerr
	w.spare = nil
	w.mu.Unlock()
}
