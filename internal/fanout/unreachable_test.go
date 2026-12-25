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

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// The outage that lost an upload may still be going on when its sandbox is to be
// removed or paused.
func TestTeardownOutlastsAnOutage(t *testing.T) {
	unavailable := fmt.Errorf("terminate sandbox sb-m0: %w (the box stays on record)", errNoRoute)
	for _, tc := range []struct {
		name   string
		err    error
		outage time.Duration
		ok     bool
		most   time.Duration
	}{
		{"short outage", unavailable, 20 * time.Second, true, 30 * time.Second},
		{"no connection", fmt.Errorf("load sandbox: %w", types.ErrModalUnreachable), 20 * time.Second, true, 30 * time.Second},
		{"left running by a pause", fmt.Errorf("%w: sandbox sb-m0: %w", types.ErrSandboxLeftRunning, errNoRoute), 20 * time.Second, true, 30 * time.Second},
		{"long outage", unavailable, time.Hour, false, unreachableRetry},
		{"another error", status.Error(codes.PermissionDenied, "no"), time.Second, false, 0},
		{"plain error", errors.New("disk full"), time.Second, false, 0},
	} {
		for _, after := range []string{AfterRm, AfterPause} {
			t.Run(tc.name+"/"+after, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f, errOut := newTestFleet(&fakeLC{}, 1, 1)
					f.Create(t.Context(), nil)
					start := time.Now()
					down := func() error {
						if time.Since(start) < tc.outage {
							return tc.err
						}
						return nil
					}
					remove, pause := f.Remove, f.Pause
					f.Remove = func(ctx context.Context, b *types.Box, w io.Writer) error {
						return errors.Join(down(), remove(ctx, b, w))
					}
					f.Pause = func(ctx context.Context, b *types.Box) (*types.Box, error) {
						if err := down(); err != nil {
							return nil, err
						}
						return pause(ctx, b)
					}
					f.ApplyAfter(t.Context(), after)

					m := f.Members[0]
					if ok := m.Status == StateRemoved || m.Status == StatePaused; ok != tc.ok || ok != (m.AfterError == "") {
						t.Errorf("status %q, error %q, want ok = %v", m.Status, m.AfterError, tc.ok)
					}
					if d := time.Since(start); d > tc.most {
						t.Errorf("took %s, want at most %s", d, tc.most)
					}
					if n := strings.Count(errOut.String(), "trying again"); n > 1 || (n == 1) != (tc.most > 0) {
						t.Errorf("%d notices:\n%s", n, errOut)
					}
					if left := len(f.LeftoverNames(false, after)); (left == 0) != tc.ok {
						t.Errorf("%d leftovers reported", left)
					}
				})
			})
		}
	}
}
