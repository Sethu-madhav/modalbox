package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type unreachableFake struct {
	types.LifecycleClient
	calls atomic.Int32
}

func (f *unreachableFake) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	f.calls.Add(1)
	return "", types.ErrModalUnreachable
}

func TestRefreshStopsWhenModalIsUnreachable(t *testing.T) {
	boxes := make([]*types.Box, 50)
	for i := range boxes {
		boxes[i] = &types.Box{Name: fmt.Sprintf("b%d", i), SandboxID: "sx-1", Status: types.StatusRunning}
	}
	lc := &unreachableFake{}
	failed, err := refreshBoxesStatus(context.Background(), boxes, nil, lc, time.Now())
	if failed != len(boxes) || !errors.Is(err, types.ErrModalUnreachable) {
		t.Errorf("refresh = %d failed, %v; want all %d", failed, err, len(boxes))
	}
	// Those that had begun share one attempt to connect.
	if n := lc.calls.Load(); n > lsRefreshConcurrency {
		t.Errorf("asked %d times, want at most %d", n, lsRefreshConcurrency)
	}
}

// The state on record must not pass for the live one.
func TestReadersSayWhenModalIsUnreachable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MODALBOX_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("MODALBOX_HUB", "")
	t.Setenv("MODAL_CONFIG_PATH", filepath.Join(dir, "absent.toml"))
	t.Setenv("MODAL_TOKEN_ID", "ak-test")
	t.Setenv("MODAL_TOKEN_SECRET", "as-test")
	var urls []string
	for range 2 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, "http://"+ln.Addr().String())
		_ = ln.Close()
	}
	t.Setenv("MODAL_SERVER_URL", strings.Join(urls, ","))

	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two"} {
		if err := st.CreateBox(context.Background(), &types.Box{Name: name, SandboxID: "sx-" + name, Profile: types.ProfileDev, Status: types.StatusRunning}); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()

	run := func(args ...string) (stdout, stderr string, err error) {
		// Less than the 60 s that the SDK takes.
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
		defer cancel()
		var out, errOut bytes.Buffer
		cmd := newRootCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		err = cmd.ExecuteContext(ctx)
		return out.String(), errOut.String(), err
	}
	for _, args := range [][]string{{"status", "one"}, {"status", "one", "--json"}, {"ls", "--refresh"}, {"ls", "--refresh", "--json"}} {
		out, errOut, err := run(args...)
		if err != nil || !strings.Contains(out, "running") {
			t.Errorf("%v = %q, %v", args, out, err)
		}
		if !strings.Contains(errOut, types.ErrModalUnreachable.Error()) || !strings.Contains(errOut, "local record") {
			t.Errorf("%v does not say that the state is not live: %q", args, errOut)
		}
	}
	if out, _, err := run("doctor"); err == nil || !strings.Contains(out, types.ErrModalUnreachable.Error()) {
		t.Errorf("doctor = %q, %v", out, err)
	}
}
