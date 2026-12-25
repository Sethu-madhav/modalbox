package fanout

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

type pipesLC struct {
	fakeLC
	pipes *types.ExecPipes
}

func (l *pipesLC) ExecStream(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
	return l.pipes, nil
}

func exits(code int) func(context.Context) (int, error) {
	return func(context.Context) (int, error) { return code, nil }
}

func brokenAfter(text string) io.ReadCloser {
	return io.NopCloser(io.MultiReader(strings.NewReader(text), &errReader{errors.New("stream reset")}))
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func TestExecCaptureReportsLostOutput(t *testing.T) {
	lc := &pipesLC{pipes: &types.ExecPipes{Stdout: brokenAfter("half"), Stderr: io.NopCloser(strings.NewReader("why")), WaitContextFunc: exits(0)}}
	var out bytes.Buffer
	_, _, err := ExecCapture(context.Background(), lc, &types.Box{}, []string{"x"}, nil, 0, &out)
	if err == nil || !strings.Contains(err.Error(), "stream reset") || out.String() != "half" {
		t.Errorf("err = %v, out = %q; want the broken stream reported although the command exited 0", err, out.String())
	}

	lc.pipes = &types.ExecPipes{Stdout: brokenAfter(""), Stderr: io.NopCloser(strings.NewReader("why")), WaitContextFunc: exits(3)}
	code, _, err := ExecCapture(context.Background(), lc, &types.Box{}, []string{"x"}, nil, 0, &out)
	if code != 3 || err == nil || !strings.Contains(err.Error(), "why") {
		t.Errorf("code = %d, err = %v; want the command's own failure kept", code, err)
	}

	lc.pipes = &types.ExecPipes{Stdout: brokenAfter(""), WaitContextFunc: exits(0)}
	if _, _, err := ExecCapture(context.Background(), lc, &types.Box{}, []string{"x"}, nil, 0, io.Discard); err != nil {
		t.Errorf("output nobody wants must not fail the command: %v", err)
	}
}

// The command has exited but its output is still arriving when time runs out.
func TestExecCaptureReportsOutputCutByTimeout(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	lc := &pipesLC{pipes: &types.ExecPipes{Stdout: r, WaitContextFunc: exits(0)}}
	if _, _, err := ExecCapture(ctx, lc, &types.Box{}, []string{"x"}, nil, 0, &bytes.Buffer{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline", err)
	}
}

func TestStreamCommandToleratesLostOutput(t *testing.T) {
	lc := &pipesLC{pipes: &types.ExecPipes{Stdout: brokenAfter("half\n"), WaitContextFunc: exits(0)}}
	var out, errOut bytes.Buffer
	code, started, err := StreamCommand(context.Background(), lc, &types.Box{}, []string{"x"}, nil, 0, Hooks{}, nopWriteCloser{&out}, nopWriteCloser{&errOut})
	if code != 0 || !started || err != nil {
		t.Errorf("code %d, started %v, err %v; the exit code decides", code, started, err)
	}
	if !strings.Contains(errOut.String(), "stream reset") {
		t.Errorf("lost output must be mentioned, got %q", errOut.String())
	}
}

func TestStreamCommandMentionsLostStderr(t *testing.T) {
	lc := &pipesLC{pipes: &types.ExecPipes{Stdout: io.NopCloser(strings.NewReader("all\n")), Stderr: brokenAfter("half\n"), WaitContextFunc: exits(0)}}
	var out, errOut bytes.Buffer
	code, _, err := StreamCommand(context.Background(), lc, &types.Box{}, []string{"x"}, nil, 0, Hooks{}, nopWriteCloser{&out}, nopWriteCloser{&errOut})
	if code != 0 || err != nil || out.String() != "all\n" {
		t.Errorf("code %d, err %v, out %q; the exit code decides", code, err, out.String())
	}
	if got := errOut.String(); !strings.HasPrefix(got, "half\n") || !strings.Contains(got, "stderr: stream reset") {
		t.Errorf("lost stderr must be mentioned, got %q", got)
	}
}

// A background child keeps the output open after the command has exited.
func TestWaitDrainedStopsAfterGrace(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	start := time.Now()
	res := waitDrained(context.Background(), &types.ExecPipes{Stdout: r, WaitContextFunc: exits(0)}, nil, io.Discard, io.Discard, 50*time.Millisecond)
	if res.code != 0 || res.waitErr != nil || !res.cut || time.Since(start) > 5*time.Second {
		t.Errorf("result = %+v after %s", res, time.Since(start))
	}
}

func TestExtractTarNeedsTheEndMarker(t *testing.T) {
	zeros := strings.Repeat("\x00", 4096)
	full := buildTar(t, tarEntry{name: "a.txt", body: "aaa"}, tarEntry{name: "zeros.bin", body: zeros}).Bytes()
	entriesOnly := full[:len(full)-1024]
	for name, tc := range map[string]struct {
		data []byte
		want error
	}{
		"complete":               {full, nil},
		"padded":                 {append(append([]byte(nil), full...), make([]byte, 8192)...), nil},
		"nothing":                {nil, ErrTruncated},
		"after the last entry":   {entriesOnly, ErrTruncated},
		"after the first entry":  {full[:1024], ErrTruncated},
		"half of the end marker": {full[:len(full)-512], ErrTruncated},
		"inside an entry":        {full[:2048], io.ErrUnexpectedEOF},
	} {
		// Also from a reader that returns its last bytes together with EOF.
		for _, r := range []io.Reader{bytes.NewReader(tc.data), &dataWithEOF{tc.data}} {
			if _, err := ExtractTar(r, t.TempDir()); !errors.Is(err, tc.want) {
				t.Errorf("%s (%T): err = %v, want %v", name, r, err, tc.want)
			}
		}
	}
	// The assumption behind all this: Go's reader itself does not notice.
	tr := tar.NewReader(bytes.NewReader(entriesOnly))
	var err error
	for err == nil {
		_, err = tr.Next()
	}
	if err != io.EOF {
		t.Errorf("tar.Reader now reports %v for a missing end marker", err)
	}
}

type dataWithEOF struct{ data []byte }

func (d *dataWithEOF) Read(p []byte) (int, error) {
	n := copy(p, d.data)
	if d.data = d.data[n:]; len(d.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}
