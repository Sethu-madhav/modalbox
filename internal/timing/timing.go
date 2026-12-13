// Package timing records named phase durations through a context so that
// benchmarks can see where time goes inside lifecycle and SSH-proxy calls.
//
// Recording is opt-in: when the context carries no Recorder, Start and Since
// are no-ops that neither allocate nor read the clock.
package timing

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// EnvTraceFile names the environment variable that makes `modalbox ssh-proxy`
// append one JSON trace line per invocation to the given file path.
const EnvTraceFile = "MODALBOX_TIMINGS_FILE"

// Phase is one named, timed span.
type Phase struct {
	Name string  `json:"name"`
	MS   float64 `json:"ms"` // duration in milliseconds, fractional
}

// Duration converts the phase's millisecond value back to a time.Duration.
func (p Phase) Duration() time.Duration {
	return time.Duration(p.MS * float64(time.Millisecond))
}

// Recorder collects phases in record order. It is safe for concurrent use.
type Recorder struct {
	mu     sync.Mutex
	phases []Phase
}

// NewRecorder returns an empty Recorder.
func NewRecorder() *Recorder {
	return &Recorder{}
}

// Add records a phase. It is a no-op on a nil Recorder.
func (r *Recorder) Add(name string, d time.Duration) {
	if r == nil {
		return
	}
	p := Phase{Name: name, MS: float64(d) / float64(time.Millisecond)}
	r.mu.Lock()
	r.phases = append(r.phases, p)
	r.mu.Unlock()
}

// Phases returns a copy of the recorded phases in record order. It returns
// nil on a nil Recorder.
func (r *Recorder) Phases() []Phase {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phases == nil {
		return nil
	}
	out := make([]Phase, len(r.phases))
	copy(out, r.phases)
	return out
}

type ctxKey struct{}

// WithRecorder returns a context that carries r.
func WithRecorder(ctx context.Context, r *Recorder) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKey{}, r)
}

// FromContext returns the Recorder carried by ctx, or nil when there is none
// (including for a nil ctx).
func FromContext(ctx context.Context) *Recorder {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(ctxKey{}).(*Recorder)
	return r
}

func noop() {}

// Start begins timing name; the returned stop func records the elapsed time
// when called. When ctx carries no recorder it returns a shared no-op func
// (no allocation, no clock read).
func Start(ctx context.Context, name string) (stop func()) {
	r := FromContext(ctx)
	if r == nil {
		return noop
	}
	start := time.Now()
	return func() { r.Add(name, time.Since(start)) }
}

// Since records time.Since(start) under name when ctx carries a recorder.
func Since(ctx context.Context, name string, start time.Time) {
	if r := FromContext(ctx); r != nil {
		r.Add(name, time.Since(start))
	}
}

// Trace is one JSON line in a trace file.
type Trace struct {
	Command string  `json:"command"`        // e.g. "ssh-proxy"
	Host    string  `json:"host,omitempty"` // box name
	Error   string  `json:"error,omitempty"`
	Phases  []Phase `json:"phases"`
}

// AppendTrace appends t as a single JSON line (O_APPEND|O_CREATE, mode 0600).
func AppendTrace(path string, t Trace) error {
	if t.Phases == nil {
		t.Phases = []Phase{}
	}
	line, err := json.Marshal(t)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	// One Write call so concurrent appenders do not interleave within a line.
	if _, err := f.Write(line); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadTraces reads every JSON line in path. A missing file yields (nil, nil);
// blank lines are skipped.
func ReadTraces(path string) ([]Trace, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Trace
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), len(data)+1)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var t Trace
		if err := json.Unmarshal(line, &t); err != nil {
			return out, fmt.Errorf("%s:%d: %w", path, lineNo, err)
		}
		out = append(out, t)
	}
	if err := sc.Err(); err != nil {
		return out, err
	}
	return out, nil
}
