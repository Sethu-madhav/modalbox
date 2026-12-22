package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// An SSH client of the hub learns why its box did not wake, and what a wake lost.
func TestHubSSHClientSeesErrorsAndWarnings(t *testing.T) {
	const warning = `box "gpu" continues from an older snapshot – some work is lost`
	for name, tc := range map[string]struct {
		wakeErr, execErr error
		warning          string
		wantErr          []string
		wantStderr       string
	}{
		"wake fails":        {wakeErr: errors.New("no L4 available"), wantErr: []string{`wake box "gpu": no L4 available`, "502"}},
		"box removed":       {wakeErr: fmt.Errorf("not woken: %w", types.ErrBoxNotFound), wantErr: []string{"not woken", "404"}},
		"wake with warning": {warning: warning, wantStderr: "[modalbox] warning: " + warning + "\n"},
		"wake without":      {},
		"sshd fails after a wake with warning": {warning: warning, execErr: errors.New("exec refused"),
			wantErr: []string{"exec refused", warning}},
	} {
		t.Run(name, func(t *testing.T) {
			lc := &mockLifecycle{
				ensureRunningF: func(_ context.Context, box *types.Box) (*types.Box, error) {
					if tc.wakeErr != nil {
						return nil, tc.wakeErr
					}
					updated := cloneBox(box)
					updated.Status, updated.Warning = types.StatusRunning, tc.warning
					return updated, nil
				},
				execStreamF: func(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
					if tc.execErr != nil {
						return nil, tc.execErr
					}
					r, w := io.Pipe()
					return &types.ExecPipes{Stdin: w, Stdout: r, WaitContextFunc: func(context.Context) (int, error) { return 0, nil }}, nil
				},
			}
			srv, err := NewServer(ServerConfig{HubToken: "tok", Lifecycle: lc,
				Store: newMemStore(&types.Box{Name: "gpu", SandboxID: "sb-1", Status: types.StatusPaused})})
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()
			wsURL, err := ssh.BuildHubSSHWebSocketURL(ts.URL, "gpu")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var stdout, stderr bytes.Buffer
			err = ssh.RunWSBridgeURL(ctx, wsURL, "tok", strings.NewReader("SSH"), &stdout, &stderr)
			if (err != nil) != (tc.wantErr != nil) {
				t.Fatalf("error = %v", err)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			if stderr.String() != tc.wantStderr {
				t.Errorf("stderr = %q, want %q", stderr.String(), tc.wantStderr)
			}
			if strings.Contains(stdout.String(), "warning") {
				t.Errorf("stdout = %q", stdout.String())
			}
		})
	}
}
