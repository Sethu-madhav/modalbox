package fanout

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestFleetPausesToKeepOutputWithoutDelayingOthers(t *testing.T) {
	f, errOut := newTestFleet(&fakeLC{}, 3, 1) // one at a time
	f.Live = &Live{}
	removed := make(chan string, 3)
	f.Remove = func(_ context.Context, b *types.Box, _ io.Writer) error { removed <- b.Name; return nil }
	f.Pause = func(_ context.Context, b *types.Box) (*types.Box, error) {
		if f.Live.Unsaved("m0") == nil {
			t.Error("m0 is not known to hold output")
		}
		for range 2 {
			select {
			case <-removed:
			case <-time.After(5 * time.Second):
				t.Error("the others are not removed while a disk is being saved")
			}
		}
		return b, nil
	}
	f.Create(context.Background(), nil)
	if got := f.Live.Status(); strings.Count(got, ": running\n") != 3 {
		t.Errorf("status = %q", got)
	}
	f.Members[0].Unsaved = NewUnsaved("m0", "/out")
	f.ApplyAfter(context.Background(), AfterRm)
	if m := f.Members[0]; m.Status != StatePaused || m.Unsaved == nil {
		t.Errorf("m0 = %+v", m)
	}
	if f.Live.Status() != "" || !strings.Contains(errOut.String(), "[m0] the output exists only in this sandbox now") {
		t.Errorf("live %q\n%s", f.Live.Status(), errOut.String())
	}
}

// A stopping MCP server can have removed the sandbox first.
func TestFleetReportsLostOutput(t *testing.T) {
	f, _ := newTestFleet(&fakeLC{}, 1, 1)
	f.Pause = func(context.Context, *types.Box) (*types.Box, error) { return nil, ErrAlreadyRemoved }
	f.Create(context.Background(), nil)
	m := f.Members[0]
	m.Unsaved = NewUnsaved("m0", "/out")
	f.ApplyAfterOne(context.Background(), m, AfterRm)
	if m.Status != StateRemoved || m.Unsaved != nil || m.LostOutput == nil || m.AfterError != "" || m.EndedAt.IsZero() {
		t.Errorf("member = %+v; it must not be reported as kept or as still running", m)
	}
}

// Whoever removes sandboxes must learn at once that a command has finished, not
// only when its last output has been read.
func TestStreamCommandReportsExitBeforeDraining(t *testing.T) {
	r, w := io.Pipe()
	exited := make(chan struct{})
	go func() {
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Error("no report while the output is still open")
		}
		_ = w.Close()
	}()
	lc := &pipesLC{pipes: &types.ExecPipes{Stdout: r, WaitContextFunc: exits(0)}}
	code, _, err := StreamCommand(context.Background(), lc, &types.Box{}, []string{"x"}, nil, 0, Hooks{Exited: func() { close(exited) }}, nopWriteCloser{io.Discard}, nopWriteCloser{io.Discard})
	if code != 0 || err != nil {
		t.Errorf("%d, %v", code, err)
	}
}

// A command that ran into its time limit was over before the interrupt.
func TestStreamCommandTimeoutThenInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lc := &pipesLC{pipes: &types.ExecPipes{WaitContextFunc: func(ctx context.Context) (int, error) {
		<-ctx.Done()
		cancel()
		return -1, ctx.Err()
	}}}
	_, started, err := StreamCommand(ctx, lc, &types.Box{}, []string{"x"}, nil, time.Second, Hooks{}, nopWriteCloser{io.Discard}, nopWriteCloser{io.Discard})
	if !started || err == nil || IsInterrupted(err) || !strings.HasPrefix(err.Error(), "timed out") {
		t.Errorf("started %v, err = %v", started, err)
	}
}
