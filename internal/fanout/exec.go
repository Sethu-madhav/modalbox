package fanout

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// OutputDrainGrace is how long StreamCommand keeps reading a command's
	// output after it exits (background children can hold the streams open
	// forever).
	OutputDrainGrace = 10 * time.Second

	// ErrInterrupted is the CommandError recorded when the caller's context
	// was cancelled (Ctrl-C) while a command was starting or running.
	ErrInterrupted = "interrupted"

	// StdinChunkBytes is the largest single write sent to a remote stdin.
	// Modal's exec stdin is a unary RPC per write, so writes are coalesced up
	// to this size to keep the number of round trips down. The server-side
	// per-message limit was not measured; 512 KiB stays well under gRPC's
	// 4 MiB default.
	StdinChunkBytes = 512 * 1024

	// stdinFinishGrace bounds how long to wait for the stdin feeder after the
	// remote process has exited.
	stdinFinishGrace = 10 * time.Second
)

// StreamCommand runs argv in box, streaming stdout/stderr into the writers
// (which it closes when done), and returns the exit code. started reports
// whether the remote process was launched. A non-nil error means no exit code
// is known (timeout, interrupt, or transport failure); for an interrupt its
// text is ErrInterrupted.
func StreamCommand(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, env map[string]string, timeout time.Duration, stdoutW, stderrW io.WriteCloser) (code int, started bool, err error) {
	defer stdoutW.Close()
	defer stderrW.Close()

	cctx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		cctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	pipes, err := lc.ExecStream(cctx, box, argv, &types.ExecOpts{Env: env, Timeout: timeout})
	if err == nil && pipes == nil {
		err = errors.New("exec returned no pipes")
	}
	if err != nil {
		if ctx.Err() != nil {
			return -1, false, errors.New(ErrInterrupted)
		}
		return -1, false, fmt.Errorf("start command: %w", err)
	}

	code, waitErr := WaitDrained(cctx, pipes, stdoutW, stderrW, OutputDrainGrace)
	if waitErr != nil {
		var exitErr *types.ExitError
		switch {
		case errors.As(waitErr, &exitErr):
			return exitErr.Code, true, nil
		case ctx.Err() != nil:
			return -1, true, errors.New(ErrInterrupted)
		case timeout > 0 && errors.Is(cctx.Err(), context.DeadlineExceeded):
			return -1, true, fmt.Errorf("timed out after %s", timeout)
		default:
			return -1, true, fmt.Errorf("wait for command: %w", waitErr)
		}
	}
	return code, true, nil
}

// ExecCapture runs argv in box, streaming stdout into stdout and keeping up to
// 8 KiB of stderr for error messages.
func ExecCapture(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, env map[string]string, timeout time.Duration, stdout io.Writer) (code int, stderr string, err error) {
	return ExecWithStdin(ctx, lc, box, argv, env, timeout, nil, stdout)
}

// ExecWithStdin is ExecCapture with stdin fed from the given reader (nil
// closes stdin at once). The remote stdin receives EOF after the reader is
// exhausted. A failure to read stdin or to send it is returned as err even if
// the remote command exited 0, because the command then saw truncated input.
func ExecWithStdin(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, env map[string]string, timeout time.Duration, stdin io.Reader, stdout io.Writer) (code int, stderr string, err error) {
	pipes, err := lc.ExecStream(ctx, box, argv, &types.ExecOpts{Env: env, Timeout: timeout})
	if err == nil && pipes == nil {
		err = errors.New("exec returned no pipes")
	}
	if err != nil {
		return -1, "", err
	}
	errBuf := NewLimitedBuffer(8192)
	code, stdinErr, err := waitDrained(ctx, pipes, stdin, stdout, errBuf, 0)
	if err != nil {
		var exitErr *types.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.Code, errBuf.String(), nil
		}
		return -1, errBuf.String(), err
	}
	if stdinErr != nil && code == 0 {
		return code, errBuf.String(), fmt.Errorf("send input: %w", stdinErr)
	}
	return code, errBuf.String(), nil
}

// WaitDrained closes the exec's stdin, copies its stdout/stderr into the
// writers while waiting for it to exit, and after exit keeps draining output
// for up to grace (0 = until ctx is done); if ctx ends first, the streams are
// closed so the caller stops waiting.
func WaitDrained(ctx context.Context, pipes *types.ExecPipes, stdout, stderr io.Writer, grace time.Duration) (int, error) {
	code, _, err := waitDrained(ctx, pipes, nil, stdout, stderr, grace)
	return code, err
}

func waitDrained(ctx context.Context, pipes *types.ExecPipes, stdin io.Reader, stdout, stderr io.Writer, grace time.Duration) (int, error, error) {
	var stdinDone chan error
	switch {
	case stdin == nil:
		if pipes.Stdin != nil {
			_ = pipes.Stdin.Close()
		}
	case pipes.Stdin == nil:
		stdinDone = make(chan error, 1)
		stdinDone <- errors.New("exec has no stdin")
	default:
		stdinDone = make(chan error, 1)
		go func() { stdinDone <- feedStdin(pipes.Stdin, stdin) }()
	}

	var wg sync.WaitGroup
	copyStream := func(r io.ReadCloser, w io.Writer) {
		if r == nil {
			return
		}
		wg.Go(func() {
			_, _ = io.Copy(w, r)
		})
	}
	copyStream(pipes.Stdout, stdout)
	copyStream(pipes.Stderr, stderr)
	drained := make(chan struct{})
	go func() {
		wg.Wait()
		close(drained)
	}()

	code, waitErr := pipes.WaitContext(ctx)

	var graceC <-chan time.Time
	if grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		graceC = timer.C
	}
	select {
	case <-drained:
	case <-ctx.Done():
	case <-graceC:
	}
	select {
	case <-drained:
	default:
		if pipes.Stdout != nil {
			_ = pipes.Stdout.Close()
		}
		if pipes.Stderr != nil {
			_ = pipes.Stderr.Close()
		}
		select {
		case <-drained:
		case <-time.After(2 * time.Second):
		}
	}

	var stdinErr error
	if stdinDone != nil {
		select {
		case stdinErr = <-stdinDone:
		case <-time.After(stdinFinishGrace):
			stdinErr = errors.New("input was still being sent when the command exited")
		}
	}
	return code, stdinErr, waitErr
}

// feedStdin copies src into the remote stdin in writes of at most
// StdinChunkBytes and then closes it (EOF).
func feedStdin(dst io.WriteCloser, src io.Reader) error {
	bw := bufio.NewWriterSize(&chunkWriter{w: dst, max: StdinChunkBytes}, StdinChunkBytes)
	_, copyErr := io.Copy(bw, src)
	if copyErr == nil {
		copyErr = bw.Flush()
	}
	closeErr := dst.Close()
	if copyErr != nil {
		// Unblock a producer still writing into src (e.g. an io.Pipe).
		if c, ok := src.(io.Closer); ok {
			_ = c.Close()
		}
		return copyErr
	}
	return closeErr
}

// chunkWriter splits writes into pieces of at most max bytes.
type chunkWriter struct {
	w   io.Writer
	max int
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), c.max)
		m, err := c.w.Write(p[:n])
		written += m
		if err != nil {
			return written, err
		}
		if m < n {
			return written, io.ErrShortWrite
		}
		p = p[n:]
	}
	return written, nil
}

// ExitErrorWithStderr wraps a non-zero exit code with the command's stderr.
func ExitErrorWithStderr(code int, stderr string) error {
	if s := strings.TrimSpace(stderr); s != "" {
		return fmt.Errorf("%w: %s", &types.ExitError{Code: code}, s)
	}
	return &types.ExitError{Code: code}
}

// LimitedBuffer keeps the first limit bytes written and discards the rest.
// It is safe for concurrent use.
type LimitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

// NewLimitedBuffer returns a buffer that keeps at most limit bytes.
func NewLimitedBuffer(limit int) *LimitedBuffer { return &LimitedBuffer{limit: limit} }

func (b *LimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *LimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// CountingWriter counts bytes written to W and remembers the first write
// error (after which it discards, so the remote stream is still drained).
type CountingWriter struct {
	W io.Writer

	mu  sync.Mutex
	n   atomic.Int64
	err error
}

func (c *CountingWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return len(p), nil
	}
	n, err := c.W.Write(p)
	c.n.Add(int64(n))
	if err != nil {
		c.err = err
	}
	return len(p), nil
}

// N returns the number of bytes written to W.
func (c *CountingWriter) N() int64 { return c.n.Load() }

// Err returns the first write error, if any.
func (c *CountingWriter) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
