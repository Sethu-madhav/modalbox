package fanout

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

// Like `head -1`, which may go on working after it has read enough.
func TestCommandThatStoppedReadingIsLeftAlone(t *testing.T) {
	for _, refused := range []codes.Code{codes.FailedPrecondition, codes.NotFound, codes.Internal, codes.Unknown} {
		synctest.Test(t, func(t *testing.T) {
			code, err := execIn(&types.ExecPipes{
				Stdin: &failingStdin{err: status.Error(refused, "stdin is closed"), closeFails: 1},
				WaitContextFunc: func(ctx context.Context) (int, error) {
					select {
					case <-ctx.Done():
						return -1, ctx.Err()
					case <-time.After(time.Hour):
						return 3, nil
					}
				},
			}, strings.NewReader("many lines"))
			if code != 3 || err != nil {
				t.Errorf("%s: code %d, err %v; want the command's own code 3", refused, code, err)
			}
		})
	}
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
