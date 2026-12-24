//go:build !windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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

// undeletable is a store that cannot delete the records of run sandboxes.
type undeletable struct{ types.Store }

func (undeletable) DeleteBox(context.Context, string) error { return errors.New("disk full") }

// The MCP server follows its sandboxes through a wrapper around the client. The
// dependencies as `modalbox mcp` builds them must not go past it: if a sandbox
// is terminated and only its record stays, it is not billed any more.
func TestMCPSeesSandboxesEndWithProductionDeps(t *testing.T) {
	h := newRunHarness(t)
	// The control master is closed with ssh. Record that instead of doing it.
	bin := t.TempDir()
	sshLog := filepath.Join(bin, "log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> '%s'\n", sshLog)
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	st := undeletable{h.st}
	deps := newBatchDeps(&types.Config{AppName: "modalbox"}, st, h.lc)
	deps.BaseOpts.SSHPubKey = "ssh-ed25519 AAAAtest user@mac"
	srv := mcp.NewServerWithOptions(st, h.lc, nil, mcp.WithRuns(mcp.RunsConfig{Deps: deps}))
	t.Cleanup(srv.StopRuns)
	call := func(params string) (out struct {
		RunID            string   `json:"run_id"`
		State            string   `json:"state"`
		MayStillBeBilled []string `json:"may_still_be_billed"`
	}) {
		t.Helper()
		b, _ := srv.HandleRequest(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}`))
		var resp struct {
			Result struct {
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(b, &resp); err != nil || len(resp.Result.Content) != 1 {
			t.Fatalf("response %q: %v", b, err)
		}
		if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &out); err != nil {
			t.Fatalf("answer %q: %v", resp.Result.Content[0].Text, err)
		}
		return out
	}
	id := call(`{"name":"modalbox_run","arguments":{"command":["true"]}}`).RunID
	got := call(fmt.Sprintf(`{"name":"modalbox_run_status","arguments":{"run_id":%q,"wait_secs":30}}`, id))

	h.lc.mu.Lock()
	terminated := append([]string(nil), h.lc.terminated...)
	h.lc.mu.Unlock()
	if got.State != "failed" || len(terminated) == 0 {
		t.Fatalf("state %q, terminated %v; the sandbox was to be terminated and its record to stay", got.State, terminated)
	}
	if len(got.MayStillBeBilled) != 0 {
		t.Errorf("may_still_be_billed = %v, but it was terminated", got.MayStillBeBilled)
	}
	if log := readFile(t, sshLog); !strings.Contains(log, "-O exit") || !strings.Contains(log, terminated[0]) {
		t.Errorf("the SSH control master was not closed: %q", log)
	}
}
