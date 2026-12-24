package recipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

type execFake struct {
	types.LifecycleClient
	stdout, stderr string
	wait           func(ctx context.Context) (int, error)
	opts           *types.ExecOpts
}

func (f *execFake) ExecStream(_ context.Context, _ *types.Box, _ []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
	f.opts = opts
	return &types.ExecPipes{
		Stdout:          io.NopCloser(strings.NewReader(f.stdout)),
		Stderr:          io.NopCloser(strings.NewReader(f.stderr)),
		WaitContextFunc: f.wait,
	}, nil
}

type closeCounter struct {
	bytes.Buffer
	closed int
}

func (c *closeCounter) Close() error { c.closed++; return nil }

func TestRunInBox(t *testing.T) {
	exit := func(code int) func(context.Context) (int, error) {
		return func(context.Context) (int, error) { return code, nil }
	}
	untilDone := func(ctx context.Context) (int, error) { <-ctx.Done(); return -1, ctx.Err() }
	run := func(ctx context.Context, f *execFake, timeout time.Duration) (*closeCounter, error) {
		out := &closeCounter{}
		return out, runInBox(ctx, f, &types.Box{Name: "b"}, []string{"x"}, timeout, out)
	}

	f := &execFake{stdout: strings.Repeat("o\n", 500), stderr: strings.Repeat("e\n", 500), wait: exit(0)}
	out, err := run(context.Background(), f, time.Minute)
	if err != nil || strings.Count(out.String(), "o\n") != 500 || strings.Count(out.String(), "e\n") != 500 {
		t.Errorf("err = %v, %d bytes of output", err, out.Len())
	}
	if out.closed != 0 {
		t.Error("the caller's writer was closed")
	}
	if f.opts.Timeout != time.Minute {
		t.Errorf("remote time limit = %s", f.opts.Timeout)
	}
	if _, err := run(context.Background(), &execFake{wait: exit(3)}, time.Minute); err == nil || err.Error() != "exit status 3" {
		t.Errorf("err = %v", err)
	}
	if _, err := run(context.Background(), &execFake{wait: untilDone}, time.Second); err == nil || err.Error() != "timed out after 1s" {
		t.Errorf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := run(ctx, &execFake{wait: untilDone}, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
