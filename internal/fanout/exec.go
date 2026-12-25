package fanout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Sethu-madhav/modalbox/internal/stream"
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

	// stdinFinishGrace bounds how long to wait for the stdin feeder after the
	// remote process has exited.
	stdinFinishGrace = 10 * time.Second

	// lostInputGrace is how long a command may take to exit by itself once its
	// input could not be delivered, before waitDrained stops waiting for it.
	lostInputGrace = 10 * time.Second

	// inputStallLimit is how long a part of the input may take to be accepted,
	// tries that failed included. The SDK sends without a limit, so a router that
	// is connected but does not answer would hold it up for ever. The limit has to
	// leave room for a silent connection, which gRPC gives up after 40 s, and for
	// 256 KiB on a slow link.
	inputStallLimit = time.Minute

	// eofRetryWait is the wait between attempts of CloseStdin.
	eofRetryWait = time.Second
)

var errInterrupted = errors.New(ErrInterrupted)

// IsInterrupted reports whether StreamCommand returned err because its context
// ended while the command was starting or running.
func IsInterrupted(err error) bool { return errors.Is(err, errInterrupted) }

var errTimedOut = errors.New("timed out")

// IsTimeout reports whether StreamCommand returned err because the command ran
// into the time limit given to it.
func IsTimeout(err error) bool { return errors.Is(err, errTimedOut) }

// Hooks are called by StreamCommand if they are not nil.
type Hooks struct {
	Started func() // as soon as the remote process is launched
	Exited  func() // as soon as it has exited, before the rest of its output is read
}

// CheckTimeout validates a time limit for StreamCommand; 0 means none. Modal's SDK
// refuses to start a command whose limit is not in whole seconds, which would
// show only once sandboxes exist and are billed.
func CheckTimeout(d time.Duration) error {
	switch {
	case d < 0:
		return fmt.Errorf("%w: --timeout must not be negative", types.ErrInvalidConfig)
	case d%time.Second != 0:
		return fmt.Errorf("%w: --timeout must be whole seconds (got %s)", types.ErrInvalidConfig, d)
	}
	return nil
}

// StreamCommand runs argv in box, streaming stdout/stderr into the writers
// (which it closes when done), and returns the exit code. started reports
// whether the remote process was launched. A non-nil error means no exit code
// is known (timeout, interrupt, or transport failure); for an interrupt its
// text is ErrInterrupted (see IsInterrupted). The output is for people to follow along: when some of
// it is lost a line in stderrW says so, and the exit code still counts.
func StreamCommand(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, env map[string]string, timeout time.Duration, hooks Hooks, stdoutW, stderrW io.WriteCloser) (code int, started bool, err error) {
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
			return -1, false, errInterrupted
		}
		return -1, false, fmt.Errorf("start command: %w", err)
	}

	if hooks.Started != nil {
		hooks.Started()
	}
	if hooks.Exited != nil {
		inner := *pipes
		pipes.WaitContextFunc = func(ctx context.Context) (int, error) {
			code, err := inner.WaitContext(ctx)
			var exitErr *types.ExitError
			if err == nil || errors.As(err, &exitErr) {
				hooks.Exited()
			}
			return code, err
		}
	}
	res := waitDrained(cctx, pipes, nil, stdoutW, stderrW, OutputDrainGrace)
	if cctx.Err() == nil {
		if res.stdoutErr != nil && !res.cut {
			fmt.Fprintf(stderrW, "(modalbox lost part of this command's output: %v)\n", res.stdoutErr)
		}
		if res.stderrErr != nil {
			fmt.Fprintf(stderrW, "(modalbox lost part of this command's stderr: %v)\n", res.stderrErr)
		}
	}
	if waitErr := res.waitErr; waitErr != nil {
		var exitErr *types.ExitError
		switch {
		case errors.As(waitErr, &exitErr):
			return exitErr.Code, true, nil
		case timeout > 0 && errors.Is(cctx.Err(), context.DeadlineExceeded):
			// Also if ctx has ended since: the command was over before that.
			return -1, true, fmt.Errorf("%w after %s", errTimedOut, timeout)
		case ctx.Err() != nil:
			return -1, true, errInterrupted
		default:
			return -1, true, fmt.Errorf("wait for command: %w", waitErr)
		}
	}
	return res.code, true, nil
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
// So is a failure to read stdout to its end or to write it to the given writer,
// because the caller then has truncated output; only with io.Discard, which says
// that nobody wants the output, is that ignored. A command that does not exit
// after its input could not be sent, or was refused, is not waited for; it may
// still be running.
func ExecWithStdin(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, env map[string]string, timeout time.Duration, stdin io.Reader, stdout io.Writer) (code int, stderr string, err error) {
	pipes, err := lc.ExecStream(ctx, box, argv, &types.ExecOpts{Env: env, Timeout: timeout})
	if err == nil && pipes == nil {
		err = errors.New("exec returned no pipes")
	}
	if err != nil {
		return -1, "", err
	}
	errBuf := NewLimitedBuffer(8192)
	res := waitDrained(ctx, pipes, stdin, stdout, errBuf, 0)
	code, stderr = res.code, errBuf.String()
	if res.waitErr != nil {
		var exitErr *types.ExitError
		if !errors.As(res.waitErr, &exitErr) {
			return -1, stderr, res.waitErr
		}
		code = exitErr.Code
	}
	if res.stdoutErr != nil && stdout != io.Discard {
		if code != 0 {
			return code, stderr, fmt.Errorf("read output: %w (the command failed too: %v)", res.stdoutErr, ExitErrorWithStderr(code, stderr))
		}
		return code, stderr, fmt.Errorf("read output: %w", res.stdoutErr)
	}
	switch {
	case res.stdinErr == nil:
	case code == 0:
		return code, stderr, fmt.Errorf("send input: %w", res.stdinErr)
	case !inputRefused(res.stdinErr): // which is probably why the command failed
		return code, stderr, fmt.Errorf("send input: %w (the command failed too: %v)", res.stdinErr, ExitErrorWithStderr(code, stderr))
	}
	return code, stderr, nil
}

// drained is how an exec ended and what became of its streams.
type drained struct {
	code     int
	waitErr  error
	stdinErr error
	// stdoutErr is set unless stdout was copied up to its end.
	stdoutErr error
	// stderrErr is set if stderr broke off, but not if waitDrained stopped reading
	// it. ExecWithStdin ignores it, because it uses stderr only in messages.
	stderrErr error
	// cut is set when stdoutErr only says that waitDrained stopped reading: ctx
	// ended, or something held the stream open for longer than grace.
	cut bool
}

// waitDrained feeds stdin to the exec (nil closes it, without waiting for that), copies its
// stdout/stderr into the writers while waiting for it to exit, and after exit
// keeps draining output for up to grace (0 = until ctx is done); then, or if ctx
// ends first, the streams are closed so the caller stops waiting.
//
// If the input cannot be delivered, the command may wait for the rest of it for
// ever. It then gets lostInputGrace to exit, and after that waitErr says why it
// is no longer waited for. That includes input that was refused: usually the
// command has exited then, but a router that refuses the rest after an answer was
// lost looks the same. Input that is neither accepted nor fails for
// inputStallLimit ends the wait at once.
func waitDrained(ctx context.Context, pipes *types.ExecPipes, stdin io.Reader, stdout, stderr io.Writer, grace time.Duration) drained {
	var res drained
	wctx, stopWaiting := context.WithCancelCause(ctx)
	defer stopWaiting(nil)
	var stdinDone chan error
	switch {
	case stdin == nil:
		if pipes.Stdin != nil {
			// The EOF takes a round trip, in which the output can be read already.
			go CloseStdin(wctx, pipes.Stdin)
		}
	case pipes.Stdin == nil:
		stdinDone = make(chan error, 1)
		stdinDone <- errors.New("exec has no stdin")
	default:
		stdinDone = make(chan error, 1)
		go func() {
			w := &watchedStdin{dst: pipes.Stdin, stalled: func() {
				stopWaiting(&lostInputError{errInputStalled})
			}}
			err := feedStdin(w, stdin)
			w.stop() // from here on lostInputGrace counts, with the error of the write
			stdinDone <- err
			if err == nil {
				return
			}
			select {
			case <-wctx.Done():
			case <-time.After(lostInputGrace):
				stopWaiting(&lostInputError{err})
			}
		}()
	}

	var wg sync.WaitGroup
	copyStream := func(r io.ReadCloser, w io.Writer) <-chan error {
		done := make(chan error, 1)
		if r == nil {
			done <- nil
			return done
		}
		wg.Go(func() {
			_, err := io.Copy(w, r)
			done <- err
		})
		return done
	}
	stdoutDone := copyStream(pipes.Stdout, stdout)
	stderrDone := copyStream(pipes.Stderr, stderr)
	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()

	res.code, res.waitErr = pipes.WaitContext(wctx)
	var lost *lostInputError
	var exited *types.ExitError
	if res.waitErr != nil && !errors.As(res.waitErr, &exited) && ctx.Err() == nil && errors.As(context.Cause(wctx), &lost) {
		res.waitErr = lost
		ctx = wctx // do not wait for the output either
	}

	var graceC <-chan time.Time
	if grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		graceC = timer.C
	}
	select {
	case <-allDone:
	case <-ctx.Done():
	case <-graceC:
	}
	// Take the result before closing anything: closing a stream that is still
	// being read makes it fail or, worse, look finished.
	select {
	case res.stdoutErr = <-stdoutDone:
	default:
		res.cut = true
		if res.stdoutErr = ctx.Err(); res.stdoutErr == nil {
			res.stdoutErr = errors.New("the output stream was still open after the command had exited")
		}
	}
	select {
	case res.stderrErr = <-stderrDone:
	default:
	}
	select {
	case <-allDone:
	default:
		if pipes.Stdout != nil {
			_ = pipes.Stdout.Close()
		}
		if pipes.Stderr != nil {
			_ = pipes.Stderr.Close()
		}
		select {
		case <-allDone:
		case <-time.After(2 * time.Second):
		}
	}

	// Only of a command that has exited does it matter what became of its input.
	// Otherwise the feeder may be stuck, and the sandbox is billed meanwhile.
	if stdinDone != nil && (res.waitErr == nil || errors.As(res.waitErr, &exited)) {
		select {
		case res.stdinErr = <-stdinDone:
		case <-time.After(stdinFinishGrace):
			res.stdinErr = errors.New("input was still being sent when the command exited")
		}
	}
	return res
}

// lostInputError is why waitDrained stopped waiting for a command.
type lostInputError struct{ err error }

func (e *lostInputError) Error() string {
	return fmt.Sprintf("send input: %v (the command did not exit after that and may still be running)", e.err)
}
func (e *lostInputError) Unwrap() error { return e.err }

// IsInputLost reports whether ExecWithStdin returned err because it no longer waits
// for a command whose input could not be sent.
func IsInputLost(err error) bool {
	var lost *lostInputError
	return errors.As(err, &lost)
}

var errInputStalled = fmt.Errorf("the sandbox accepted no input for %s", inputStallLimit)

// watchedStdin calls stalled when dst has not accepted a write or the EOF within
// inputStallLimit. The time goes on after a failure, so that a lost write and the
// EOF after it have one limit together. Like dst, it is not for concurrent use.
type watchedStdin struct {
	dst     io.WriteCloser
	stalled func()
	timer   *time.Timer // nil unless something is not accepted yet
}

func (w *watchedStdin) Write(p []byte) (int, error) {
	w.start()
	n, err := w.dst.Write(p)
	w.accepted(err)
	return n, err
}

func (w *watchedStdin) Close() error {
	w.start()
	err := w.dst.Close()
	w.accepted(err)
	return err
}

func (w *watchedStdin) start() {
	if w.timer == nil {
		w.timer = time.AfterFunc(inputStallLimit, w.stalled)
	}
}

func (w *watchedStdin) accepted(err error) {
	if err == nil {
		w.stop()
	}
}

// stop ends the watch. Nothing may be in flight.
func (w *watchedStdin) stop() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

// inputRefused reports whether err, from writing to or closing the stdin of a
// command, is an answer from the sandbox's side: the command no longer reads its
// stdin, or has exited. Any other error means that the command did not get what
// was sent, or that nobody knows. That includes the codes that the SDK retries,
// because a connection that breaks can end in each of them.
func inputRefused(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.Internal, codes.Unknown:
		return false
	}
	return true
}

// CloseStdin sends the EOF of a command that gets no input. That it fails does
// not mean that the command has, since few commands read stdin. But one that does
// would never exit without the EOF, so it is sent again until ctx ends, which
// must happen when the command has exited.
func CloseStdin(ctx context.Context, stdin io.Closer) {
	for {
		if err := stdin.Close(); err == nil || inputRefused(err) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(eofRetryWait):
		}
	}
}

// feedStdin copies src into the remote stdin and then closes it (EOF). It goes
// through stream.WrapExecStdin like the SSH path, so both batch small writes
// the same way, send at most stream.ExecStdinChunk bytes per write, and obey
// MODALBOX_EXEC_STDIN_CHUNK.
//
// If that fails, it closes src if it can, which unblocks a producer still writing
// into it (e.g. an io.Pipe).
func feedStdin(dst io.WriteCloser, src io.Reader) error {
	w := stream.WrapExecStdin(dst)
	closeSrc := func() {
		if c, ok := src.(io.Closer); ok {
			_ = c.Close()
		}
	}
	copied := make(chan struct{})
	go func() {
		select {
		case <-copied:
		case <-w.Done():
			// A write has failed after w had accepted it. The copy would notice
			// only once src has more, and src may be waiting for something else.
			closeSrc()
		}
	}()
	_, err := io.Copy(w, src)
	close(copied)
	if err != nil {
		w.Abort(err)
		closeSrc()
	}
	// After an Abort, too, this is the first error: that of a write rather than
	// that of a src which was closed because of it.
	return w.Close()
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
