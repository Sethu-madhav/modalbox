package mcp

import (
	"encoding/json"
	"slices"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Calls in the same lane run one after another, in the order they arrived.
// Those in different lanes may overlap, except with an exclusive one.
const (
	// laneExclusive is for everything that is not known to be safe elsewhere:
	// what creates, wakes, pauses, snapshots or removes boxes or starts a run. It
	// waits for all earlier calls, and all later ones wait for it.
	laneExclusive = ""
	// laneRead is for calls that only read local state, and for those about runs
	// that ServeStdio could not answer at once.
	laneRead = "read"
	// laneBox and a box name is for calls that concern only that box.
	laneBox = "box "
)

// stdioCall is a message from the client that waits for its turn.
type stdioCall struct {
	payload []byte
	err     error // why there is no payload; always exclusive
	lane    string
}

// callLane returns the lane of a request.
func callLane(payload []byte) string {
	var req struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(payload, &req) != nil {
		return laneExclusive
	}
	switch req.Method {
	case "tools/call":
	case "initialize": // its answer comes before all others
		return laneExclusive
	default:
		return laneRead // touches no box
	}
	var params struct {
		Name      string `json:"name"`
		Arguments struct {
			Name string `json:"name"`
		} `json:"arguments"`
	}
	if json.Unmarshal(req.Params, &params) != nil {
		return laneExclusive
	}
	switch params.Name {
	case "modalbox_list", toolNameRecipes, toolNameRunStatus, toolNameRunCancel:
		return laneRead
	case "modalbox_exec", "modalbox_status":
		// status is not only a read: it saves the state that it finds, and what it
		// says depends on whether an exec has already woken the box.
		return laneBox + types.NormalizeBoxName(params.Arguments.Name)
	}
	return laneExclusive
}

// callQueue holds the calls that wait, oldest first, and knows which lanes are
// in use. It is not safe for concurrent use.
type callQueue struct {
	waiting []stdioCall
	running map[string]bool // by lane
}

func (q *callQueue) add(c stdioCall) { q.waiting = append(q.waiting, c) }

// next takes the oldest call that may start now out of the queue. Its lane is
// then in use until finished is called.
func (q *callQueue) next() (stdioCall, bool) {
	if q.running[laneExclusive] {
		return stdioCall{}, false
	}
	boxes := len(q.running)
	if q.running[laneRead] {
		boxes--
	}
	for i, c := range q.waiting {
		if c.lane == laneExclusive {
			if i > 0 || len(q.running) > 0 {
				break // and nothing overtakes it
			}
		} else if q.running[c.lane] || c.lane != laneRead && boxes >= maxConcurrentRequests {
			continue
		}
		q.waiting = slices.Delete(q.waiting, i, i+1)
		if q.running == nil {
			q.running = map[string]bool{}
		}
		q.running[c.lane] = true
		return c, true
	}
	return stdioCall{}, false
}

func (q *callQueue) finished(lane string) { delete(q.running, lane) }
