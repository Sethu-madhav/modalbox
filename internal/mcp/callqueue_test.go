package mcp

import (
	"fmt"
	"strings"
	"testing"
)

func TestCallLane(t *testing.T) {
	tool := func(name, args string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
	}
	for payload, want := range map[string]string{
		tool("modalbox_exec", `{"name":"a","command":"x"}`):                             "box a",
		tool("modalbox_exec", `{"name":" ModalBox-A ","command":"x"}`):                  "box a", // the same box
		tool("modalbox_exec", `{"name":"read","command":"x"}`):                          "box read",
		tool("modalbox_status", `{"name":"a"}`):                                         "box a",
		tool("modalbox_exec", `{"name":7}`):                                             laneExclusive,
		tool("modalbox_list", `{}`):                                                     laneRead,
		tool("modalbox_recipes", `{}`):                                                  laneRead,
		tool("modalbox_run_status", `{}`):                                               laneRead,
		tool("modalbox_run_cancel", `{"run_id":"r"}`):                                   laneRead,
		tool("modalbox_new_tool", `{"name":"a"}`):                                       laneExclusive,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`:                                laneRead,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`: laneRead,
		`{"jsonrpc":"2.0","id":1,"method":"initialize"}`:                                laneExclusive,
		`not json`: laneExclusive,
	} {
		if got := callLane([]byte(payload)); got != want {
			t.Errorf("callLane(%s) = %q, want %q", payload, got, want)
		}
	}
	for _, name := range []string{"create", "wake", "pause", "snapshot", "rm", "run"} {
		if got := callLane([]byte(tool("modalbox_"+name, `{"name":"a"}`))); got != laneExclusive {
			t.Errorf("modalbox_%s is in lane %q; it must run alone", name, got)
		}
	}
}

// Calls are named after their lanes: a1 and a2 are for box a, r1 is a read and !1
// is exclusive.
func TestCallQueueOrder(t *testing.T) {
	var many, manyBoxes []string
	for i := range maxConcurrentRequests {
		many = append(many, fmt.Sprintf("%c1", 'a'+i))
	}
	manyBoxes = append(append(manyBoxes, many...), "y1", "z1", "r1", "a2")
	for name, tc := range map[string]struct {
		calls string
		// Each step is the calls that start, and then the one that finishes.
		steps []string
	}{
		"boxes overlap":                 {"a1 b1 c1", []string{"a1 b1 c1"}},
		"same box in order":             {"a1 a2 b1 a3", []string{"a1 b1", "-a1", "a2", "-b1", "", "-a2", "a3"}},
		"reads overlap commands":        {"a1 r1 r2", []string{"a1 r1", "-r1", "r2"}},
		"exclusive waits for all":       {"a1 r1 !1", []string{"a1 r1", "-a1", "", "-r1", "!1"}},
		"nothing overtakes exclusive":   {"a1 !1 r1 b1 !2", []string{"a1", "-a1", "!1", "-!1", "r1 b1", "-b1", "", "-r1", "!2"}},
		"exclusive runs one at a time":  {"!1 !2", []string{"!1", "-!1", "!2"}},
		"boxes are limited, reads not":  {strings.Join(manyBoxes, " "), []string{strings.Join(many, " ") + " r1", "-b1", "y1", "-a1", "z1", "-c1", "a2"}},
		"a read leaves room for boxes":  {"r1 " + strings.Join(many, " "), []string{"r1 " + strings.Join(many, " ")}},
		"a waiting box blocks no other": {"a1 a2 a3 a4 b1 b2", []string{"a1 b1", "-b1", "b2"}},
	} {
		t.Run(name, func(t *testing.T) {
			lane := func(c string) string {
				switch c[0] {
				case '!':
					return laneExclusive
				case 'r':
					return laneRead
				}
				return laneBox + c[:1]
			}
			var q callQueue
			for _, c := range strings.Fields(tc.calls) {
				q.add(stdioCall{payload: []byte(c), lane: lane(c)})
			}
			for i, step := range tc.steps {
				if done, ok := strings.CutPrefix(step, "-"); ok {
					q.finished(lane(done))
					continue
				}
				var started []string
				for c, ok := q.next(); ok; c, ok = q.next() {
					started = append(started, string(c.payload))
				}
				if got := strings.Join(started, " "); got != step {
					t.Fatalf("step %d started %q, want %q", i, got, step)
				}
			}
		})
	}
}
