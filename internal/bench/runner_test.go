package bench

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type harness struct {
	log      *eventLog
	store    *fakeStore
	lc       *fakeLifecycle
	drv      *fakeDriver
	progress *bytes.Buffer
	// progressOut, when set, receives the progress lines instead of progress.
	progressOut io.Writer
}

func newHarness() *harness {
	log := &eventLog{}
	st := newFakeStore(log)
	return &harness{
		log:      log,
		store:    st,
		lc:       newFakeLifecycle(log),
		drv:      newFakeDriver(log, st),
		progress: &bytes.Buffer{},
	}
}

func (h *harness) run(t *testing.T, ctx context.Context, opts Options) (*Report, error) {
	t.Helper()
	var progress io.Writer = h.progress
	if h.progressOut != nil {
		progress = h.progressOut
	}
	return Run(ctx, Deps{
		Lifecycle: h.lc,
		Store:     h.store,
		Driver:    h.drv,
		Progress:  progress,
		TempDir:   t.TempDir(),
	}, opts)
}

// signalWriter passes writes on to w and closes seen the first time one of
// them contains needle.
type signalWriter struct {
	w      io.Writer
	needle string
	seen   chan struct{}
	once   sync.Once
}

func (s *signalWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), s.needle) {
		s.once.Do(func() { close(s.seen) })
	}
	return s.w.Write(p)
}

func smallOpts() Options {
	return Options{
		Runs:           2,
		ConnectSamples: 3,
		ExecSamples:    4,
		RTTSamples:     5,
		PayloadBytes:   1 << 20,
	}
}

func topLevelNames(r *Report) []string {
	var out []string
	for _, p := range r.Phases {
		if p.Parent == "" {
			out = append(out, p.Name)
		}
	}
	return out
}

func mustFind(t *testing.T, r *Report, parent, name string) *PhaseStats {
	t.Helper()
	p := r.Find(parent, name)
	if p == nil {
		t.Fatalf("phase %q under %q not in report", name, parent)
	}
	return p
}

func TestRunHappyPath(t *testing.T) {
	h := newHarness()
	rep, err := h.run(t, context.Background(), smallOpts())
	if err != nil {
		t.Fatalf("Run: %v\nprogress:\n%s", err, h.progress)
	}

	wantOrder := []string{"auth", "create", "ssh.first", "ssh.connect", "ssh.exec", "ssh.rtt",
		"sftp.upload", "sftp.download", "pause", "wake.ssh", "terminate"}
	if got := topLevelNames(rep); strings.Join(got, ",") != strings.Join(wantOrder, ",") {
		t.Errorf("phase order = %v, want %v", got, wantOrder)
	}
	if rep.RunsCompleted != 2 || rep.RunsRequested != 2 || rep.Error != "" {
		t.Errorf("runs = %d/%d err=%q", rep.RunsCompleted, rep.RunsRequested, rep.Error)
	}
	if rep.Mode.Sandbox != SandboxPersistent || !rep.Mode.Multiplexed {
		t.Errorf("mode = %+v", rep.Mode)
	}
	if rep.Options.Profile != "lite" || rep.Options.Runtime != "gvisor" || rep.Options.IdleSecs != 300 {
		t.Errorf("options = %+v", rep.Options)
	}

	counts := map[string]int{
		"auth": 1, "create": 2, "ssh.first": 2, "ssh.connect": 6, "ssh.exec": 8, "ssh.rtt": 10,
		"sftp.upload": 2, "sftp.download": 2, "pause": 2, "wake.ssh": 2, "terminate": 2,
	}
	for name, n := range counts {
		if got := mustFind(t, rep, "", name).N; got != n {
			t.Errorf("%s N = %d, want %d", name, got, n)
		}
	}

	// Recorder sub-phases are attributed to their phase.
	if p := mustFind(t, rep, "create", "create.sandbox"); p.N != 2 || p.MedianMS != 3000 || p.Depth != 1 {
		t.Errorf("create.sandbox = %+v", p)
	}
	mustFind(t, rep, "auth", "auth.check_app")
	mustFind(t, rep, "pause", "pause.rpc")
	mustFind(t, rep, "terminate", "terminate.rpc")

	// The same sub-phase name is a different quantity under each parent.
	if p := mustFind(t, rep, "ssh.connect", "proxy.wake"); p.N != 6 || p.MedianMS != 200 {
		t.Errorf("ssh.connect/proxy.wake = %+v", p)
	}
	if p := mustFind(t, rep, "wake.ssh", "proxy.wake"); p.N != 2 || p.MedianMS != 5000 {
		t.Errorf("wake.ssh/proxy.wake = %+v", p)
	}
	if p := mustFind(t, rep, "wake.ssh", "ensure.resume"); p.Depth != 2 || p.MedianMS != 4000 {
		t.Errorf("wake.ssh/ensure.resume = %+v", p)
	}
	if rep.Find("ssh.connect", "ensure.resume") != nil {
		t.Errorf("ensure.resume leaked into ssh.connect")
	}

	// ssh.session = wall - (init + wake + exec_start + first_byte); ensure.* are
	// inside proxy.wake and must not be subtracted twice.
	if p := mustFind(t, rep, "ssh.connect", "ssh.session"); p.MedianMS != 1000-380 {
		t.Errorf("ssh.connect/ssh.session median = %v, want 620", p.MedianMS)
	}
	if p := mustFind(t, rep, "wake.ssh", "ssh.session"); p.MedianMS != 6000-5180 {
		t.Errorf("wake.ssh/ssh.session median = %v, want 820", p.MedianMS)
	}

	// Sub-phases follow their parent, ensure.* right after proxy.wake.
	var wakeRows []string
	inWake := false
	for _, p := range rep.Phases {
		if p.Parent == "" {
			inWake = p.Name == "wake.ssh"
			continue
		}
		if inWake {
			wakeRows = append(wakeRows, p.Name)
		}
	}
	wantWake := "proxy.init,proxy.wake,ensure.resume,ensure.wait_ready,proxy.exec_start,proxy.first_byte,ssh.session"
	if strings.Join(wakeRows, ",") != wantWake {
		t.Errorf("wake.ssh sub-phases = %v, want %s", wakeRows, wantWake)
	}

	// 1 MiB in 2 s up, 1 s down.
	if p := mustFind(t, rep, "", "sftp.upload"); p.MiBPerSec != 0.5 || p.Bytes != 1<<20 {
		t.Errorf("upload throughput = %+v", p)
	}
	if p := mustFind(t, rep, "", "sftp.download"); p.MiBPerSec != 1 {
		t.Errorf("download throughput = %+v", p)
	}

	// Every box terminated and removed; terminate is timed with a recorder.
	calls := h.lc.terminateCalls()
	if len(calls) != 2 {
		t.Fatalf("terminate calls = %d, want 2", len(calls))
	}
	for _, c := range calls {
		if !c.hasRecorder || !c.hasDeadline || c.ctxErr != nil {
			t.Errorf("terminate call = %+v", c)
		}
		if !strings.HasPrefix(c.box.Name, BoxNamePrefix) || len(c.box.Name) != len(BoxNamePrefix)+6 {
			t.Errorf("unexpected bench box name %q", c.box.Name)
		}
	}
	if h.store.len() != 0 {
		t.Errorf("store still has %d boxes", h.store.len())
	}
	if dels := h.lc.deleteImageCalls(); len(dels) != 0 {
		t.Errorf("persistent run must not call DeleteImage, got %+v", dels)
	}

	// Master closed before pause; wake after pause; within one run.
	events := h.log.list()
	iClose, iPause, iWake := h.log.index("drv.CloseMaster"), h.log.index("lc.Pause"), h.log.index("drv.Connect.wake")
	if !(iClose >= 0 && iClose < iPause && iPause < iWake) {
		t.Errorf("want CloseMaster < Pause < wake connect, events: %v", events)
	}

	out := h.progress.String()
	for _, want := range []string{"real, billed", "[run 1/2] create", "[run 2/2] wake.ssh", "ssh.connect 3x median", "sftp.upload 2.00s (0.50 MiB/s)", "sftp.download 1.00s (1.00 MiB/s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("progress missing %q:\n%s", want, out)
		}
	}
}

func TestSessionRemainder(t *testing.T) {
	if got := sessionRemainder(time.Second, nil); got != nil {
		t.Errorf("no trace: got %v, want nil", got)
	}
	trace := []timing.Phase{{Name: "proxy.init", MS: 600}, {Name: "proxy.wake", MS: 600}, {Name: "ensure.resume", MS: 500}}
	got := sessionRemainder(time.Second, trace)
	if len(got) != 1 || got[0].Name != "ssh.session" || got[0].MS != 0 {
		t.Errorf("negative remainder not clamped: %v", got)
	}
	got = sessionRemainder(2*time.Second, trace)
	if len(got) != 1 || math.Abs(got[0].MS-800) > 1e-9 {
		t.Errorf("remainder = %v, want 800ms", got)
	}
}

func TestRunStopsOnPhaseErrorAndCleansUp(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name      string
		setup     func(h *harness)
		wantErr   string
		wantPhase string // last top-level phase that must be in the partial report
		absent    string // a later phase that must not be
	}{
		{
			name:    "create returns a half-created sandbox",
			setup:   func(h *harness) { h.lc.createErr = boom },
			wantErr: "create: boom",
			absent:  "create",
		},
		{
			name:      "ssh.first",
			setup:     func(h *harness) { h.drv.failOn["Connect"] = boom },
			wantErr:   "ssh.first: boom",
			wantPhase: "create",
			absent:    "ssh.first",
		},
		{
			name:      "upload",
			setup:     func(h *harness) { h.drv.failOn["Upload"] = boom },
			wantErr:   "sftp.upload: boom",
			wantPhase: "ssh.rtt",
			absent:    "sftp.upload",
		},
		{
			name:      "download checksum mismatch",
			setup:     func(h *harness) { h.drv.corrupt = true },
			wantErr:   "SHA-256",
			wantPhase: "sftp.upload",
			absent:    "sftp.download",
		},
		{
			name:      "pause",
			setup:     func(h *harness) { h.lc.pauseErr = boom },
			wantErr:   "pause: boom",
			wantPhase: "sftp.download",
			absent:    "pause",
		},
		{
			name:      "wake.ssh",
			setup:     func(h *harness) { h.drv.failOn["Connect.wake"] = boom },
			wantErr:   "wake.ssh: boom",
			wantPhase: "pause",
			absent:    "wake.ssh",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness()
			tt.setup(h)
			opts := smallOpts()
			opts.Runs = 3
			rep, err := h.run(t, context.Background(), opts)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
			if !strings.Contains(err.Error(), "run 1/3") {
				t.Errorf("err %q does not name the run", err)
			}
			if rep == nil {
				t.Fatal("no partial report")
			}
			if rep.RunsCompleted != 0 || rep.Error == "" {
				t.Errorf("report runs=%d error=%q", rep.RunsCompleted, rep.Error)
			}
			if tt.wantPhase != "" && rep.Find("", tt.wantPhase) == nil {
				t.Errorf("partial report lacks %q: %v", tt.wantPhase, topLevelNames(rep))
			}
			if rep.Find("", tt.absent) != nil {
				t.Errorf("partial report has %q after failure: %v", tt.absent, topLevelNames(rep))
			}
			if n := h.log.count("lc.Create"); n != 1 {
				t.Errorf("Create called %d times; later runs must not start", n)
			}
			calls := h.lc.terminateCalls()
			if len(calls) != 1 {
				t.Fatalf("Terminate called %d times, want 1", len(calls))
			}
			if calls[0].ctxErr != nil || !calls[0].hasDeadline {
				t.Errorf("cleanup terminate ctx: %+v", calls[0])
			}
			if h.store.len() != 0 {
				t.Errorf("store still has %d boxes", h.store.len())
			}
			if h.drv.master != "" {
				t.Errorf("master still open: %s", h.drv.master)
			}
			if !strings.Contains(h.progress.String(), "cleanup: terminated and removed") {
				t.Errorf("progress lacks cleanup line:\n%s", h.progress)
			}
		})
	}
}

func TestRunAuthFailureCreatesNothing(t *testing.T) {
	h := newHarness()
	h.lc.authErr = errors.New("bad token")
	rep, err := h.run(t, context.Background(), smallOpts())
	if err == nil || !strings.Contains(err.Error(), "auth: bad token") {
		t.Fatalf("err = %v", err)
	}
	if rep == nil || rep.Error == "" {
		t.Fatalf("want partial report with error, got %+v", rep)
	}
	if h.log.count("lc.Create") != 0 || len(h.lc.terminateCalls()) != 0 {
		t.Errorf("unexpected lifecycle calls: %v", h.log.list())
	}
}

func TestRunContextCancelledMidRunStillCleansUp(t *testing.T) {
	h := newHarness()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.drv.hook = func(op string, n int) {
		if op == "Connect" && n == 2 {
			cancel()
		}
	}
	rep, err := h.run(t, ctx, smallOpts())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if rep == nil || rep.Find("", "ssh.first") == nil {
		t.Fatalf("partial report missing ssh.first")
	}
	calls := h.lc.terminateCalls()
	if len(calls) != 1 {
		t.Fatalf("Terminate called %d times, want 1", len(calls))
	}
	if calls[0].ctxErr != nil {
		t.Errorf("cleanup used a cancelled context: %v", calls[0].ctxErr)
	}
	if !calls[0].hasDeadline {
		t.Errorf("cleanup context has no timeout")
	}
	if h.store.len() != 0 || h.log.count("lc.Create") != 1 {
		t.Errorf("store=%d creates=%d", h.store.len(), h.log.count("lc.Create"))
	}
}

// An interrupt that lands while the wake is in flight must not stop it: the
// wake replaces the sandbox, and cleanup can only terminate the new one once
// the wake has recorded it.
func TestRunInterruptDuringWakeLetsItFinish(t *testing.T) {
	h := newHarness()
	h.lc.sandboxPfx = "sb-" // snapshot-backed: wake recreates the sandbox
	const notice = "letting the wake that is in flight finish"
	noticed := make(chan struct{})
	h.progressOut = &signalWriter{w: h.progress, needle: notice, seen: noticed}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.drv.hook = func(op string, _ int) {
		if op == "Connect.wake" {
			cancel()
			// Keep the wake in flight until the interrupt has been noticed.
			select {
			case <-noticed:
			case <-time.After(10 * time.Second):
			}
		}
	}
	rep, err := h.run(t, ctx, smallOpts())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if rep == nil {
		t.Fatal("no report")
	}
	if rep.RunsCompleted != 1 || rep.RunsRequested != 2 {
		t.Fatalf("runs = %d/%d (error %q), want the interrupted run completed and the next not started",
			rep.RunsCompleted, rep.RunsRequested, rep.Error)
	}
	if p := rep.Find("", "wake.ssh"); p == nil || p.N != 1 {
		t.Errorf("wake.ssh = %+v, want the finished wake measured", p)
	}
	calls := h.lc.terminateCalls()
	if len(calls) != 1 || calls[0].box.SandboxID != "sb-recreated" {
		t.Fatalf("terminate calls = %+v, want the sandbox the wake created", calls)
	}
	if calls[0].ctxErr != nil {
		t.Errorf("terminate used a cancelled context: %v", calls[0].ctxErr)
	}
	if h.store.len() != 0 || h.log.count("lc.Create") != 1 {
		t.Errorf("store=%d creates=%d", h.store.len(), h.log.count("lc.Create"))
	}
	if !strings.Contains(h.progress.String(), notice) {
		t.Errorf("progress does not explain the wait:\n%s", h.progress)
	}
}

// A wake that outlives the grace period is stopped and the box still removed.
func TestRunWakeGraceExpires(t *testing.T) {
	h := newHarness()
	h.lc.sandboxPfx = "sb-"
	h.drv.hangWake = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.drv.hook = func(op string, _ int) {
		if op == "Connect.wake" {
			cancel()
		}
	}
	opts := smallOpts()
	opts.WakeGrace = 20 * time.Millisecond
	rep, err := h.run(t, ctx, opts)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "wake.ssh") {
		t.Fatalf("err = %v, want the wake stopped", err)
	}
	if rep == nil || rep.RunsCompleted != 0 || rep.Find("", "wake.ssh") != nil {
		t.Errorf("report = %+v, want no completed run and no wake sample", rep)
	}
	calls := h.lc.terminateCalls()
	if len(calls) != 1 || calls[0].box.SandboxID != "sb-1" || calls[0].ctxErr != nil {
		t.Fatalf("terminate calls = %+v, want one cleanup of sb-1 on a live context", calls)
	}
	if h.store.len() != 0 {
		t.Errorf("store still has %d boxes", h.store.len())
	}
	if dels := h.lc.deleteImageCalls(); len(dels) != 1 || dels[0].imageID != "im-pause-sb-1" || dels[0].ctxErr != nil {
		t.Errorf("DeleteImage calls = %+v, want im-pause-sb-1 on a live context", dels)
	}
	out := h.progress.String()
	for _, want := range []string{"did not finish within 20ms", "5m0s idle timeout"} {
		if !strings.Contains(out, want) {
			t.Errorf("progress lacks %q:\n%s", want, out)
		}
	}
}

// The grace is for a wake that is in flight, not a licence to start one.
func TestRunInterruptBeforeWakeDoesNotStartIt(t *testing.T) {
	h := newHarness()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.lc.onPause = cancel
	_, err := h.run(t, ctx, smallOpts())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n := h.log.count("drv.Connect.wake"); n != 0 {
		t.Errorf("wake connect started %d time(s) after the interrupt", n)
	}
	if len(h.lc.terminateCalls()) != 1 || h.store.len() != 0 {
		t.Errorf("terminates=%d store=%d", len(h.lc.terminateCalls()), h.store.len())
	}
}

func TestRunPanicStillCleansUp(t *testing.T) {
	h := newHarness()
	h.drv.hook = func(op string, _ int) {
		if op == "RoundTrips" {
			panic("driver exploded")
		}
	}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Errorf("expected panic to propagate")
			}
		}()
		_, _ = h.run(t, context.Background(), smallOpts())
	}()
	if len(h.lc.terminateCalls()) != 1 || h.store.len() != 0 {
		t.Errorf("after panic: terminates=%d store=%d", len(h.lc.terminateCalls()), h.store.len())
	}
}

func TestRunTerminatesSandboxReplacedByWake(t *testing.T) {
	h := newHarness()
	h.lc.sandboxPfx = "sb-" // snapshot-backed: wake recreates the sandbox
	opts := smallOpts()
	opts.Runs = 1
	rep, err := h.run(t, context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mode.Sandbox != SandboxSnapshot {
		t.Errorf("mode = %q, want snapshot", rep.Mode.Sandbox)
	}
	calls := h.lc.terminateCalls()
	if len(calls) != 1 || calls[0].box.SandboxID != "sb-recreated" {
		t.Fatalf("terminate calls = %+v, want the store's latest sandbox sb-recreated", calls)
	}
}

func TestRunTerminateFailureKeepsRecord(t *testing.T) {
	h := newHarness()
	h.lc.terminateErr = errors.New("rpc unavailable")
	opts := smallOpts()
	rep, err := h.run(t, context.Background(), opts)
	if err == nil {
		t.Fatal("expected error")
	}
	boxes, _ := h.store.ListBoxes(context.Background())
	if len(boxes) != 1 {
		t.Fatalf("store has %d boxes, want the record kept", len(boxes))
	}
	name, id := boxes[0].Name, boxes[0].SandboxID
	msg := err.Error()
	for _, want := range []string{name, id, "rpc unavailable", "`modalbox rm " + name + "`"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
	if rep == nil || rep.RunsCompleted != 0 || rep.Find("", "wake.ssh") == nil {
		t.Errorf("partial report = %+v", rep)
	}
	if h.log.count("lc.Create") != 1 || h.log.count("store.DeleteBox") != 0 {
		t.Errorf("events: %v", h.log.list())
	}
}

func TestRunStoreCreateFailureTerminatesSandbox(t *testing.T) {
	h := newHarness()
	h.store.createErr = errors.New("disk full")
	rep, err := h.run(t, context.Background(), smallOpts())
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v", err)
	}
	calls := h.lc.terminateCalls()
	if len(calls) != 1 || calls[0].box.SandboxID != "sx-1" {
		t.Fatalf("terminate calls = %+v, want sandbox sx-1", calls)
	}
	if h.log.count("store.DeleteBox") != 0 {
		t.Errorf("deleted a record that was never saved")
	}
	if rep == nil || rep.Find("", "create") != nil {
		t.Errorf("create must not be reported when the box was not saved")
	}
}

func TestRunWarmupAndNoPayload(t *testing.T) {
	h := newHarness()
	opts := smallOpts()
	opts.Runs = 1
	opts.Warmup = true
	opts.PayloadBytes = 0
	rep, err := h.run(t, context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if h.log.count("lc.Create") != 2 || len(h.lc.terminateCalls()) != 2 {
		t.Errorf("creates=%d terminates=%d, want 2/2", h.log.count("lc.Create"), len(h.lc.terminateCalls()))
	}
	if p := mustFind(t, rep, "", "create"); p.N != 1 {
		t.Errorf("warmup create was measured: N=%d", p.N)
	}
	if p := mustFind(t, rep, "", "terminate"); p.N != 1 {
		t.Errorf("warmup terminate was measured: N=%d", p.N)
	}
	if h.drv.calls["Upload"] != 0 || h.drv.calls["Download"] != 0 {
		t.Errorf("transfers ran with --size 0")
	}
	if rep.Find("", "sftp.upload") != nil || rep.Find("", "sftp.download") != nil {
		t.Errorf("transfer phases reported with --size 0")
	}
	// The warmup box is gone before the measured box is created.
	if first, second := h.log.index("lc.Terminate"), indexNth(h.log.list(), "lc.Create", 2); first < 0 || first > second {
		t.Errorf("warmup box not terminated before the first measured create: %v", h.log.list())
	}
	if !strings.Contains(h.progress.String(), "[warmup] create") {
		t.Errorf("progress lacks warmup line:\n%s", h.progress)
	}
}

func indexNth(events []string, prefix string, n int) int {
	seen := 0
	for i, e := range events {
		if strings.HasPrefix(e, prefix) {
			seen++
			if seen == n {
				return i
			}
		}
	}
	return -1
}

func TestRunWithoutMuxSkipsExec(t *testing.T) {
	h := newHarness()
	h.drv.mux = false
	opts := smallOpts()
	opts.Runs = 1
	rep, err := h.run(t, context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if h.drv.calls["OpenMaster"] != 0 || h.drv.calls["Exec"] != 0 {
		t.Errorf("mux ops called without mux: %v", h.drv.calls)
	}
	if rep.Find("", "ssh.exec") != nil {
		t.Errorf("ssh.exec reported without mux")
	}
	if rep.Mode.Multiplexed {
		t.Errorf("mode.multiplexed = true")
	}
	if rep.Find("", "ssh.rtt") == nil || rep.Find("", "sftp.upload") == nil {
		t.Errorf("rtt/transfers must still run without mux")
	}
}

func TestRunRejectsInvalidOptions(t *testing.T) {
	h := newHarness()
	rep, err := h.run(t, context.Background(), Options{Runs: -2})
	if err == nil || rep != nil {
		t.Fatalf("rep=%v err=%v", rep, err)
	}
	if !errors.Is(err, types.ErrInvalidConfig) {
		t.Errorf("err = %v", err)
	}
	if len(h.log.list()) != 0 {
		t.Errorf("touched lifecycle: %v", h.log.list())
	}
}

func TestRunSnapshotBackedDeletesPauseSnapshot(t *testing.T) {
	h := newHarness()
	h.lc.sandboxPfx = "sb-"
	opts := smallOpts()
	opts.Runs = 2
	rep, err := h.run(t, context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Mode.Sandbox != SandboxSnapshot || rep.RunsCompleted != 2 {
		t.Fatalf("report = %+v", rep)
	}
	dels := h.lc.deleteImageCalls()
	if len(dels) != 2 {
		t.Fatalf("DeleteImage calls = %+v, want 2", dels)
	}
	wantIDs := []string{"im-pause-sb-1", "im-pause-sb-2"}
	for i, want := range wantIDs {
		if dels[i].imageID != want || dels[i].ctxErr != nil || !dels[i].hasDeadline {
			t.Errorf("DeleteImage[%d] = %+v, want imageID=%q with live deadline ctx", i, dels[i], want)
		}
	}
	// DeleteImage must happen after Terminate and store.DeleteBox.
	events := h.log.list()
	if iTerm, iDelBox, iDelImg := h.log.index("lc.Terminate"), h.log.index("store.DeleteBox"), h.log.index("lc.DeleteImage"); !(iTerm >= 0 && iTerm < iDelBox && iDelBox < iDelImg) {
		t.Errorf("want Terminate < DeleteBox < DeleteImage, events: %v", events)
	}
}

func TestRunSnapshotBackedDeletesPauseSnapshotOnFailureAndCancel(t *testing.T) {
	t.Run("wake failure after pause", func(t *testing.T) {
		h := newHarness()
		h.lc.sandboxPfx = "sb-"
		h.drv.failOn["Connect.wake"] = errors.New("wake failed")
		opts := smallOpts()
		opts.Runs = 1
		_, err := h.run(t, context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "wake failed") {
			t.Fatalf("err = %v, want wake failed", err)
		}
		dels := h.lc.deleteImageCalls()
		if len(dels) != 1 || dels[0].imageID != "im-pause-sb-1" || dels[0].ctxErr != nil || !dels[0].hasDeadline {
			t.Fatalf("DeleteImage calls = %+v, want single im-pause-sb-1 with live deadline ctx", dels)
		}
	})

	t.Run("context cancelled after pause", func(t *testing.T) {
		h := newHarness()
		h.lc.sandboxPfx = "sb-"
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.lc.onPause = cancel
		opts := smallOpts()
		opts.Runs = 1
		_, err := h.run(t, ctx, opts)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		dels := h.lc.deleteImageCalls()
		if len(dels) != 1 || dels[0].imageID != "im-pause-sb-1" || dels[0].ctxErr != nil || !dels[0].hasDeadline {
			t.Fatalf("DeleteImage calls = %+v, want single im-pause-sb-1 with non-cancelled deadline ctx", dels)
		}
	})

	t.Run("snapshot already recorded on box when pause errors", func(t *testing.T) {
		h := newHarness()
		h.lc.sandboxPfx = "sb-"
		h.lc.pauseErr = errors.New("terminate after snapshot failed")
		h.lc.onPause = func() {
			// Simulate core.ModalClient.Pause having saved SnapshotImageID to store before failing.
			boxes, _ := h.store.ListBoxes(context.Background())
			for _, b := range boxes {
				b.SnapshotImageID = "im-early-pause"
				h.store.set(b)
			}
		}
		opts := smallOpts()
		opts.Runs = 1
		_, err := h.run(t, context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "terminate after snapshot failed") {
			t.Fatalf("err = %v", err)
		}
		dels := h.lc.deleteImageCalls()
		if len(dels) != 1 || dels[0].imageID != "im-early-pause" {
			t.Fatalf("DeleteImage calls = %+v, want fallback im-early-pause", dels)
		}
	})
}

func TestRunSnapshotDeleteFailureWarnsWithoutBreakingCleanup(t *testing.T) {
	h := newHarness()
	h.lc.sandboxPfx = "sb-"
	h.lc.deleteImageErr = errors.New("image delete rpc failed")
	opts := smallOpts()
	opts.Runs = 1
	rep, err := h.run(t, context.Background(), opts)
	if err != nil {
		t.Fatalf("Run returned error on DeleteImage failure: %v", err)
	}
	if rep.RunsCompleted != 1 {
		t.Fatalf("RunsCompleted = %d, want 1", rep.RunsCompleted)
	}
	if h.store.len() != 0 {
		t.Errorf("store still has %d boxes", h.store.len())
	}
	if dels := h.lc.deleteImageCalls(); len(dels) != 1 {
		t.Fatalf("DeleteImage called %d times, want 1 (no double-delete)", len(dels))
	}
	out := h.progress.String()
	for _, want := range []string{"warning:", "im-pause-sb-1", "image delete rpc failed", "modalbox snapshot prune --older-than 1h"} {
		if !strings.Contains(out, want) {
			t.Errorf("progress warning lacks %q:\n%s", want, out)
		}
	}
}

func TestRunGPUOptionImpliesGPUProfile(t *testing.T) {
	h := newHarness()
	h.lc.sandboxPfx = "sb-"
	opts := smallOpts()
	opts.Runs = 1
	opts.GPU = "L4"
	rep, err := h.run(t, context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Options.Profile != string(types.ProfileGPU) || rep.Options.GPU != "L4" {
		t.Errorf("report options = %+v, want profile=gpu gpu=L4", rep.Options)
	}
}
