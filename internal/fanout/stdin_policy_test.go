package fanout

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/stream"
)

func maxWrite(r *recordingStdin) int {
	m := 0
	for _, n := range r.writes {
		m = max(m, n)
	}
	return m
}

// --input and the SSH path share stream.ExecStdinChunk and its override.
func TestFeedStdinFollowsTheSharedChunkKnob(t *testing.T) {
	src := bytes.Repeat([]byte("0123456789abcdef"), 64*1024) // 1 MiB
	for _, tc := range []struct {
		env string
		max int
	}{
		{"", stream.DefaultExecStdinChunk},
		{"64K", 64 * 1024},
		{"off", 32 * 1024}, // pass-through: io.Copy's own reads
	} {
		t.Run("chunk="+tc.env, func(t *testing.T) {
			t.Setenv(stream.ExecStdinChunkEnv, tc.env)
			dst := &recordingStdin{}
			// The struct hides bytes.Reader's WriterTo; a pipe has none either.
			if err := feedStdin(dst, struct{ io.Reader }{bytes.NewReader(src)}); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(dst.data.Bytes(), src) || !dst.closed {
				t.Fatalf("data differs or no EOF (closed=%v)", dst.closed)
			}
			if got := maxWrite(dst); got > tc.max {
				t.Errorf("largest write = %d, want at most %d", got, tc.max)
			}
		})
	}
}

// A dead remote stdin must stop the producer instead of blocking it forever.
func TestFeedStdinFailureUnblocksProducer(t *testing.T) {
	pr, pw := io.Pipe()
	produced := make(chan error, 1)
	go func() {
		buf := make([]byte, 64*1024)
		for {
			if _, err := pw.Write(buf); err != nil {
				produced <- err
				return
			}
		}
	}()
	dst := &recordingStdin{failAt: 100 * 1024}
	if err := feedStdin(dst, pr); err == nil || err.Error() != "stream reset" {
		t.Fatalf("err = %v, want the remote write error", err)
	}
	if !dst.closed {
		t.Error("the exec's stdin was not closed after the failure")
	}
	select {
	case err := <-produced:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("producer error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("producer still blocked")
	}

	// A source error is reported and still closes the remote stdin.
	dst = &recordingStdin{}
	if err := feedStdin(dst, io.MultiReader(bytes.NewReader([]byte("x")), &errReader{errors.New("disk read failed")})); err == nil || err.Error() != "disk read failed" || !dst.closed {
		t.Fatalf("err=%v closed=%v", err, dst.closed)
	}
}

type errReader struct{ err error }

func (e *errReader) Read([]byte) (int, error) { return 0, e.err }
