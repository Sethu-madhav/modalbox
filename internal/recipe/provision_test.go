package recipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// execClient answers ExecStream only.
type execClient struct {
	types.LifecycleClient
	pipes *types.ExecPipes
	err   error
	opts  *types.ExecOpts // if set, receives the options of the exec
}

func (c execClient) ExecStream(_ context.Context, _ *types.Box, _ []string, o *types.ExecOpts) (*types.ExecPipes, error) {
	if c.opts != nil {
		*c.opts = *o
	}
	return c.pipes, c.err
}

type closeSpy struct {
	io.Writer
	closed bool
}

func (c *closeSpy) Close() error { c.closed = true; return nil }

func exited(code int) func(context.Context) (int, error) {
	return func(context.Context) (int, error) { return code, nil }
}

func run(ctx context.Context, p *types.ExecPipes, timeout time.Duration) (string, error) {
	var out bytes.Buffer
	err := runInBox(ctx, execClient{pipes: p}, &types.Box{Name: "b"}, []string{"x"}, timeout, &out)
	return out.String(), err
}

// closeSignal is a stdin that closes itself as a channel, from any goroutine.
type closeSignal chan struct{}

func (closeSignal) Write(p []byte) (int, error) { return len(p), nil }
func (c closeSignal) Close() error              { close(c); return nil }

func TestRunInBoxClosesStdinAndJoinsOutput(t *testing.T) {
	stdin := make(closeSignal)
	out, err := run(context.Background(), &types.ExecPipes{Stdin: stdin, Stdout: io.NopCloser(strings.NewReader("one\n")),
		Stderr: io.NopCloser(strings.NewReader("two\n")), WaitContextFunc: exited(3)}, time.Minute)
	if err == nil || err.Error() != "exit status 3" {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(out, "one\n") || !strings.Contains(out, "two\n") {
		t.Errorf("output %q", out)
	}
	select {
	case <-stdin:
	case <-time.After(10 * time.Second):
		t.Error("a command that reads stdin would wait until the timeout")
	}
}

func TestRunInBoxWithoutPipes(t *testing.T) {
	if _, err := run(context.Background(), nil, time.Minute); err == nil {
		t.Error("no error")
	}
	if err := runInBox(context.Background(), execClient{err: errors.New("boom")}, &types.Box{}, nil, time.Minute, io.Discard); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v", err)
	}
}

// A process that setup leaves in the background can hold the output open for as
// long as the sandbox lives, which is billed.
func TestRunInBoxDoesNotWaitForBackgroundProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdout, held := io.Pipe()
		go func() { _, _ = held.Write([]byte("installed\n")) }()
		start := time.Now()
		out, err := run(context.Background(), &types.ExecPipes{Stdout: stdout, WaitContextFunc: exited(0)}, time.Hour)
		if err != nil || !strings.Contains(out, "installed\n") {
			t.Errorf("out %q, err %v", out, err)
		}
		if d := time.Since(start); d > fanout.OutputDrainGrace+time.Minute {
			t.Errorf("returned after %s", d)
		}
	})
}

func TestRunInBoxTimeoutAndInterrupt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hangs := func(ctx context.Context) (int, error) { <-ctx.Done(); return -1, ctx.Err() }
		if _, err := run(context.Background(), &types.ExecPipes{WaitContextFunc: hangs}, time.Minute); err == nil || err.Error() != "timed out after 1m0s" {
			t.Errorf("timeout: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(time.Second, cancel)
		if _, err := run(ctx, &types.ExecPipes{WaitContextFunc: hangs}, time.Minute); !fanout.IsInterrupted(err) {
			t.Errorf("interrupt: %v", err)
		}
	})
}

// stdout and stderr are copied at the same time, into a writer that belongs to
// the caller. With -race this shows writes that are not serialized.
func TestRunInBoxSharesTheCallersWriter(t *testing.T) {
	var buf bytes.Buffer
	var opts types.ExecOpts
	out := &closeSpy{Writer: &buf}
	lc := execClient{opts: &opts, pipes: &types.ExecPipes{
		Stdout:          io.NopCloser(strings.NewReader(strings.Repeat("o\n", 500))),
		Stderr:          io.NopCloser(strings.NewReader(strings.Repeat("e\n", 500))),
		WaitContextFunc: exited(0),
	}}
	if err := runInBox(context.Background(), lc, &types.Box{Name: "b"}, []string{"x"}, time.Minute, out); err != nil {
		t.Fatal(err)
	}
	if strings.Count(buf.String(), "o\n") != 500 || strings.Count(buf.String(), "e\n") != 500 {
		t.Errorf("%d bytes of output", buf.Len())
	}
	if out.closed {
		t.Error("the caller's writer was closed")
	}
	if opts.Timeout != time.Minute {
		t.Errorf("remote time limit = %s", opts.Timeout)
	}
}

// stuckReader does not end when it is closed, and delivers more afterwards.
type stuckReader struct{ more chan string }

func (r stuckReader) Read(p []byte) (int, error) {
	s, ok := <-r.more
	if !ok {
		return 0, io.EOF
	}
	return copy(p, s), nil
}
func (stuckReader) Close() error { return nil }

// The caller may use its writer again once runInBox has returned.
func TestRunInBoxWritesNothingAfterItReturned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdout := stuckReader{more: make(chan string)}
		out, err := &bytes.Buffer{}, error(nil)
		lc := execClient{pipes: &types.ExecPipes{Stdout: stdout, WaitContextFunc: exited(0)}}
		if err = runInBox(context.Background(), lc, &types.Box{Name: "b"}, []string{"x"}, time.Hour, out); err != nil {
			t.Fatal(err)
		}
		stdout.more <- "late\n"
		close(stdout.more)
		synctest.Wait()
		if out.Len() != 0 {
			t.Errorf("written after the return: %q", out)
		}
	})
}
