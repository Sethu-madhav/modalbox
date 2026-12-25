package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// gatedExecs are commands that say when they start, and end when the test lets
// them. A command is a label, which is also what it prints. It fails the test if
// two overlap in one box.
type gatedExecs struct {
	started chan string

	mu    sync.Mutex
	gates map[string]chan struct{}
	inBox map[string]int
	most  int // at the same time
	log   []string
}

func (g *gatedExecs) gate(label string) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates[label] == nil {
		g.gates[label] = make(chan struct{})
	}
	return g.gates[label]
}

func (g *gatedExecs) finish(label string) { close(g.gate(label)) }

func (g *gatedExecs) note(event string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.log = append(g.log, event)
}

func (g *gatedExecs) waitStarted(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for range want {
		select {
		case label := <-g.started:
			got = append(got, label)
		case <-time.After(testWait):
			t.Fatalf("only %v of %v started", got, want)
		}
	}
	slices.Sort(got)
	want = slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		t.Fatalf("started %v, want %v", got, want)
	}
}

// gateExecs makes commands in boxes other than those of runs wait for the test,
// except labels that start with "quick". It adds running boxes with these names.
func (h *runHarness) gateExecs(t *testing.T, boxes ...string) *gatedExecs {
	t.Helper()
	g := &gatedExecs{started: make(chan string, 256), gates: map[string]chan struct{}{}, inBox: map[string]int{}}
	now := time.Now()
	for _, name := range boxes {
		if err := h.st.CreateBox(context.Background(), &types.Box{Name: name, SandboxID: "sb-" + name, AuthToken: name, Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	forRuns := h.lc.execStreamF
	h.lc.execStreamF = func(ctx context.Context, box *types.Box, cmd []string, o *types.ExecOpts) (*types.ExecPipes, error) {
		if strings.HasPrefix(box.Name, "run-") {
			return forRuns(ctx, box, cmd, o)
		}
		label := cmd[len(cmd)-1]
		g.mu.Lock()
		g.log = append(g.log, "start "+label)
		if g.inBox[box.Name]++; g.inBox[box.Name] > 1 {
			t.Errorf("%s overlaps another command in box %s", label, box.Name)
		}
		all := 0
		for _, n := range g.inBox {
			all += n
		}
		g.most = max(g.most, all)
		g.mu.Unlock()
		g.started <- label
		return exitPipes(label, func(ctx context.Context) (int, error) {
			var err error
			if !strings.HasPrefix(label, "quick") {
				select {
				case <-g.gate(label):
				case <-ctx.Done():
					err = ctx.Err()
				}
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			g.log = append(g.log, "end "+label)
			g.inBox[box.Name]--
			return 0, err
		}), nil
	}
	return g
}

func (c *stdioClient) exec(t *testing.T, id int, box, label string) {
	t.Helper()
	c.send(t, id, "modalbox_exec", map[string]any{"name": box, "command": []string{label}})
}

// mustReceive returns the next answers by id. It fails if they don't come.
func (c *stdioClient) mustReceive(t *testing.T, ids ...int) map[int]string {
	t.Helper()
	timer := time.AfterFunc(testWait, func() { _ = c.raw.Close() })
	defer timer.Stop()
	got := map[int]string{}
	for range ids {
		id, text := c.receive(t)
		if !slices.Contains(ids, id) || got[id] != "" {
			t.Fatalf("answer to %d, want one each to %v", id, ids)
		}
		got[id] = text
	}
	return got
}

func (h *runHarness) waitTerminated(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(testWait); ; time.Sleep(2 * time.Millisecond) {
		h.lc.mu.Lock()
		got := h.lc.terminateCalls
		h.lc.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d sandboxes terminated", got, n)
		}
	}
}

func names(prefix string, n int) []string {
	var out []string
	for i := range n {
		out = append(out, fmt.Sprintf("%s%d", prefix, i))
	}
	return out
}

// All commands are in progress before the first one may end.
func TestExecsInDifferentBoxesOverlap(t *testing.T) {
	h := newRunHarness(t)
	const n = 40
	g := h.gateExecs(t, names("box", n)...)
	c := h.serve(t)
	cmds := names("cmd", n)
	go func() {
		for i := range n {
			c.exec(t, i, fmt.Sprintf("box%d", i), cmds[i])
		}
	}()
	g.waitStarted(t, cmds[:maxConcurrentRequests]...)
	for i, label := range cmds {
		g.finish(label)
		if text := c.mustReceive(t, i)[i]; !strings.Contains(text, `"stdout": "`+label+`"`) {
			t.Errorf("answer %d = %s", i, text)
		}
	}
	if g.most != maxConcurrentRequests {
		t.Errorf("%d commands at the same time, want %d", g.most, maxConcurrentRequests)
	}
}

func TestExecsInOneBoxKeepTheirOrder(t *testing.T) {
	h := newRunHarness(t)
	g := h.gateExecs(t, "a", "b")
	c := h.serve(t)
	c.exec(t, 1, "a", "a1")
	c.exec(t, 2, "modalbox-A", "a2") // the same box
	c.send(t, 3, "modalbox_status", map[string]any{"name": "a"})
	c.exec(t, 4, "a", "a3")
	c.exec(t, 5, "b", "b1")
	g.waitStarted(t, "a1", "b1")
	g.finish("a1")
	c.mustReceive(t, 1)
	g.waitStarted(t, "a2")
	g.finish("a2")
	c.mustReceive(t, 2, 3)
	g.waitStarted(t, "a3")
	g.finish("a3")
	g.finish("b1")
	c.mustReceive(t, 4, 5)
}

func TestReadsAreAnsweredDuringAnExec(t *testing.T) {
	h := newRunHarness(t)
	g := h.gateExecs(t, "a", "b")
	c := h.serve(t)
	c.exec(t, 1, "a", "a1")
	g.waitStarted(t, "a1")
	c.send(t, 2, "modalbox_list", nil)
	c.send(t, 3, toolNameRecipes, nil)
	c.send(t, 4, "modalbox_status", map[string]any{"name": "b"})
	if text := c.mustReceive(t, 2, 3, 4)[2]; !strings.Contains(text, `"name": "a"`) {
		t.Errorf("list = %s", text)
	}
	// Notifications, which clients send at any time, hold nothing up either.
	if _, err := io.WriteString(c.in, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	c.exec(t, 5, "b", "quick")
	c.mustReceive(t, 5)
	g.finish("a1")
	c.mustReceive(t, 1)
}

// What changes boxes waits for everything before it, and everything after it
// waits: a client that sends create and then list must see the box.
func TestCallsThatChangeBoxesRunAlone(t *testing.T) {
	h := newRunHarness(t)
	g := h.gateExecs(t, "a", "b")
	proceed := make(chan struct{})
	h.lc.createdF = func(b *types.Box) {
		g.note("create " + b.Name)
		<-proceed
		g.note("created " + b.Name)
	}
	c := h.serve(t)
	c.exec(t, 1, "a", "a1")
	g.waitStarted(t, "a1")
	c.send(t, 2, "modalbox_create", map[string]any{"name": "new"})
	c.send(t, 3, "modalbox_list", nil)
	c.exec(t, 4, "b", "quick-b")
	c.exec(t, 5, "new", "quick-new")
	c.send(t, 6, "modalbox_rm", map[string]any{"name": "new", "confirm": true})
	c.send(t, 7, "modalbox_list", nil)
	time.Sleep(50 * time.Millisecond) // time to start too early
	g.finish("a1")
	c.mustReceive(t, 1)
	time.Sleep(50 * time.Millisecond)
	close(proceed)
	got := c.mustReceive(t, 2, 3, 4, 5, 6, 7)
	if !strings.Contains(got[3], `"name": "new"`) || strings.Contains(got[7], `"name": "new"`) {
		t.Errorf("list after create = %s\nlist after rm = %s", got[3], got[7])
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if want := []string{"start a1", "end a1", "create new", "created new"}; len(g.log) != 8 || !slices.Equal(g.log[:4], want) {
		t.Errorf("order = %q", g.log)
	}
}

func TestExecsDoNotUseUpTheSlotsForRuns(t *testing.T) {
	h := newRunHarness(t)
	const n = maxConcurrentRequests + 20
	g := h.gateExecs(t, names("box", n)...)
	c := h.serve(t)
	c.send(t, 1000, toolNameRun, map[string]any{"command": []string{"user-command"}})
	c.mustReceive(t, 1000)
	h.waitStarted(t, 1)
	runID := h.srv.runs.list()[0].id
	for i := range n {
		c.exec(t, i, fmt.Sprintf("box%d", i), fmt.Sprintf("cmd%d", i))
	}
	g.waitStarted(t, names("cmd", maxConcurrentRequests)...)

	for i := range 3 * maxConcurrentRequests { // more than there are slots, one after another
		if _, err := fmt.Fprintf(c.in, `{"jsonrpc":"2.0","id":%d,"method":"ping"}`+"\n", 2000+i); err != nil {
			t.Fatal(err)
		}
		line, err := c.out.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, 2000+i) {
			t.Fatalf("ping = %q, %v", line, err)
		}
	}
	c.send(t, 1001, toolNameRunStatus, map[string]any{"run_id": runID})
	c.mustReceive(t, 1001)
	c.send(t, 1002, toolNameRunCancel, map[string]any{"run_id": runID})
	c.mustReceive(t, 1002)
	h.waitTerminated(t, 1)
	c.stop()
	go func() { _, _ = io.Copy(io.Discard, c.raw) }()
	_ = c.requireEnd(t)
	h.requireRunBoxesRemoved(t)
}

// requireRunBoxesRemoved checks that no sandbox of a run is on record.
func (h *runHarness) requireRunBoxesRemoved(t *testing.T) {
	t.Helper()
	boxes, _ := h.st.ListBoxes(context.Background())
	for _, b := range boxes {
		if strings.HasPrefix(b.Name, "run-") {
			t.Errorf("sandbox %s is left", b.Name)
		}
	}
}

// Requests that a client sends without waiting are all answered, also if it then
// closes its end at once, each with its own id and on its own line.
func TestPipelinedExecsAreAllAnswered(t *testing.T) {
	h := newRunHarness(t)
	const n, boxes = 200, 50
	g := h.gateExecs(t, names("box", boxes)...)
	c := h.serve(t)
	go func() {
		for i := range n {
			c.exec(t, i, fmt.Sprintf("box%d", i%boxes), fmt.Sprintf("quick-%d-%d", i%boxes, i))
		}
		_ = c.in.Close()
	}()
	var ids []int
	for i := range n {
		ids = append(ids, i)
	}
	for id, text := range c.mustReceive(t, ids...) {
		var out execOutput
		if err := json.Unmarshal([]byte(text), &out); err != nil || out.Stdout != fmt.Sprintf("quick-%d-%d", id%boxes, id) || out.Box != fmt.Sprintf("box%d", id%boxes) {
			t.Errorf("answer %d = %s (%v)", id, text, err)
		}
	}
	if err := c.requireEnd(t); err != nil {
		t.Error(err)
	}
	last := map[int]int{}
	for _, event := range g.log {
		var box, i int
		if k, _ := fmt.Sscanf(event, "start quick-%d-%d", &box, &i); k == 2 {
			if i < last[box] {
				t.Errorf("command %d of box %d started after %d", i, box, last[box])
			}
			last[box] = i
		}
	}
}

// However the server ends, the sandboxes of its runs are removed at once, and a
// call that is waking a box is waited for: its new sandbox may not be on record
// yet, and the process exits when ServeStdio returns.
func TestServeStdioEndsWithExecsInProgress(t *testing.T) {
	for name, tc := range map[string]struct {
		end      func(*testing.T, *stdioClient)
		answered bool // the client still gets the answers, also to what waits
	}{
		"stdin ends":     {func(_ *testing.T, c *stdioClient) { _ = c.in.Close() }, true},
		"told to stop":   {func(_ *testing.T, c *stdioClient) { c.stop() }, false},
		"client is gone": {func(_ *testing.T, c *stdioClient) { _ = c.raw.Close(); _ = c.in.Close() }, false},
		"write fails, stdin stays open": {func(t *testing.T, c *stdioClient) {
			_ = c.raw.Close()
			c.send(t, 90, toolNameRunStatus, nil)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunHarness(t)
			h.srv.answerWait = time.Millisecond // which is not for calls in progress
			g := h.gateExecs(t, "a", "asleep")
			asleep, _ := h.st.GetBox(context.Background(), "asleep")
			asleep.Status = types.StatusPaused
			if err := h.st.UpdateBox(context.Background(), asleep); err != nil {
				t.Fatal(err)
			}
			waking, proceed := make(chan struct{}), make(chan struct{})
			h.lc.ensureRunningF = func(_ context.Context, b *types.Box) (*types.Box, error) {
				close(waking)
				<-proceed // like a create on Modal that has gone too far to cancel
				woken := cloneBox(b)
				woken.SandboxID, woken.Status = "sb-new", types.StatusRunning
				return woken, nil
			}
			c := h.serve(t)
			c.send(t, 1, toolNameRun, map[string]any{"command": []string{"user-command"}, "count": 3})
			c.mustReceive(t, 1)
			h.waitStarted(t, 3)
			c.exec(t, 2, "asleep", "quick")
			<-waking
			c.exec(t, 3, "a", "a1")
			g.waitStarted(t, "a1")
			c.send(t, 4, "modalbox_create", map[string]any{"name": "late"})

			tc.end(t, c)
			h.waitTerminated(t, 3)
			g.finish("a1")
			select {
			case <-c.ended:
				t.Fatal("returned while a box was being woken")
			case <-time.After(50 * time.Millisecond):
			}
			close(proceed)
			if tc.answered {
				if got := c.mustReceive(t, 2, 3, 4); !strings.Contains(got[2], "quick") || !strings.Contains(got[4], "late") {
					t.Errorf("answers = %v", got)
				}
			} else {
				go func() { _, _ = io.Copy(io.Discard, c.raw) }()
			}
			_ = c.requireEnd(t)
			if box, err := h.st.GetBox(context.Background(), "asleep"); err != nil || box.SandboxID != "sb-new" {
				t.Errorf("the woken sandbox is not on record: %+v, %v", box, err)
			}
			// Nobody is left who could use a new box, or remove it.
			if _, err := h.st.GetBox(context.Background(), "late"); (err == nil) != tc.answered {
				t.Errorf("record of the box whose create waited: %v", err)
			}
			h.requireRunBoxesRemoved(t)
		})
	}
}

// A client that does not read any more holds up neither the removal of the
// sandboxes nor, when the server is told to stop, its end.
func TestStuckClientWithExecsInProgress(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnect=%v", disconnect), func(t *testing.T) {
			h := newRunHarness(t)
			h.srv.answerWait = 50 * time.Millisecond
			g := h.gateExecs(t, names("box", 4)...)
			h.start(t, map[string]any{"count": 2})
			h.waitStarted(t, 2)
			w := &heldWriter{entered: make(chan struct{}, 1), release: make(chan struct{})}
			inR, inW := io.Pipe()
			defer inW.Close()
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			c := &stdioClient{in: inW, ended: make(chan error, 1)}
			go func() { c.ended <- h.srv.ServeStdio(ctx, inR, w) }()
			for i := range 4 {
				c.exec(t, i, fmt.Sprintf("box%d", i), fmt.Sprintf("cmd%d", i))
			}
			g.waitStarted(t, names("cmd", 4)...)
			g.finish("cmd0")
			<-w.entered
			if disconnect {
				_ = inW.Close()
			} else {
				stop()
			}
			h.waitTerminated(t, 2) // with one answer stuck and three commands in progress
			for i := 1; i < 4; i++ {
				g.finish(fmt.Sprintf("cmd%d", i))
			}
			if disconnect {
				// It may only read slowly, so its answers are not dropped.
				select {
				case <-c.ended:
					t.Fatal("returned without having answered")
				case <-time.After(4 * h.srv.answerWait):
				}
				close(w.release)
			} else {
				defer close(w.release)
			}
			_ = c.requireEnd(t)
			h.requireRunBoxesRemoved(t)
		})
	}
}
