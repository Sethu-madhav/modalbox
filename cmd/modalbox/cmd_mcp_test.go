//go:build !windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/mcp"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const mcpHelperEnv = "MODALBOX_TEST_MCP_REMOVED_FILE"

// TestMCPHelperProcess is not a test: TestMCPProcessRemovesSandboxesWhenEnded
// runs it as a server process of its own, with a fake Modal.
func TestMCPHelperProcess(t *testing.T) {
	removedFile := os.Getenv(mcpHelperEnv)
	if removedFile == "" {
		t.Skip("helper of another test")
	}
	h := newRunHarness(t)
	h.remove = func(_ context.Context, b *types.Box, _ io.Writer) error {
		f, err := os.OpenFile(removedFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = fmt.Fprintln(f, b.Name)
		return err
	}
	srv := mcp.NewServerWithOptions(h.st, h.lc, nil, mcp.WithRuns(mcp.RunsConfig{Deps: h.deps()}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // as in main
	defer stop()
	if err := serveMCP(ctx, srv, os.Stdin, os.Stdout); err != nil {
		t.Logf("serveMCP: %v", err)
	}
}

func TestMCPProcessRemovesSandboxesWhenEnded(t *testing.T) {
	const status = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"modalbox_run_status"}}` + "\n"
	type endFunc = func(p *os.Process, stdin io.WriteCloser, stdout io.Closer) error
	hangup := func(p *os.Process, _ io.WriteCloser, _ io.Closer) error { return p.Signal(syscall.SIGHUP) }
	for name, tc := range map[string]struct {
		end   endFunc
		nohup bool
		want  int // sandboxes removed
	}{
		"stdin closed": {want: 2, end: func(_ *os.Process, stdin io.WriteCloser, _ io.Closer) error { return stdin.Close() }},
		"SIGINT":       {want: 2, end: func(p *os.Process, _ io.WriteCloser, _ io.Closer) error { return p.Signal(os.Interrupt) }},
		"SIGTERM":      {want: 2, end: func(p *os.Process, _ io.WriteCloser, _ io.Closer) error { return p.Signal(syscall.SIGTERM) }},
		"SIGHUP":       {want: 2, end: hangup},
		"SIGHUP under nohup": {nohup: true, want: 0, end: func(p *os.Process, _ io.WriteCloser, _ io.Closer) error {
			_ = p.Signal(syscall.SIGHUP)
			time.Sleep(500 * time.Millisecond)
			return p.Kill() // fails if the server has ended
		}},
		"stdout broken": {want: 2, end: func(_ *os.Process, stdin io.WriteCloser, stdout io.Closer) error {
			_ = stdout.Close()
			_, err := io.WriteString(stdin, status)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			removed := filepath.Join(t.TempDir(), "removed")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			args := []string{os.Args[0], "-test.run=^TestMCPHelperProcess$"}
			if tc.nohup {
				args = append([]string{"/bin/sh", "-c", `trap "" HUP; exec "$@"`, "sh"}, args...)
			}
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Env = append(os.Environ(), mcpHelperEnv+"="+removed)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(stdin, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"modalbox_run","arguments":{"command":["sleep","60"],"count":2}}}`+"\n"); err != nil {
				t.Fatal(err)
			}
			r := bufio.NewReader(stdout)
			requireRPCLine(t, r)
			// Wait until both sandboxes exist.
			for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if _, err := io.WriteString(stdin, strings.Replace(status, `"modalbox_run_status"`, `"modalbox_run_status","arguments":{"run_id":"abc123"}`, 1)); err != nil {
					t.Fatal(err)
				}
				if strings.Count(requireRPCLine(t, r), "running in /home/dev") == 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("sandboxes did not start")
				}
			}
			if err := tc.end(cmd.Process, stdin, stdout); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait() // the test binary's own exit status does not matter
			if ctx.Err() != nil {
				t.Fatal("the server did not exit")
			}
			data, _ := os.ReadFile(removed)
			if n := strings.Count(string(data), "run-abc123-"); n != tc.want {
				t.Errorf("%d of 2 sandboxes removed before exit, want %d: %q", n, tc.want, data)
			}
		})
	}
}

func requireRPCLine(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	line, err := r.ReadString('\n')
	var resp struct {
		JSONRPC string `json:"jsonrpc"`
	}
	if err != nil || json.Unmarshal([]byte(line), &resp) != nil || resp.JSONRPC != "2.0" {
		t.Fatalf("stdout has %q (%v), want a JSON-RPC response", line, err)
	}
	return line
}

func TestMCPAllowDirFlagMustExist(t *testing.T) {
	t.Setenv("MODALBOX_DIR", t.TempDir())
	cmd := newRootCmd()
	cmd.SetArgs([]string{"mcp", "--allow-dir", filepath.Join(t.TempDir(), "nope")})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--allow-dir") {
		t.Errorf("error = %v", err)
	}
}
