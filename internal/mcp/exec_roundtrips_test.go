package mcp

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

type stdinFunc func() error

func (stdinFunc) Write(p []byte) (int, error) { return len(p), nil }
func (f stdinFunc) Close() error              { return f() }

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// The EOF, the output and the exit code each take a round trip, so none of them
// may wait for another. Here each arrives only once all three were asked for.
func TestExecAsksForOutputAndExitCodeAtOnce(t *testing.T) {
	st := newMemStore()
	if err := st.CreateBox(context.Background(), &types.Box{Name: "api", SandboxID: "sb-1", Status: types.StatusRunning}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	eof, read, wait := make(chan struct{}), make(chan struct{}), make(chan struct{})
	all := func() error {
		for _, asked := range []chan struct{}{eof, read, wait} {
			select {
			case <-asked:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	out := strings.NewReader("hello")
	lc := &mockLifecycle{execStreamF: func(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
		asked := false
		return &types.ExecPipes{
			Stdin: stdinFunc(func() error { close(eof); return all() }),
			Stdout: io.NopCloser(readerFunc(func(p []byte) (int, error) {
				if !asked {
					asked = true
					close(read)
				}
				if err := all(); err != nil {
					return 0, err
				}
				return out.Read(p)
			})),
			WaitContextFunc: func(context.Context) (int, error) { close(wait); return 3, all() },
		}, nil
	}}
	res := NewServer(st, lc, nil).toolExec(ctx, []byte(`{"name":"api","command":"true"}`))
	if res.IsError || !strings.Contains(res.Content[0].Text, "hello") || !strings.Contains(res.Content[0].Text, `"exit_code": 3`) {
		t.Fatalf("result: %+v", res)
	}
}
