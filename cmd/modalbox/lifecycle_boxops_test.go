package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type terminateFake struct {
	types.LifecycleClient
	err error
}

func (f terminateFake) Terminate(context.Context, *types.Box) error { return f.err }

func TestRemoveLocalBox(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lc       types.LifecycleClient
		force    bool
		wantErr  bool
		wantWarn bool
	}{
		{name: "terminated", lc: terminateFake{}},
		{name: "already gone", lc: terminateFake{err: types.ErrSandboxStopped}},
		{name: "terminate failed", lc: terminateFake{err: errors.New("unavailable")}, wantErr: true},
		{name: "terminate failed with force", lc: terminateFake{err: errors.New("unavailable")}, force: true, wantWarn: true},
		{name: "already gone with force", lc: terminateFake{err: errors.New("sandbox not found")}, force: true},
		{name: "no Modal client", force: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv("MODALBOX_DIR", t.TempDir())
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			box := &types.Box{Name: "ml", SandboxID: "sb-1", Status: types.StatusRunning}
			if err := st.CreateBox(ctx, box); err != nil {
				t.Fatal(err)
			}
			var errOut bytes.Buffer
			err = removeLocalBox(ctx, box, st, tc.lc, tc.force, &errOut)
			_, getErr := st.GetBox(ctx, "ml")
			if (err != nil) != tc.wantErr || errors.Is(getErr, types.ErrBoxNotFound) == tc.wantErr {
				t.Errorf("err = %v, record lookup = %v", err, getErr)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "--force") {
				t.Errorf("error %q does not mention --force", err)
			}
			if warned := strings.Contains(errOut.String(), "removing local record due to --force"); warned != tc.wantWarn {
				t.Errorf("stderr = %q", errOut.String())
			}
		})
	}
}
