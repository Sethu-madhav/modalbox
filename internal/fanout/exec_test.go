package fanout

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/stream"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// recordingStdin records every Write (as a unary stdin RPC would see it) and
// whether Close (EOF) was sent.
type recordingStdin struct {
	writes []int
	data   bytes.Buffer
	closed bool
	failAt int
}

func (r *recordingStdin) Write(p []byte) (int, error) {
	if r.failAt > 0 && r.data.Len()+len(p) > r.failAt {
		return 0, errors.New("stream reset")
	}
	r.writes = append(r.writes, len(p))
	return r.data.Write(p)
}

func (r *recordingStdin) Close() error { r.closed = true; return nil }

func TestFeedStdinChunksAndSendsEOF(t *testing.T) {
	t.Setenv(stream.ExecStdinChunkEnv, "")
	src := bytes.Repeat([]byte("0123456789abcdef"), (3*stream.DefaultExecStdinChunk+123)/16+1)
	dst := &recordingStdin{}
	if err := feedStdin(dst, bytes.NewReader(src)); err != nil {
		t.Fatalf("feedStdin: %v", err)
	}
	if !bytes.Equal(dst.data.Bytes(), src) || !dst.closed {
		t.Fatalf("data mismatch or no EOF (closed=%v)", dst.closed)
	}
	for _, n := range dst.writes {
		if n > stream.DefaultExecStdinChunk {
			t.Fatalf("write of %d bytes exceeds %d", n, stream.DefaultExecStdinChunk)
		}
	}
	if len(dst.writes) > 5 {
		t.Fatalf("%d writes for %d bytes: small writes were not coalesced", len(dst.writes), len(src))
	}
}

type stdinLC struct {
	fakeLC
	stdin *recordingStdin
	code  int
}

func (s *stdinLC) ExecStream(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
	return &types.ExecPipes{
		Stdin:           s.stdin,
		Stdout:          io.NopCloser(strings.NewReader("out")),
		Stderr:          io.NopCloser(strings.NewReader("err text")),
		WaitContextFunc: func(context.Context) (int, error) { return s.code, nil },
	}, nil
}

func TestExecWithStdinReportsSendFailure(t *testing.T) {
	lc := &stdinLC{stdin: &recordingStdin{failAt: 10}}
	var out bytes.Buffer
	code, stderr, err := ExecWithStdin(context.Background(), lc, &types.Box{}, []string{"x"}, nil, 0, strings.NewReader(strings.Repeat("y", 100)), &out)
	if err == nil || !strings.Contains(err.Error(), "send input") || code != 0 {
		t.Fatalf("code=%d err=%v, want a send-input error despite exit 0", code, err)
	}
	if stderr != "err text" || out.String() != "out" {
		t.Fatalf("stderr=%q out=%q", stderr, out.String())
	}

	lc = &stdinLC{stdin: &recordingStdin{}, code: 2}
	code, stderr, err = ExecWithStdin(context.Background(), lc, &types.Box{}, []string{"x"}, nil, 0, strings.NewReader("abc"), io.Discard)
	if err != nil || code != 2 || stderr != "err text" || lc.stdin.data.String() != "abc" || !lc.stdin.closed {
		t.Fatalf("code=%d stderr=%q err=%v data=%q", code, stderr, err, lc.stdin.data.String())
	}
}
