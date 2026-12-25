package core

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"
	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"google.golang.org/grpc"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// fakeModalServer answers the real SDK over a loopback connection. These tests
// are about what the SDK does by itself, which fakeBackend replaces.
type fakeModalServer struct {
	pb.UnimplementedModalClientServer
	waitStart  func(context.Context) (*pb.SxSandboxSessionWaitStartResponse, error)
	pauseError string

	definition atomic.Pointer[pb.Sandbox]
	resumed    atomic.Int32
	terminated atomic.Pointer[string]
}

func (s *fakeModalServer) AuthTokenGet(context.Context, *pb.AuthTokenGetRequest) (*pb.AuthTokenGetResponse, error) {
	// Unsigned, valid until 2100.
	return pb.AuthTokenGetResponse_builder{Token: "eyJhbGciOiJub25lIn0.eyJleHAiOjQxMDI0NDQ4MDB9.x"}.Build(), nil
}

func (s *fakeModalServer) AppGetOrCreate(context.Context, *pb.AppGetOrCreateRequest) (*pb.AppGetOrCreateResponse, error) {
	return pb.AppGetOrCreateResponse_builder{AppId: "ap-test"}.Build(), nil
}

func (s *fakeModalServer) ImageFromId(_ context.Context, req *pb.ImageFromIdRequest) (*pb.ImageFromIdResponse, error) {
	return pb.ImageFromIdResponse_builder{ImageId: req.GetImageId()}.Build(), nil
}

func (s *fakeModalServer) SxSandboxCreate(_ context.Context, req *pb.SxSandboxCreateRequest) (*pb.SxSandboxCreateResponse, error) {
	s.definition.Store(req.GetDefinition())
	return pb.SxSandboxCreateResponse_builder{
		SxId:      "sx-new",
		WaitStart: pb.SxSandboxSessionWait_builder{Generation: 1}.Build(),
	}.Build(), nil
}

func (s *fakeModalServer) SxSandboxSessionWaitStart(ctx context.Context, _ *pb.SxSandboxSessionWaitStartRequest) (*pb.SxSandboxSessionWaitStartResponse, error) {
	return s.waitStart(ctx)
}

func (s *fakeModalServer) SxSandboxResume(context.Context, *pb.SxSandboxResumeRequest) (*pb.SxSandboxResumeResponse, error) {
	s.resumed.Add(1)
	return nil, errors.New("resumed")
}

func (s *fakeModalServer) SxSandboxPause(context.Context, *pb.SxSandboxPauseRequest) (*pb.SxSandboxPauseResponse, error) {
	return pb.SxSandboxPauseResponse_builder{WaitStop: pb.SxSandboxSessionWait_builder{Generation: 1}.Build()}.Build(), nil
}

func (s *fakeModalServer) SxSandboxSessionWaitStop(context.Context, *pb.SxSandboxSessionWaitStopRequest) (*pb.SxSandboxSessionWaitStopResponse, error) {
	return pb.SxSandboxSessionWaitStopResponse_builder{
		Stopped: pb.SxSandboxSessionStopped_builder{Generation: 1, Error: &s.pauseError}.Build(),
	}.Build(), nil
}

func (s *fakeModalServer) SxSandboxTerminate(_ context.Context, req *pb.SxSandboxTerminateRequest) (*pb.SxSandboxTerminateResponse, error) {
	id := req.GetSxId()
	s.terminated.Store(&id)
	return pb.SxSandboxTerminateResponse_builder{}.Build(), nil
}

func newSDKTestBackend(t *testing.T, srv pb.ModalClientServer) *modalSDKBackend {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	pb.RegisterModalClientServer(gs, srv)
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)

	t.Setenv("MODAL_CONFIG_PATH", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("MODAL_SERVER_URL", "http://"+ln.Addr().String())
	client, err := newSDKClient(modal.ClientParams{TokenID: "ak-test", TokenSecret: "as-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return &modalSDKBackend{client: client}
}

// With the SDK's default, each of these calls resumes the sandbox.
func TestPausedSandboxIsOnlyWokenByResume(t *testing.T) {
	t.Setenv("MODAL_SANDBOX_EXPLICIT_RESUME", "0") // the user's choice must not matter
	srv := &fakeModalServer{waitStart: func(context.Context) (*pb.SxSandboxSessionWaitStartResponse, error) {
		return pb.SxSandboxSessionWaitStartResponse_builder{
			Stopped: pb.SxSandboxSessionStopped_builder{Generation: 1}.Build(),
		}.Build(), nil
	}}
	b := newSDKTestBackend(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for name, call := range map[string]func(sandboxHandle) error{
		"WaitUntilReady": func(sb sandboxHandle) error { return sb.WaitUntilReady(ctx, 10*time.Second) },
		"Exec": func(sb sandboxHandle) error {
			_, err := sb.Exec(ctx, []string{"true"}, &modal.SandboxExecParams{})
			return err
		},
		"SnapshotFilesystem": func(sb sandboxHandle) error {
			_, err := sb.SnapshotFilesystem(ctx, time.Hour)
			return err
		},
	} {
		sb, err := b.GetSandbox(ctx, "sx-paused")
		if err != nil {
			t.Fatal(err)
		}
		if err := call(sb); !isSandboxPausedError(err) {
			t.Errorf("%s on a paused sandbox: %v, want SandboxPaused", name, err)
		}
	}
	if n := srv.resumed.Load(); n != 0 {
		t.Errorf("the SDK resumed the sandbox %d times by itself", n)
	}
}

// Modal has the sandbox before the SDK's Create returns a handle for it.
func TestCreateInterruptedWhileStartingRemovesTheSandbox(t *testing.T) {
	waiting := make(chan struct{}, 1)
	srv := &fakeModalServer{waitStart: func(ctx context.Context) (*pb.SxSandboxSessionWaitStartResponse, error) {
		waiting <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	b := newSDKTestBackend(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		<-waiting
		cancel()
	}()

	_, err := b.CreateSandbox(ctx, sandboxCreateRequest{
		AppName: "modalbox",
		Image:   imageSpec{ImageID: "im-test"},
		Params: &modal.SandboxCreateParams{
			ExperimentalPersistent: true,
			ExperimentalOptions: map[string]any{
				"persistent_sandbox_session_idle_timeout": 1800,
				"persistent_sandbox_session_timeout":      7200,
			},
		},
	})
	if err == nil {
		t.Fatal("interrupted create succeeded")
	}
	if id := srv.terminated.Load(); id == nil || *id != "sx-new" {
		t.Errorf("sandbox sx-new was not terminated (create error: %v)", err)
	}
	if def := srv.definition.Load(); def.GetIdleTimeoutSecs() != 1800 || def.GetTimeoutSecs() != 7200 {
		t.Errorf("definition has idle=%d session=%d, want 1800 and 7200", def.GetIdleTimeoutSecs(), def.GetTimeoutSecs())
	}
}

func TestPauseReportsStateThatWasNotSaved(t *testing.T) {
	srv := &fakeModalServer{pauseError: "disk snapshot failed"}
	sb, err := newSDKTestBackend(t, srv).GetSandbox(context.Background(), "sx-box")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sb.ExperimentalPause(ctx); err == nil || !strings.Contains(err.Error(), srv.pauseError) {
		t.Fatalf("pause error = %v, want %q", err, srv.pauseError)
	}
}

func TestWakeOfTerminatedPersistentBoxSaysItIsGone(t *testing.T) {
	fb := newFakeBackend()
	fb.sandboxes["sx-gone"] = &fakeSandbox{id: "sx-gone", persistent: true, waitReadyErr: modal.SandboxTerminatedError{Exception: "Persistent Sandbox sx-gone has been terminated."}}
	client, st := newStoreClient(t, fb)
	box := &types.Box{Name: "api", SandboxID: "sx-gone", Profile: types.ProfileDev, Status: types.StatusRunning}
	if err := st.CreateBox(context.Background(), box); err != nil {
		t.Fatal(err)
	}
	_, err := client.EnsureRunning(context.Background(), box)
	if !errors.Is(err, types.ErrSandboxStopped) {
		t.Fatalf("EnsureRunning error = %v, want ErrSandboxStopped", err)
	}
}
