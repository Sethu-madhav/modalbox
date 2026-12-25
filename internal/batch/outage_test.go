package batch

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"google.golang.org/grpc"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// outageModal is a control plane and a command router on this machine for the
// real SDK. An upload in it waits for its EOF, as tar does.
type outageModal struct {
	pb.UnimplementedModalClientServer
	routerURL string
	stopped   chan struct{} // the end of the test
	uploading func()        // called for the second write of an upload
	mute      bool          // later writes get no answer, on a connection that works

	mu         sync.Mutex
	writes     int
	uploads    map[string]chan struct{} // exec ID to its EOF
	prepares   map[string]bool          // exec IDs that are asked for gzip
	terminated chan struct{}
}

type outageRouter struct {
	pb.UnimplementedTaskCommandRouterServer
	*outageModal
}

func (m *outageModal) AuthTokenGet(context.Context, *pb.AuthTokenGetRequest) (*pb.AuthTokenGetResponse, error) {
	return pb.AuthTokenGetResponse_builder{Token: "eyJhbGciOiJub25lIn0.eyJleHAiOjQxMDI0NDQ4MDB9.x"}.Build(), nil
}

func (m *outageModal) AppGetOrCreate(context.Context, *pb.AppGetOrCreateRequest) (*pb.AppGetOrCreateResponse, error) {
	return pb.AppGetOrCreateResponse_builder{AppId: "ap-test"}.Build(), nil
}

func (m *outageModal) ImageFromId(_ context.Context, r *pb.ImageFromIdRequest) (*pb.ImageFromIdResponse, error) {
	return pb.ImageFromIdResponse_builder{ImageId: r.GetImageId()}.Build(), nil
}

func (m *outageModal) SecretGetOrCreate(context.Context, *pb.SecretGetOrCreateRequest) (*pb.SecretGetOrCreateResponse, error) {
	return pb.SecretGetOrCreateResponse_builder{SecretId: "st-test"}.Build(), nil
}

func (m *outageModal) SandboxCreate(context.Context, *pb.SandboxCreateRequest) (*pb.SandboxCreateResponse, error) {
	return pb.SandboxCreateResponse_builder{SandboxId: "sb-0123456789ABCDEFGHIJKL"}.Build(), nil
}

func (m *outageModal) SandboxGetTaskId(context.Context, *pb.SandboxGetTaskIdRequest) (*pb.SandboxGetTaskIdResponse, error) {
	id := "ta-test"
	return pb.SandboxGetTaskIdResponse_builder{TaskId: &id}.Build(), nil
}

func (m *outageModal) SandboxTerminate(context.Context, *pb.SandboxTerminateRequest) (*pb.SandboxTerminateResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.isTerminated() {
		close(m.terminated)
	}
	return &pb.SandboxTerminateResponse{}, nil
}

func (m *outageModal) isTerminated() bool {
	select {
	case <-m.terminated:
		return true
	default:
		return false
	}
}

func (m *outageModal) SandboxWait(context.Context, *pb.SandboxWaitRequest) (*pb.SandboxWaitResponse, error) {
	if !m.isTerminated() {
		return &pb.SandboxWaitResponse{}, nil
	}
	return pb.SandboxWaitResponse_builder{Result: pb.GenericResult_builder{Status: pb.GenericResult_GENERIC_STATUS_TERMINATED}.Build()}.Build(), nil
}

func (m *outageModal) TaskGetCommandRouterAccess(context.Context, *pb.TaskGetCommandRouterAccessRequest) (*pb.TaskGetCommandRouterAccessResponse, error) {
	return pb.TaskGetCommandRouterAccessResponse_builder{Jwt: "e30.eyJleHAiOjQxMDI0NDQ4MDB9.x", Url: m.routerURL}.Build(), nil
}

func (m outageRouter) TaskExecStart(_ context.Context, r *pb.TaskExecStartRequest) (*pb.TaskExecStartResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.Contains(r.GetCommandArgs(), "modalbox-run-input") && m.uploads[r.GetExecId()] == nil {
		m.uploads[r.GetExecId()] = make(chan struct{})
	}
	if slices.Contains(r.GetCommandArgs(), "modalbox-run-prepare") {
		m.prepares[r.GetExecId()] = true
	}
	return &pb.TaskExecStartResponse{}, nil
}

func (m outageRouter) TaskExecStdinWrite(ctx context.Context, r *pb.TaskExecStdinWriteRequest) (*pb.TaskExecStdinWriteResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	eof := m.uploads[r.GetExecId()]
	if eof == nil {
		return &pb.TaskExecStdinWriteResponse{}, nil
	}
	if m.writes++; m.writes == 2 {
		m.uploading()
	}
	if m.mute && m.writes >= 2 {
		m.mu.Unlock()
		defer m.mu.Lock()
		select {
		case <-ctx.Done():
		case <-m.stopped:
		}
		return nil, errors.New("no answer")
	}
	if r.GetEof() {
		select {
		case <-eof:
		default:
			close(eof)
		}
	}
	return &pb.TaskExecStdinWriteResponse{}, nil
}

// exited waits until the command has exited.
func (m *outageModal) exited(ctx context.Context, id string) error {
	m.mu.Lock()
	eof := m.uploads[id]
	m.mu.Unlock()
	if eof == nil {
		return nil
	}
	select {
	case <-eof:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-m.stopped:
		return errors.New("the test is over")
	}
}

func (m outageRouter) TaskExecStdioRead(r *pb.TaskExecStdioReadRequest, s grpc.ServerStreamingServer[pb.TaskExecStdioReadResponse]) error {
	m.mu.Lock()
	prepare := m.prepares[r.GetExecId()]
	m.mu.Unlock()
	if prepare && r.GetOffset() == 0 && r.GetFileDescriptor() == pb.TaskExecStdioFileDescriptor_TASK_EXEC_STDIO_FILE_DESCRIPTOR_STDERR {
		return s.Send(pb.TaskExecStdioReadResponse_builder{Data: []byte(hasGzip)}.Build())
	}
	return m.exited(s.Context(), r.GetExecId())
}

func (m outageRouter) TaskExecWait(ctx context.Context, r *pb.TaskExecWaitRequest) (*pb.TaskExecWaitResponse, error) {
	if err := m.exited(ctx, r.GetExecId()); err != nil {
		return nil, err
	}
	code := int32(0)
	return pb.TaskExecWaitResponse_builder{Code: &code}.Build(), nil
}

// link is the network between the SDK and a server.
type link struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	conns []net.Conn
	down  bool          // connections break, new ones are closed at once
	held  chan struct{} // if set, nothing gets through until it is closed
}

func newLink(t *testing.T, target string) *link {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &link{ln: ln, target: target}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go l.serve(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		l.cut()
		l.silence(false)
	})
	return l
}

func (l *link) serve(c net.Conn) {
	defer c.Close()
	s, err := net.Dial("tcp", l.target)
	if err != nil {
		return
	}
	defer s.Close()
	l.mu.Lock()
	down := l.down
	l.conns = append(l.conns, c, s)
	l.mu.Unlock()
	if down {
		return
	}
	go func() {
		defer c.Close()
		l.pass(c, s)
	}()
	l.pass(s, c)
}

func (l *link) pass(to io.Writer, from io.Reader) {
	buf := make([]byte, 64*1024)
	for {
		n, err := from.Read(buf)
		if err != nil {
			return
		}
		l.mu.Lock()
		held := l.held
		l.mu.Unlock()
		if held != nil {
			<-held
		}
		if _, err := to.Write(buf[:n]); err != nil {
			return
		}
	}
}

func (l *link) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = true
	for _, c := range l.conns {
		_ = c.Close()
	}
}

func (l *link) restore() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = false
}

func (l *link) silence(on bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held != nil {
		close(l.held)
		l.held = nil
	}
	if on {
		l.held = make(chan struct{})
	}
}

func serveGRPC(t *testing.T, register func(*grpc.Server)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	register(s)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)
	return ln.Addr().String()
}

// The network goes away in the middle of `run --input`, with the real SDK in
// between. It takes about a minute, because the SDK's own limits do, so it runs
// only on request (make test-outage).
func TestRunInputDuringAnOutage(t *testing.T) {
	if os.Getenv("MODALBOX_TEST_OUTAGE") == "" {
		t.Skip("set MODALBOX_TEST_OUTAGE=1 to run it")
	}
	const outage = 40 * time.Second
	t.Setenv("MODALBOX_DIR", t.TempDir())
	t.Setenv("MODAL_CONFIG_PATH", filepath.Join(t.TempDir(), "absent.toml"))
	input := filepath.Join(t.TempDir(), "input.bin")
	data := make([]byte, 8<<20)
	_, _ = rand.Read(data)
	if err := os.WriteFile(input, data, 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		mute  bool
		start func(control, router *link)
		want  string // in the error; "" if the run succeeds
		limit time.Duration
	}{
		{name: "router connection refused", want: "send input", limit: 50 * time.Second, start: func(_, router *link) {
			router.cut()
			time.AfterFunc(outage, router.restore)
		}},
		{name: "everything refused", want: "send input", limit: 80 * time.Second, start: func(control, router *link) {
			control.cut()
			router.cut()
			time.AfterFunc(outage, func() { control.restore(); router.restore() })
		}},
		{name: "connection silent for a while", limit: 80 * time.Second, start: func(_, router *link) {
			router.silence(true)
			time.AfterFunc(outage, func() { router.silence(false) })
		}},
		{name: "connection silent for good", want: "send input", limit: 80 * time.Second, start: func(_, router *link) {
			router.silence(true)
		}},
		{name: "no answer on a good connection", mute: true, want: "accepted no input", limit: 80 * time.Second, start: func(_, _ *link) {}},
	}
	var wg sync.WaitGroup
	for _, tc := range cases {
		m := &outageModal{mute: tc.mute, stopped: make(chan struct{}), uploads: map[string]chan struct{}{}, prepares: map[string]bool{}, terminated: make(chan struct{})}
		router := newLink(t, serveGRPC(t, func(s *grpc.Server) { pb.RegisterTaskCommandRouterServer(s, outageRouter{outageModal: m}) }))
		control := newLink(t, serveGRPC(t, func(s *grpc.Server) { pb.RegisterModalClientServer(s, m) }))
		t.Cleanup(func() { close(m.stopped) })
		m.routerURL = "https://" + router.ln.Addr().String()
		var started time.Time
		m.uploading = func() {
			started = time.Now()
			tc.start(control, router)
		}

		st := forkStore(t)
		lc, err := core.NewModalClient(&types.Config{}, core.WithCredentials(&core.Credentials{TokenID: "ak-test", TokenSecret: "as-test"}), core.WithStore(st), core.WithLockDir(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lc.Close)
		t.Setenv("MODAL_SERVER_URL", "http://"+control.ln.Addr().String())
		if err := lc.CheckAuth(t.Context()); err != nil { // connects, to this server
			t.Fatal(err)
		}

		wg.Go(func() {
			var log strings.Builder
			res, err := Run(t.Context(), Deps{Store: st, Lifecycle: lc, ErrOut: &log}, Options{
				Count: 1, Parallel: 1, Command: []string{"true"}, After: fanout.AfterRm,
				Inputs: []string{input}, GPU: "T4", Image: "im-0123456789ABCDEFGHIJKL",
			})
			took := time.Since(started)
			t.Logf("%s: over %s after the start of the outage: %v\n%s", tc.name, took.Round(100*time.Millisecond), err, log.String())
			if took > tc.limit {
				t.Errorf("%s: took %s, want at most %s", tc.name, took, tc.limit)
			}
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
			}
			if !m.isTerminated() || res == nil || res.Sandboxes[0].Status != fanout.StateRemoved {
				t.Errorf("%s: the sandbox was not removed", tc.name)
			}
		})
	}
	wg.Wait()
}
