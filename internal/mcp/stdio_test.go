package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestReadMessage(t *testing.T) {
	const limit = 100
	full, over := strings.Repeat("x", limit), strings.Repeat("y", limit+1)
	long := strings.Repeat("z", 5000) // several buffers
	header := "x-pad: " + strings.Repeat("h", maxHeaderLineBytes)
	for name, tc := range map[string]struct {
		in   string
		want []string // "!" for a skipped message
		err  error    // that ends the input; nil for any
	}{
		"lines":                    {"a\n\n  \r\nb\r\n", []string{"a", "b"}, io.EOF},
		"no newline at the end":    {"a\nb", []string{"a", "b"}, io.EOF},
		"longest":                  {full + "\n" + full + "\r\n" + full, []string{full, full, full}, io.EOF},
		"one byte too long":        {over + "\na\n", []string{"!", "a"}, io.EOF},
		"far too long":             {long + "\r\na\n" + long + "\n", []string{"!", "a", "!"}, io.EOF},
		"too long without newline": {"a\n" + long, []string{"a", "!"}, io.EOF},
		"framed":                   {"Content-Length: 3\r\nX: y\r\n\r\na\nbCONTENT-LENGTH:1\n\nc", []string{"a\nb", "c"}, io.EOF},
		"framed, too long":         {fmt.Sprintf("Content-Length: %d\r\n\r\n%sa\n", len(long), long), []string{"!", "a"}, io.EOF},
		"framed, long header line": {"Content-Length: 1\n" + header + "\n\nab\n", []string{"a", "b"}, io.EOF},
		"framed, cut off":          {"Content-Length: 5\n\nab", nil, io.ErrUnexpectedEOF},
		"bad length":               {"Content-Length: -1\n\nab", nil, nil},
		"length that overflows":    {"Content-Length: 99999999999999999999\n\nab", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			br := bufio.NewReaderSize(strings.NewReader(tc.in), 64)
			var got []string
			for {
				msg, err := readMessage(br, limit)
				if errors.Is(err, errMessageTooLarge) {
					got = append(got, "!")
					continue
				}
				if err != nil {
					if tc.err != nil && !errors.Is(err, tc.err) {
						t.Errorf("ended with %v, want %v", err, tc.err)
					}
					break
				}
				got = append(got, string(msg))
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("got %.300q, want %.300q", got, tc.want)
			}
		})
	}
}

// endless is a line of n bytes that is made up while it is read.
type endless struct{ n int64 }

func (e *endless) Read(p []byte) (int, error) {
	if e.n <= 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), e.n))
	for i := range p[:n] {
		p[i] = 'x'
	}
	e.n -= int64(n)
	return n, nil
}

func TestReadMessageBoundsMemory(t *testing.T) {
	const limit, size = 64 << 10, 256 << 20
	for name, prefix := range map[string]string{"line": "", "framed": fmt.Sprintf("Content-Length: %d\n\n", size)} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := readMessage(bufio.NewReader(io.MultiReader(strings.NewReader(prefix), &endless{n: size})), limit)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, errMessageTooLarge) {
			t.Errorf("%s: %v", name, err)
		}
		if used := after.TotalAlloc - before.TotalAlloc; used > 16*limit {
			t.Errorf("%s: allocated %d bytes for a message over the limit of %d", name, used, limit)
		}
	}
}

// Ending the server would end its runs, so a message that is too long gets an
// error and everything else goes on.
func TestOversizedMessageDoesNotStopRuns(t *testing.T) {
	h := newRunHarness(t)
	c := h.serve(t)
	c.send(t, 1, toolNameRun, map[string]any{"command": []string{"user-command"}})
	c.receive(t)
	h.waitStarted(t, 1)
	go func() {
		_, _ = c.in.Write(append(bytes.Repeat([]byte("x"), maxMessageBytes+100), '\n'))
		_, _ = io.WriteString(c.in, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`+"\n")
	}()
	for i, want := range []string{`"code":-32600`, `"id":3,"result"`} {
		line, err := c.out.ReadString('\n')
		if err != nil || !strings.Contains(line, want) || i == 0 && !strings.Contains(line, `"id":null`) {
			t.Fatalf("answer %d = %.200q, %v", i, line, err)
		}
	}
	if h.srv.runs.isStopping() {
		t.Error("the runs were stopped")
	}
}

// heldWriter blocks writes until release is closed.
type heldWriter struct {
	entered, release chan struct{}
	finished         atomic.Bool
}

func (w *heldWriter) Write(p []byte) (int, error) {
	select {
	case w.entered <- struct{}{}:
	default:
	}
	<-w.release
	w.finished.Store(true)
	return len(p), nil
}

// ServeStdio does not leave an answer behind that is still being written, for
// the caller then closes the store. But a client that does not read any more
// must not keep the server from ending.
func TestServeStdioWaitsForAnswersInProgress(t *testing.T) {
	for name, tc := range map[string]struct {
		disconnect, reads bool
	}{
		"told to stop":                           {reads: true},
		"client disconnects":                     {disconnect: true, reads: true},
		"told to stop, client does not read":     {},
		"disconnects, but nobody reads its pipe": {disconnect: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunHarness(t)
			h.srv.answerWait = testWait
			if !tc.reads {
				h.srv.answerWait = 50 * time.Millisecond
			}
			w := &heldWriter{entered: make(chan struct{}, 1), release: make(chan struct{})}
			inR, inW := io.Pipe()
			defer inW.Close()
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			c := &stdioClient{in: inW, ended: make(chan error, 1)}
			go func() {
				err := h.srv.ServeStdio(ctx, inR, w)
				if tc.reads && !w.finished.Load() {
					t.Error("returned while an answer was being written")
				}
				c.ended <- err
			}()
			c.send(t, 1, toolNameRunStatus, nil)
			<-w.entered
			if tc.disconnect {
				_ = inW.Close()
			} else {
				stop()
			}
			if tc.reads {
				time.Sleep(50 * time.Millisecond) // time to return too early
				close(w.release)
			} else {
				defer close(w.release)
			}
			_ = c.requireEnd(t)
		})
	}
}

// Requests that keep arriving while the server stops: with -race this shows an
// Add that is not ordered with Wait.
func TestServeStdioStopsWhileRequestsArrive(t *testing.T) {
	for range 50 {
		h := newRunHarness(t)
		inR, inW := io.Pipe()
		ctx, stop := context.WithCancel(context.Background())
		ended := make(chan error, 1)
		go func() { ended <- h.srv.ServeStdio(ctx, inR, io.Discard) }()
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			for i := 0; ; i++ {
				if i == 20 {
					stop()
				}
				if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"); err != nil {
					return
				}
			}
		}()
		select {
		case <-ended:
		case <-time.After(testWait):
			t.Fatal("ServeStdio did not return")
		}
		_ = inR.Close()
		<-sent
		stop()
	}
}

// Stopping must not drop the answer to a request that was being worked on: it can
// name a new sandbox.
func TestServeStdioAnswersCreateInProgressWhenStopped(t *testing.T) {
	h := newRunHarness(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	h.lc.createdF = func(*types.Box) { close(entered); <-proceed }
	c := h.serve(t)
	c.send(t, 1, "modalbox_create", map[string]any{"name": "new"})
	<-entered
	c.stop()
	close(proceed)
	if id, text := c.receive(t); id != 1 || !strings.Contains(text, "new") {
		t.Errorf("answer %d: %s", id, text)
	}
	_ = c.requireEnd(t)
}

// Every tool accepts what its schema lists, and nothing else. Extra fields next
// to the arguments are the client's business.
func TestToolArgumentsAreStrict(t *testing.T) {
	h := newRunHarness(t)
	call := func(name, args string) toolCallResult {
		t.Helper()
		b, _ := h.srv.HandleRequest(context.Background(), []byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","extra":1,"params":{"name":%q,"_meta":{"progressToken":7},"task":{"ttl":1},"arguments":%s}}`, name, args)))
		var resp struct {
			Result toolCallResult
			Error  *rpcError
		}
		if err := json.Unmarshal(b, &resp); err != nil || resp.Error != nil || len(resp.Result.Content) != 1 {
			t.Fatalf("%s: %s (%v)", name, b, err)
		}
		return resp.Result
	}
	for _, def := range h.srv.allToolDefinitions() {
		if def.InputSchema["additionalProperties"] != false {
			t.Errorf("%s: the schema allows unknown arguments", def.Name)
		}
		if res := call(def.Name, `{"nonsense":1}`); !res.IsError || !strings.Contains(res.Content[0].Text, `unknown field "nonsense"`) {
			t.Errorf("%s accepted an unknown argument: %+v", def.Name, res)
		}
		for prop := range def.InputSchema["properties"].(map[string]any) {
			// null fits every type and leaves the argument unset.
			if res := call(def.Name, fmt.Sprintf(`{%q:null}`, prop)); strings.Contains(res.Content[0].Text, "unknown field") {
				t.Errorf("%s does not know its own argument %s", def.Name, prop)
			}
		}
	}
	if res := call("modalbox_list", `{}`); res.IsError {
		t.Errorf("list with _meta: %+v", res)
	}
	for raw, ok := range map[string]bool{``: true, ` null `: true, `{} `: true, `{} {}`: false, `{}]`: false, `[]`: false} {
		if err := unmarshalArgs(json.RawMessage(raw), &struct{}{}); (err == nil) != ok {
			t.Errorf("unmarshalArgs(%q) = %v", raw, err)
		}
	}
}

func TestCreateInfersGPUProfile(t *testing.T) {
	for args, want := range map[string]types.ProfileName{
		`{"name":"b","gpu":"L4"}`:                  types.ProfileGPU,
		`{"name":"b","gpu":"L4","profile":"gpu"}`:  types.ProfileGPU,
		`{"name":"b","gpu":" "}`:                   types.ProfileDev,
		`{"name":"b"}`:                             types.ProfileDev,
		`{"name":"b","gpu":"L4","profile":"lite"}`: types.ProfileLite, // which core then refuses
	} {
		h := newRunHarness(t)
		res := h.srv.callTool(context.Background(), "modalbox_create", json.RawMessage(args))
		if res.IsError || h.created() != 1 || h.lc.createdOpts[0].Profile != want {
			t.Errorf("%s: %+v", args, res)
		}
	}
	// A client that fills in defaults would otherwise send dev along with a GPU.
	for _, def := range toolDefinitions() {
		if def.Name == "modalbox_create" {
			if d, ok := def.InputSchema["properties"].(map[string]any)["profile"].(map[string]any)["default"]; ok {
				t.Errorf("the schema has the fixed default %v", d)
			}
		}
	}
}
