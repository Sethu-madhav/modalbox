package fanout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Sethu-madhav/modalbox/internal/stream"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// These tests run on synctest's clock, which also fails them if a goroutine is
// left behind.

var errNoRoute = status.Error(codes.Unavailable, "no route to host")

// failingStdin fails every write with err, and closes while closeFails is above
// zero. It closes eof when the EOF has been delivered.
type failingStdin struct {
	err        error
	closeFails int
	eof        chan struct{}
}

func (s *failingStdin) Write([]byte) (int, error) { return 0, s.err }

func (s *failingStdin) Close() error {
	if s.closeFails > 0 {
		s.closeFails--
		return s.err
	}
	close(s.eof)
	return nil
}

func execIn(pipes *types.ExecPipes, input io.Reader) (int, error) {
	code, _, err := ExecWithStdin(context.Background(), &pipesLC{pipes: pipes}, &types.Box{}, []string{"x"}, nil, 0, input, io.Discard)
	return code, err
}

// After an outage the remote tar waits for input that will not come, and the
// sandbox is billed meanwhile.
func TestCommandWhoseInputWasLostIsNotWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held, w := io.Pipe() // the command still has its output open
		defer w.Close()
		start := time.Now()
		_, err := execIn(&types.ExecPipes{
			Stdin:  &failingStdin{err: errNoRoute, closeFails: 1},
			Stdout: held,
			WaitContextFunc: func(ctx context.Context) (int, error) {
				select {
				case <-ctx.Done():
					return -1, ctx.Err()
				case <-time.After(time.Hour):
					return 0, nil
				}
			},
		}, strings.NewReader("archive"))
		if err == nil || !strings.Contains(err.Error(), "send input") || !strings.Contains(err.Error(), "no route to host") {
			t.Errorf("err = %v, want why the input was not sent", err)
		}
		if d := time.Since(start); d != lostInputGrace {
			t.Errorf("gave up after %s, want %s", d, lostInputGrace)
		}
	})
}

func TestCommandWhoseInputWasLostKeepsItsExitCode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		code, err := execIn(&types.ExecPipes{
			Stdin:  &failingStdin{err: errNoRoute, eof: make(chan struct{})},
			Stderr: io.NopCloser(strings.NewReader("tar: unexpected end")),
			WaitContextFunc: func(context.Context) (int, error) {
				time.Sleep(lostInputGrace / 2)
				return 2, nil
			},
		}, strings.NewReader("archive"))
		if code != 2 || err == nil || !strings.Contains(err.Error(), "no route to host") || !strings.Contains(err.Error(), "tar: unexpected end") {
			t.Errorf("code %d, err %v; want both failures", code, err)
		}
	})
}

func waitsFor(d time.Duration) func(context.Context) (int, error) {
	return func(ctx context.Context) (int, error) {
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(d):
			return 3, nil
		}
	}
}

// Whatever the router answers, the upload has failed. A refusal can also mean that
// the answer to an earlier try was lost, and the command then still waits.
func TestAnyFailedInputEndsTheWait(t *testing.T) {
	for name, failure := range map[string]error{
		"internal":            status.Error(codes.Internal, "stream terminated by RST_STREAM"),
		"unknown":             status.Error(codes.Unknown, "unexpected HTTP status code 500"),
		"wrapped":             fmt.Errorf("failed to refresh JWT: %w", errNoRoute),
		"failed precondition": status.Error(codes.FailedPrecondition, "wrong offset"),
		"resource exhausted":  status.Error(codes.ResourceExhausted, "too many requests"),
		"unauthenticated":     status.Error(codes.Unauthenticated, "expired"),
		"plain":               errors.New("connection reset"),
	} {
		for _, chunk := range []string{"", "off"} {
			t.Setenv(stream.ExecStdinChunkEnv, chunk)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				_, err := execIn(&types.ExecPipes{Stdin: &failingStdin{err: failure, closeFails: 1}, WaitContextFunc: waitsFor(time.Hour)}, strings.NewReader("archive"))
				if !errors.Is(err, failure) || !strings.Contains(err.Error(), "send input") {
					t.Errorf("%s: err = %v, want why the input was not sent", name, err)
				}
				if d := time.Since(start); d != lostInputGrace {
					t.Errorf("%s: gave up after %s, want %s", name, d, lostInputGrace)
				}
			})
		}
	}
}

// Like `head -1`, whose exit code counts if it has read enough.
func TestCommandThatStoppedReadingKeepsItsExitCode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		code, err := execIn(&types.ExecPipes{
			Stdin:           &failingStdin{err: status.Error(codes.FailedPrecondition, "stdin is closed"), closeFails: 1},
			WaitContextFunc: waitsFor(lostInputGrace / 2),
		}, strings.NewReader("many lines"))
		if code != 3 || err != nil {
			t.Errorf("code %d, err %v; want the command's own code 3", code, err)
		}
	})
}

// stuckStdin accepts some writes. Then a call returns only when it is released.
type stuckStdin struct {
	accepts  int
	first    error // of the first call after that, which returns after 10 s
	released chan struct{}
}

func (s *stuckStdin) call() error {
	if s.accepts > 0 {
		s.accepts--
		time.Sleep(inputStallLimit * 9 / 10) // slow, but it gets on
		return nil
	}
	if err := s.first; err != nil {
		s.first = nil
		time.Sleep(10 * time.Second)
		return err
	}
	<-s.released
	return errNoRoute
}

func (s *stuckStdin) Write(p []byte) (int, error) {
	if err := s.call(); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *stuckStdin) Close() error { return s.call() }

// The SDK sends without a limit, so a router that is connected but does not answer
// holds up a write, or the EOF, for ever.
func TestInputThatIsNotAcceptedEndsTheWait(t *testing.T) {
	const writes = 3
	slow := writes * inputStallLimit * 9 / 10
	for name, tc := range map[string]struct {
		stdin stuckStdin
		want  time.Duration
	}{
		"write":               {stuckStdin{}, inputStallLimit},
		"EOF":                 {stuckStdin{accepts: writes}, slow + inputStallLimit},
		"EOF of a lost write": {stuckStdin{first: errNoRoute}, inputStallLimit},
	} {
		for _, chunk := range []string{"4K", "off"} {
			t.Setenv(stream.ExecStdinChunkEnv, chunk)
			synctest.Test(t, func(t *testing.T) {
				stdin := tc.stdin
				stdin.released = make(chan struct{})
				defer close(stdin.released)
				pr, pw := io.Pipe()
				defer pr.Close()
				go func() {
					for range writes {
						if _, err := pw.Write(make([]byte, stream.MinExecStdinChunk)); err != nil {
							return
						}
					}
					pw.Close()
				}()
				start := time.Now()
				_, err := execIn(&types.ExecPipes{Stdin: &stdin, WaitContextFunc: waitsFor(time.Hour)}, pr)
				if !errors.Is(err, errInputStalled) {
					t.Errorf("%s, chunk %s: err = %v, want %v", name, chunk, err, errInputStalled)
				}
				if d := time.Since(start); d != tc.want {
					t.Errorf("%s, chunk %s: gave up after %s, want %s", name, chunk, d, tc.want)
				}
			})
		}
	}
}

// lateStdin fails a write shortly before inputStallLimit, and the EOF at once.
type lateStdin struct{}

func (lateStdin) Write([]byte) (int, error) {
	time.Sleep(inputStallLimit - lostInputGrace/2)
	return 0, errNoRoute
}
func (lateStdin) Close() error { return errNoRoute }

// Once both have failed, the time limit for them must not cut the grace short or
// hide the reason.
func TestStallLimitEndsWithTheInput(t *testing.T) {
	for _, chunk := range []string{"", "off"} {
		t.Setenv(stream.ExecStdinChunkEnv, chunk)
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			_, err := execIn(&types.ExecPipes{Stdin: lateStdin{}, WaitContextFunc: waitsFor(time.Hour)}, strings.NewReader("archive"))
			if !errors.Is(err, errNoRoute) {
				t.Errorf("chunk %q: err = %v, want that of the write", chunk, err)
			}
			if d, want := time.Since(start), inputStallLimit+lostInputGrace/2; d != want {
				t.Errorf("chunk %q: gave up after %s, want %s", chunk, d, want)
			}
		})
	}
}

// After the EOF the command may take as long as it needs, for example to write to
// a slow disk.
func TestCommandMayWorkAfterItsInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		code, err := execIn(&types.ExecPipes{Stdin: &recordingStdin{}, WaitContextFunc: waitsFor(time.Hour)}, strings.NewReader("archive"))
		if code != 3 || err != nil {
			t.Errorf("code %d, err %v", code, err)
		}
	})
}

// A write fails after it was accepted into the buffer, while the producer waits
// for something else and has nothing to send.
func TestFailedWriteIsNoticedWhileTheProducerIsIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pr, pw := io.Pipe()
		produced := make(chan error, 1)
		go func() {
			_, _ = pw.Write([]byte("header"))
			time.Sleep(time.Hour)
			_, err := pw.Write([]byte("file"))
			produced <- err
		}()
		start := time.Now()
		_, err := execIn(&types.ExecPipes{Stdin: &failingStdin{err: errNoRoute, closeFails: 1}, WaitContextFunc: waitsFor(2 * time.Hour)}, pr)
		if !errors.Is(err, errNoRoute) {
			t.Errorf("err = %v, want that of the write", err)
		}
		if d := time.Since(start); d != lostInputGrace {
			t.Errorf("gave up after %s, want %s", d, lostInputGrace)
		}
		if err := <-produced; !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("the producer got %v, want a closed pipe", err)
		}
	})
}

// Ctrl-C must not wait for a write that gets no answer.
func TestInterruptDoesNotWaitForStuckInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdin := &stuckStdin{released: make(chan struct{})}
		defer close(stdin.released)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		_, _, err := ExecWithStdin(ctx, &pipesLC{pipes: &types.ExecPipes{Stdin: stdin, WaitContextFunc: waitsFor(time.Hour)}}, &types.Box{}, []string{"x"}, nil, 0, strings.NewReader("archive"), io.Discard)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Errorf("err = %v after %s", err, time.Since(start))
		}
	})
}

// Without input only the EOF can get lost. That is no reason to give up a command
// that may not read stdin at all, but one that does needs the EOF.
func TestLostEOFIsSentAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdin := &failingStdin{err: errNoRoute, closeFails: 100, eof: make(chan struct{})}
		code, err := execIn(&types.ExecPipes{Stdin: stdin, WaitContextFunc: func(ctx context.Context) (int, error) {
			select {
			case <-stdin.eof:
				return 0, nil
			case <-ctx.Done():
				return -1, ctx.Err()
			case <-time.After(time.Hour):
				return 1, nil
			}
		}}, nil)
		if code != 0 || err != nil {
			t.Errorf("code %d, err %v", code, err)
		}
	})

	synctest.Test(t, func(t *testing.T) { // the bubble ends only if the attempts do
		code, err := execIn(&types.ExecPipes{Stdin: &failingStdin{err: errNoRoute, closeFails: 1 << 30}, WaitContextFunc: func(context.Context) (int, error) {
			time.Sleep(time.Minute)
			return 0, nil
		}}, nil)
		if code != 0 || err != nil {
			t.Errorf("a command that exited 0 without its EOF: code %d, err %v", code, err)
		}
	})
}
