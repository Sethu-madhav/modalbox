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
}

func (c execClient) ExecStream(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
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

func runInBox(ctx context.Context, p *types.ExecPipes, timeout time.Duration) (string, error) {
	var out bytes.Buffer
	err := RunInBox(ctx, execClient{pipes: p}, &types.Box{Name: "b"}, []string{"x"}, timeout, &out)
	return out.String(), err
}

func TestRunInBoxClosesStdinAndJoinsOutput(t *testing.T) {
	stdin := &closeSpy{Writer: io.Discard}
	out, err := runInBox(context.Background(), &types.ExecPipes{Stdin: stdin, Stdout: io.NopCloser(strings.NewReader("one\n")),
		Stderr: io.NopCloser(strings.NewReader("two\n")), WaitContextFunc: exited(3)}, time.Minute)
	if err == nil || err.Error() != "exit status 3" {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(out, "one\n") || !strings.Contains(out, "two\n") {
		t.Errorf("output %q", out)
	}
	if !stdin.closed {
		t.Error("a command that reads stdin would wait until the timeout")
	}
}

func TestRunInBoxWithoutPipes(t *testing.T) {
	if _, err := runInBox(context.Background(), nil, time.Minute); err == nil {
		t.Error("no error")
	}
	if err := RunInBox(context.Background(), execClient{err: errors.New("boom")}, &types.Box{}, nil, time.Minute, io.Discard); err == nil || !strings.Contains(err.Error(), "boom") {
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
		out, err := runInBox(context.Background(), &types.ExecPipes{Stdout: stdout, WaitContextFunc: exited(0)}, time.Hour)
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
		if _, err := runInBox(context.Background(), &types.ExecPipes{WaitContextFunc: hangs}, time.Minute); err == nil || err.Error() != "timed out after 1m0s" {
			t.Errorf("timeout: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(time.Second, cancel)
		if _, err := runInBox(ctx, &types.ExecPipes{WaitContextFunc: hangs}, time.Minute); !fanout.IsInterrupted(err) {
			t.Errorf("interrupt: %v", err)
		}
	})
}
