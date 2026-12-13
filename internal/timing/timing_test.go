package timing

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestRecorderKeepsRecordOrder(t *testing.T) {
	r := NewRecorder()
	r.Add("a", time.Millisecond)
	r.Add("b", 2500*time.Microsecond)
	r.Add("a", 0)

	got := r.Phases()
	want := []Phase{{Name: "a", MS: 1}, {Name: "b", MS: 2.5}, {Name: "a", MS: 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Phases() = %+v, want %+v", got, want)
	}

	// Phases returns a copy.
	got[0].Name = "mutated"
	if r.Phases()[0].Name != "a" {
		t.Fatal("Phases() returned a slice aliasing the recorder's state")
	}
}

func TestRecorderEmptyPhasesIsNil(t *testing.T) {
	if got := NewRecorder().Phases(); got != nil {
		t.Fatalf("Phases() on empty recorder = %+v, want nil", got)
	}
}

func TestRecorderConcurrentAdd(t *testing.T) {
	const goroutines, perG = 16, 100
	r := NewRecorder()
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				r.Add(fmt.Sprintf("g%d", g), time.Duration(i))
				_ = r.Phases()
			}
		}(g)
	}
	wg.Wait()

	phases := r.Phases()
	if len(phases) != goroutines*perG {
		t.Fatalf("len(Phases()) = %d, want %d", len(phases), goroutines*perG)
	}
	// Per-goroutine order is preserved.
	next := map[string]time.Duration{}
	for _, p := range phases {
		if want := next[p.Name]; p.Duration() != want {
			t.Fatalf("phase %s duration = %v, want %v (out of order)", p.Name, p.Duration(), want)
		}
		next[p.Name]++
	}
}

func TestNilRecorderIsSafe(t *testing.T) {
	var r *Recorder
	r.Add("x", time.Second)
	if got := r.Phases(); got != nil {
		t.Fatalf("nil Recorder Phases() = %+v, want nil", got)
	}
}

func TestContextRoundTrip(t *testing.T) {
	r := NewRecorder()
	ctx := WithRecorder(context.Background(), r)
	if FromContext(ctx) != r {
		t.Fatal("FromContext did not return the attached recorder")
	}
	if FromContext(context.Background()) != nil {
		t.Fatal("FromContext(background) != nil")
	}
	var nilCtx context.Context
	if FromContext(nilCtx) != nil {
		t.Fatal("FromContext(nil) != nil")
	}
}

func TestStartAndSinceWithoutRecorderAreNoOps(t *testing.T) {
	ctx := context.Background()
	stop := Start(ctx, "x")
	stop()
	Since(ctx, "y", time.Now().Add(-time.Second))

	allocs := testing.AllocsPerRun(100, func() {
		Start(ctx, "x")()
	})
	if allocs != 0 {
		t.Fatalf("Start without recorder allocated %v times per run, want 0", allocs)
	}
}

func TestStartAndSinceRecord(t *testing.T) {
	r := NewRecorder()
	ctx := WithRecorder(context.Background(), r)

	stop := Start(ctx, "start")
	time.Sleep(2 * time.Millisecond)
	stop()
	Since(ctx, "since", time.Now().Add(-50*time.Millisecond))

	phases := r.Phases()
	if len(phases) != 2 || phases[0].Name != "start" || phases[1].Name != "since" {
		t.Fatalf("phases = %+v, want [start since]", phases)
	}
	if phases[0].Duration() < 2*time.Millisecond {
		t.Errorf("start duration = %v, want >= 2ms", phases[0].Duration())
	}
	if phases[1].Duration() < 50*time.Millisecond {
		t.Errorf("since duration = %v, want >= 50ms", phases[1].Duration())
	}
}

func TestPhaseDurationRoundTrip(t *testing.T) {
	for _, d := range []time.Duration{0, time.Microsecond, 1500 * time.Microsecond, 1234567 * time.Microsecond, 3 * time.Minute} {
		r := NewRecorder()
		r.Add("d", d)
		got := r.Phases()[0].Duration()
		if diff := got - d; diff < -time.Nanosecond || diff > time.Nanosecond {
			t.Errorf("Duration round trip for %v = %v", d, got)
		}
	}
}

func TestAppendAndReadTraces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traces.jsonl")

	traces := []Trace{
		{Command: "ssh-proxy", Host: "api", Phases: []Phase{{Name: "proxy.init", MS: 1.25}, {Name: "proxy.wake", MS: 300}}},
		{Command: "ssh-proxy", Host: "api", Error: "boom", Phases: []Phase{{Name: "proxy.init", MS: 2}}},
		{Command: "ssh-proxy", Phases: []Phase{}},
	}
	for _, tr := range traces {
		if err := AppendTrace(path, tr); err != nil {
			t.Fatalf("AppendTrace error = %v", err)
		}
	}

	got, err := ReadTraces(path)
	if err != nil {
		t.Fatalf("ReadTraces error = %v", err)
	}
	if !reflect.DeepEqual(got, traces) {
		t.Fatalf("ReadTraces = %+v, want %+v", got, traces)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat error = %v", err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("trace file mode = %o, want 600", mode)
		}
	}
}

func TestAppendTraceNilPhasesEncodesEmptyArray(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traces.jsonl")
	if err := AppendTrace(path, Trace{Command: "ssh-proxy"}); err != nil {
		t.Fatalf("AppendTrace error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile error = %v", err)
	}
	if want := `{"command":"ssh-proxy","phases":[]}` + "\n"; string(data) != want {
		t.Fatalf("trace line = %q, want %q", data, want)
	}
}

func TestReadTracesMissingFile(t *testing.T) {
	got, err := ReadTraces(filepath.Join(t.TempDir(), "nope.jsonl"))
	if err != nil || got != nil {
		t.Fatalf("ReadTraces(missing) = (%+v, %v), want (nil, nil)", got, err)
	}
}

func TestReadTracesSkipsBlankLinesAndReportsBadJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traces.jsonl")
	content := "\n" + `{"command":"a","phases":[]}` + "\n   \n" + `{"command":"b","phases":[{"name":"x","ms":1}]}` + "\n\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadTraces(path)
	if err != nil {
		t.Fatalf("ReadTraces error = %v", err)
	}
	if len(got) != 2 || got[0].Command != "a" || got[1].Command != "b" || got[1].Phases[0].Name != "x" {
		t.Fatalf("ReadTraces = %+v", got)
	}

	if err := os.WriteFile(path, []byte("{not json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTraces(path); err == nil {
		t.Fatal("ReadTraces on malformed line returned nil error")
	}
}
