package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"
	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	testSandbox  = "sb-0123456789ABCDEFGHIJKL"
	otherSandbox = "sb-LKJIHGFEDCBA9876543210"
)

// execServer is a control plane and a command router for the real SDK. A command
// prints the task it runs in.
type execServer struct {
	fakeModalServer
	router *execRouter
	url    string

	mu          sync.Mutex
	taskLookups int
	access      int
	generation  int64 // of the sx- sandbox; 0: paused
	onTerminate func()
}

type execRouter struct {
	pb.UnimplementedTaskCommandRouterServer
	ln *routerListener

	mu       sync.Mutex
	token    string // the only one accepted
	startErr error
	code     int32
	starts   []string          // task IDs, one per attempt
	running  map[string]string // exec ID to task ID
	hold     chan struct{}     // if set, commands end when it is closed
	holding  chan string       // gets the exec ID when stdout has been half sent
}

type routerListener struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *routerListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
	}
	return c, err
}

func (l *routerListener) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.conns)
}

func (l *routerListener) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
}

func routerToken(n int) string {
	exp := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d,"n":%d}`, time.Now().Add(-time.Minute).Unix(), n))
	return "e30." + exp + ".x"
}

func (s *execServer) SandboxGetTaskId(_ context.Context, r *pb.SandboxGetTaskIdRequest) (*pb.SandboxGetTaskIdResponse, error) {
	s.mu.Lock()
	s.taskLookups++
	s.mu.Unlock()
	id := "ta-" + r.GetSandboxId()
	return pb.SandboxGetTaskIdResponse_builder{TaskId: &id}.Build(), nil
}

func (s *execServer) TaskGetCommandRouterAccess(context.Context, *pb.TaskGetCommandRouterAccessRequest) (*pb.TaskGetCommandRouterAccessResponse, error) {
	s.mu.Lock()
	s.access++
	s.mu.Unlock()
	s.router.mu.Lock()
	defer s.router.mu.Unlock()
	return pb.TaskGetCommandRouterAccessResponse_builder{Jwt: s.router.token, Url: s.url}.Build(), nil
}

func (s *execServer) SxSandboxSessionWaitStart(context.Context, *pb.SxSandboxSessionWaitStartRequest) (*pb.SxSandboxSessionWaitStartResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation == 0 {
		return pb.SxSandboxSessionWaitStartResponse_builder{Stopped: pb.SxSandboxSessionStopped_builder{Generation: 1}.Build()}.Build(), nil
	}
	s.router.mu.Lock()
	defer s.router.mu.Unlock()
	return pb.SxSandboxSessionWaitStartResponse_builder{Access: pb.SxSandboxSessionAccess_builder{
		Generation: s.generation, SbId: "sb-session", TaskId: fmt.Sprintf("ta-session%d", s.generation),
		CommandRouterAccess: pb.CommandRouterAccess_builder{Jwt: s.router.token, Url: s.url}.Build(),
	}.Build()}.Build(), nil
}

func (s *execServer) SandboxTerminate(context.Context, *pb.SandboxTerminateRequest) (*pb.SandboxTerminateResponse, error) {
	if s.onTerminate != nil {
		s.onTerminate()
	}
	return &pb.SandboxTerminateResponse{}, nil
}

func (r *execRouter) TaskExecStart(_ context.Context, req *pb.TaskExecStartRequest) (*pb.TaskExecStartResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts = append(r.starts, req.GetTaskId())
	if r.startErr != nil {
		return nil, r.startErr
	}
	r.running[req.GetExecId()] = req.GetTaskId()
	return &pb.TaskExecStartResponse{}, nil
}

func (r *execRouter) TaskExecStdioRead(req *pb.TaskExecStdioReadRequest, s grpc.ServerStreamingServer[pb.TaskExecStdioReadResponse]) error {
	r.mu.Lock()
	out, hold, holding := []byte(r.running[req.GetExecId()]), r.hold, r.holding
	r.mu.Unlock()
	sent := int(req.GetOffset())
	sendUpTo := func(to int) error {
		if sent >= to {
			return nil
		}
		from := sent
		sent = to
		return s.Send(pb.TaskExecStdioReadResponse_builder{Data: out[from:to]}.Build())
	}
	if hold != nil {
		if err := sendUpTo(len(out) / 2); err != nil {
			return err
		}
		select {
		case holding <- req.GetExecId():
		default:
		}
		select {
		case <-hold:
		case <-s.Context().Done():
			return s.Context().Err()
		}
	}
	return sendUpTo(len(out))
}

func (r *execRouter) TaskExecWait(ctx context.Context, _ *pb.TaskExecWaitRequest) (*pb.TaskExecWaitResponse, error) {
	r.mu.Lock()
	hold, code := r.hold, r.code
	r.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return pb.TaskExecWaitResponse_builder{Code: &code}.Build(), nil
}

func (r *execRouter) startedIn() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.starts)
}

func newExecServer(t *testing.T) (*modalSDKBackend, *execServer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &execRouter{ln: &routerListener{Listener: ln}, token: routerToken(0), running: map[string]string{}}
	// The router refuses a token that is no longer the current one.
	auth := func(ctx context.Context) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if got := metadata.ValueFromIncomingContext(ctx, "authorization"); len(got) != 1 || got[0] != "Bearer "+r.token {
			return status.Error(codes.Unauthenticated, "expired")
		}
		return nil
	}
	gs := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			if err := auth(ctx); err != nil {
				return nil, err
			}
			return h(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			if err := auth(ss.Context()); err != nil {
				return err
			}
			return h(srv, ss)
		}))
	pb.RegisterTaskCommandRouterServer(gs, r)
	go func() { _ = gs.Serve(r.ln) }()
	t.Cleanup(gs.Stop)
	srv := &execServer{router: r, url: "https://" + ln.Addr().String()}
	return newSDKTestBackend(t, srv), srv
}

func (s *execServer) lookups() (tasks, access int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.taskLookups, s.access
}

func startExec(t *testing.T, b *modalSDKBackend, id string) (*types.ExecPipes, error) {
	t.Helper()
	sb, err := b.GetSandbox(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return sb.Exec(t.Context(), []string{"x"}, &modal.SandboxExecParams{Stdout: modal.Pipe, Stderr: modal.Pipe})
}

func finishExec(t *testing.T, pipes *types.ExecPipes) (string, int) {
	t.Helper()
	out, err := io.ReadAll(pipes.Stdout)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	code, err := pipes.WaitContext(t.Context())
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	return string(out), code
}

func runExec(t *testing.T, b *modalSDKBackend, id string) string {
	t.Helper()
	pipes, err := startExec(t, b, id)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	out, _ := finishExec(t, pipes)
	return out
}

func wantLookups(t *testing.T, srv *execServer, want int, when string) {
	t.Helper()
	if tasks, access := srv.lookups(); tasks != want || access != want {
		t.Errorf("%s: %d task and %d access lookups, want %d of each", when, tasks, access, want)
	}
}

func TestExecReusesTheConnectionOfTheLastCommand(t *testing.T) {
	b, srv := newExecServer(t)
	for range 5 {
		if out := runExec(t, b, testSandbox); out != "ta-"+testSandbox {
			t.Fatalf("output %q", out)
		}
	}
	wantLookups(t, srv, 1, "5 commands")
	if n := srv.router.ln.count(); n != 1 {
		t.Errorf("%d router connections, want 1", n)
	}

	if out := runExec(t, b, otherSandbox); out != "ta-"+otherSandbox {
		t.Errorf("a command for another sandbox ran in %q", out)
	}
	wantLookups(t, srv, 2, "another sandbox")
}

// One command at a time, so that cancelling one cannot fail a token refresh or a
// connect that another one is waiting for.
func TestConcurrentExecsDoNotShareAHandle(t *testing.T) {
	b, srv := newExecServer(t)
	runExec(t, b, testSandbox)
	first, err := startExec(t, b, testSandbox)
	if err != nil {
		t.Fatal(err)
	}
	second, err := startExec(t, b, testSandbox)
	if err != nil {
		t.Fatal(err)
	}
	wantLookups(t, srv, 2, "second command at the same time")
	finishExec(t, first)
	finishExec(t, second)
	runExec(t, b, testSandbox)
	wantLookups(t, srv, 2, "after both")
}

// Asking twice for the exit code must not offer a handle that the next command has.
func TestSecondWaitDoesNotOfferTheHandleAgain(t *testing.T) {
	b, srv := newExecServer(t)
	first, err := startExec(t, b, testSandbox)
	if err != nil {
		t.Fatal(err)
	}
	finishExec(t, first)
	second, err := startExec(t, b, testSandbox) // on the first one's handle
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.WaitContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	third, err := startExec(t, b, testSandbox)
	if err != nil {
		t.Fatal(err)
	}
	wantLookups(t, srv, 2, "a third command while the second has the handle")
	finishExec(t, second)
	finishExec(t, third)
}

func TestExecAsksAgainWhenTheHandleMayBeStale(t *testing.T) {
	setSince := func(b *modalSDKBackend, since time.Time) {
		b.execHandles.mu.Lock()
		defer b.execHandles.mu.Unlock()
		b.execHandles.idle[testSandbox] = idleExecHandle{sb: b.execHandles.idle[testSandbox].sb, since: since}
	}
	for name, change := range map[string]func(*testing.T, *modalSDKBackend, *execServer){
		"idle for long": func(_ *testing.T, b *modalSDKBackend, _ *execServer) {
			setSince(b, time.Now().Round(0).Add(-execHandleIdle))
		},
		"clock set back": func(_ *testing.T, b *modalSDKBackend, _ *execServer) {
			setSince(b, time.Now().Round(0).Add(time.Hour))
		},
		"terminated": func(t *testing.T, b *modalSDKBackend, _ *execServer) {
			sb, err := b.GetSandbox(t.Context(), testSandbox)
			if err == nil {
				_, err = sb.Terminate(t.Context(), false)
			}
			if err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, srv := newExecServer(t)
			runExec(t, b, testSandbox)
			change(t, b, srv)
			runExec(t, b, testSandbox)
			wantLookups(t, srv, 2, name)
		})
	}

	t.Run("ended while terminating", func(t *testing.T) {
		b, srv := newExecServer(t)
		sb, err := b.GetSandbox(t.Context(), testSandbox)
		if err != nil {
			t.Fatal(err)
		}
		srv.onTerminate = func() { runExec(t, b, testSandbox) }
		if _, err := sb.Terminate(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		runExec(t, b, testSandbox)
		wantLookups(t, srv, 2, "after a command that ended while terminating")
	})

	for _, code := range []int32{128, 137, 255, -1} {
		t.Run(fmt.Sprintf("exit code %d", code), func(t *testing.T) {
			b, srv := newExecServer(t)
			srv.router.code = code
			runExec(t, b, testSandbox)
			runExec(t, b, testSandbox)
			wantLookups(t, srv, 2, "after that")
		})
	}

	t.Run("wait failed", func(t *testing.T) {
		b, srv := newExecServer(t)
		srv.router.hold = make(chan struct{})
		pipes, err := startExec(t, b, testSandbox)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := pipes.WaitContext(ctx); err == nil {
			t.Fatal("wait with a cancelled context succeeded")
		}
		close(srv.router.hold)
		runExec(t, b, testSandbox)
		wantLookups(t, srv, 2, "after an interrupted wait")
	})
}

// The sandbox was ended by someone else between two commands.
func TestExecThatFailsOnAReusedHandleIsNotRepeated(t *testing.T) {
	b, srv := newExecServer(t)
	runExec(t, b, testSandbox)
	srv.router.mu.Lock()
	srv.router.startErr = status.Error(codes.NotFound, "task not found")
	srv.router.mu.Unlock()
	if _, err := startExec(t, b, testSandbox); status.Code(err) != codes.NotFound {
		t.Fatalf("exec = %v, want the router's error", err)
	}
	if got := srv.router.startedIn(); len(got) != 2 {
		t.Errorf("%d start attempts for 2 commands", len(got))
	}
	wantLookups(t, srv, 1, "failed command")

	srv.router.mu.Lock()
	srv.router.startErr = nil
	srv.router.mu.Unlock()
	runExec(t, b, testSandbox)
	wantLookups(t, srv, 2, "command after the failed one")
}

func TestExecOnAReusedHandleRefreshesItsToken(t *testing.T) {
	b, srv := newExecServer(t)
	runExec(t, b, testSandbox)
	srv.router.mu.Lock()
	srv.router.token = routerToken(1)
	srv.router.mu.Unlock()
	if out := runExec(t, b, testSandbox); out != "ta-"+testSandbox {
		t.Errorf("output %q", out)
	}
	if got := srv.router.startedIn(); len(got) != 2 {
		t.Errorf("%d accepted start attempts for 2 commands", len(got))
	}
}

func TestExecSurvivesACutConnection(t *testing.T) {
	b, srv := newExecServer(t)
	runExec(t, b, testSandbox)
	srv.router.ln.cut()
	runExec(t, b, testSandbox)
	// Both commands count once, even if the second had to be sent twice.
	srv.router.mu.Lock()
	if n := len(srv.router.running); n != 2 {
		t.Errorf("%d commands ran, want 2", n)
	}
	srv.router.hold, srv.router.holding = make(chan struct{}), make(chan string, 1)
	srv.router.mu.Unlock()

	pipes, err := startExec(t, b, testSandbox)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-srv.router.holding // half of the output has been sent
		srv.router.ln.cut()
		close(srv.router.hold)
	}()
	if out, code := finishExec(t, pipes); out != "ta-"+testSandbox || code != 0 {
		t.Errorf("output %q, code %d after a cut in the middle", out, code)
	}
}

// Another process pauses and resumes a persistent sandbox, whose next session is
// another task. A handle from before would go on saying that it is paused.
func TestExecInAPersistentSandboxFollowsPauseAndResume(t *testing.T) {
	b, srv := newExecServer(t)
	set := func(generation int64) {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		srv.generation = generation
	}
	set(1)
	if out := runExec(t, b, "sx-box"); out != "ta-session1" {
		t.Fatalf("ran in %q", out)
	}
	set(0)
	if _, err := startExec(t, b, "sx-box"); !isSandboxPausedError(err) {
		t.Fatalf("exec in the paused sandbox: %v", err)
	}
	set(2)
	if out := runExec(t, b, "sx-box"); out != "ta-session2" {
		t.Errorf("ran in %q after the resume", out)
	}
}

func TestExecHandlesAreBounded(t *testing.T) {
	b, _ := newExecServer(t)
	for i := range maxExecHandles + 10 {
		sb, err := b.client.Sandboxes.FromID(t.Context(), fmt.Sprintf("sb-%022d", i), nil)
		if err != nil {
			t.Fatal(err)
		}
		b.execHandles.put(sb)
	}
	if n := len(b.execHandles.idle); n != maxExecHandles {
		t.Errorf("%d handles kept, want %d", n, maxExecHandles)
	}
	for id := range b.execHandles.idle {
		b.execHandles.idle[id] = idleExecHandle{sb: b.execHandles.idle[id].sb}
	}
	if b.execHandles.take("sb-none") != nil || len(b.execHandles.idle) != 0 {
		t.Errorf("%d old handles kept", len(b.execHandles.idle))
	}
}

func TestExecsFromManySandboxesAtOnce(t *testing.T) {
	b, srv := newExecServer(t)
	const sandboxes, commands = 16, 10
	var wg sync.WaitGroup
	errs := make(chan error, sandboxes)
	for i := range sandboxes {
		id := fmt.Sprintf("sb-%022d", i)
		wg.Go(func() {
			for range commands {
				sb, err := b.GetSandbox(t.Context(), id)
				if err != nil {
					errs <- err
					return
				}
				pipes, err := sb.Exec(t.Context(), []string{"x"}, &modal.SandboxExecParams{})
				if err != nil {
					errs <- err
					return
				}
				out, err := io.ReadAll(pipes.Stdout)
				if _, werr := pipes.WaitContext(t.Context()); err != nil || werr != nil || string(out) != "ta-"+id {
					errs <- fmt.Errorf("%s: output %q, %w", id, out, errors.Join(err, werr))
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	wantLookups(t, srv, sandboxes, "16 sandboxes")
	if n := srv.router.ln.count(); n != sandboxes {
		t.Errorf("%d router connections, want one per sandbox", n)
	}
}

func TestExecsDoNotAccumulateGoroutines(t *testing.T) {
	b, _ := newExecServer(t)
	runExec(t, b, testSandbox)
	before := runtime.NumGoroutine()
	for range 200 {
		runExec(t, b, testSandbox)
	}
	deadline := time.Now().Add(20 * time.Second)
	for runtime.NumGoroutine() > before+20 {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("%d goroutines after 200 commands, %d before\n%s", runtime.NumGoroutine(), before, strings.TrimSpace(string(buf[:runtime.Stack(buf, true)])))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
