package core

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"
	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"google.golang.org/grpc"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// connectServerFake is a Modal server on which every box is paused.
type connectServerFake struct {
	fakeModalServer
	authCalls atomic.Int32
}

func (s *connectServerFake) AuthTokenGet(ctx context.Context, req *pb.AuthTokenGetRequest) (*pb.AuthTokenGetResponse, error) {
	s.authCalls.Add(1)
	return s.fakeModalServer.AuthTokenGet(ctx, req)
}

// countingListener counts connections, and those that are still open.
type countingListener struct {
	net.Listener
	accepted, open atomic.Int32
}

type countedConn struct {
	net.Conn
	closed func()
}

func (c *countedConn) Close() error { c.closed(); return c.Conn.Close() }

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.accepted.Add(1)
	l.open.Add(1)
	return &countedConn{c, sync.OnceFunc(func() { l.open.Add(-1) })}, nil
}

func listen(t *testing.T, addr string) *countingListener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return &countingListener{Listener: ln}
}

func serveModal(t *testing.T, ln net.Listener) *connectServerFake {
	t.Helper()
	srv := &connectServerFake{}
	srv.waitStart = func(context.Context) (*pb.SxSandboxSessionWaitStartResponse, error) {
		return pb.SxSandboxSessionWaitStartResponse_builder{
			Stopped: pb.SxSandboxSessionStopped_builder{Generation: 1}.Build(),
		}.Build(), nil
	}
	gs := grpc.NewServer()
	pb.RegisterModalClientServer(gs, srv)
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	return srv
}

// silentServer accepts connections and never answers. To gRPC that is the same
// as an address whose packets are dropped: neither connected nor failed.
func silentServer(t *testing.T) *countingListener {
	t.Helper()
	ln := listen(t, "127.0.0.1:0")
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			}()
		}
	}()
	return ln
}

func urlOf(ln net.Listener) string { return "http://" + ln.Addr().String() }

// refusedAddr is an address that nothing listens on.
func refusedAddr(t *testing.T) string {
	t.Helper()
	ln := listen(t, "127.0.0.1:0")
	_ = ln.Close()
	return ln.Addr().String()
}

func newConnectClient(t *testing.T, servers ...string) *ModalClient {
	t.Helper()
	t.Setenv("MODAL_CONFIG_PATH", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("MODAL_SERVER_URL", strings.Join(servers, ","))
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(name, "")
	}
	c, err := NewModalClient(nil, WithCredentials(&Credentials{TokenID: "ak-test", TokenSecret: "as-test"}), WithDisableFileLock())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func changeLimits(t *testing.T, p patience, change func(*connectLimits)) {
	old := limitsFor[p]
	limits := old
	change(&limits)
	limitsFor[p] = limits
	t.Cleanup(func() { limitsFor[p] = old })
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

func (c *ModalClient) attempts() (waiting int) {
	c.backendMu.Lock()
	defer c.backendMu.Unlock()
	for _, a := range c.connecting {
		waiting += a.waiting
	}
	return waiting
}

var connectBox = &types.Box{Name: "b", SandboxID: "sx-box", Profile: types.ProfileDev, Status: types.StatusRunning}

// The test context ends before the 60 s of the SDK, so waiting for those fails.
func TestReadersFailWhenEveryServerHasFailed(t *testing.T) {
	changeLimits(t, brief, func(l *connectLimits) { l.total = time.Hour })
	for name, tc := range map[string]struct {
		servers []string
		want    string
	}{
		"refused":      {[]string{"http://" + refusedAddr(t), "http://" + refusedAddr(t)}, "refused"},
		"one server":   {[]string{"http://" + refusedAddr(t)}, "refused"},
		"no such host": {[]string{"http://a.invalid:443", "http://b.invalid:443"}, "host name"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newConnectClient(t, tc.servers...)
			ctx := testContext(t)
			_, err := c.RefreshStatus(ctx, connectBox)
			if !errors.Is(err, types.ErrModalUnreachable) {
				t.Fatalf("RefreshStatus error = %v, want ErrModalUnreachable", err)
			}
			for _, s := range tc.servers {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not name %s", err, s)
				}
			}
			// Windows words a refused connection differently.
			if tc.want != "refused" && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not give the reason (%s)", err, tc.want)
			}
			if err := c.CheckAuth(ctx); !errors.Is(err, types.ErrModalUnreachable) {
				t.Errorf("CheckAuth error = %v", err)
			}
		})
	}
}

func TestReadersFailWhenNoServerAnswers(t *testing.T) {
	changeLimits(t, brief, func(l *connectLimits) { l.total, l.headStart = 200*time.Millisecond, time.Millisecond })
	first, second := silentServer(t), silentServer(t)
	c := newConnectClient(t, urlOf(first), urlOf(second))

	// All wait for the same attempt.
	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = c.RefreshStatus(testContext(t), connectBox)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if !errors.Is(err, types.ErrModalUnreachable) || !strings.Contains(err.Error(), "no answer") {
			t.Errorf("error = %v", err)
		}
	}
	eventually(t, "the connections are closed", func() bool { return first.open.Load() == 0 && second.open.Load() == 0 })
}

func TestConcurrentCallersShareOneConnection(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	c := newConnectClient(t, urlOf(ln), "http://"+refusedAddr(t))
	var wg sync.WaitGroup
	backends := make([]sandboxBackend, 20)
	for i := range backends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if backends[i], err = c.ensureBackend(testContext(t)); err != nil {
				t.Error(err)
			}
		}()
	}
	eventually(t, "all wait", func() bool { return c.attempts() == len(backends) })
	serveModal(t, ln)
	wg.Wait()
	for _, b := range backends {
		if b != backends[0] {
			t.Fatal("callers got different backends")
		}
	}
	if n := ln.accepted.Load(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

// As when a run starts its sandboxes.
func TestConcurrentCreatesShareOneFailure(t *testing.T) {
	changeLimits(t, patient, func(l *connectLimits) { l.total, l.headStart = 4*time.Second, time.Millisecond })
	first, second := silentServer(t), silentServer(t)
	c := newConnectClient(t, urlOf(first), urlOf(second))
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() {
			_, err := c.Create(testContext(t), types.CreateOpts{Name: "n"})
			errs <- err
		}()
	}
	eventually(t, "all wait", func() bool { return c.attempts() == cap(errs) })
	for range cap(errs) {
		if err := <-errs; !errors.Is(err, types.ErrModalUnreachable) {
			t.Errorf("Create error = %v", err)
		}
	}
	if a, b := first.accepted.Load(), second.accepted.Load(); a != 1 || b != 1 {
		t.Errorf("%d and %d connections, want one attempt", a, b)
	}
}

func TestSecondServerIsUsedWhenTheFirstIsDead(t *testing.T) {
	changeLimits(t, brief, func(l *connectLimits) { l.total = time.Hour })
	for name, first := range map[string]string{
		"refused":  "http://" + refusedAddr(t),
		"silent":   urlOf(silentServer(t)), // takes the 3 s head start
		"unusable": "ftp://127.0.0.1:1",
		"empty":    "",
	} {
		t.Run(name, func(t *testing.T) {
			ln := listen(t, "127.0.0.1:0")
			serveModal(t, ln)
			for _, call := range []func(*ModalClient) error{
				func(c *ModalClient) error { return c.CheckAuth(testContext(t)) },
				func(c *ModalClient) error { _, err := c.ensureBackend(testContext(t)); return err },
			} {
				if err := call(newConnectClient(t, first, " "+urlOf(ln))); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// delayed forwards to server and holds back every chunk for the given time, as a
// long round trip does.
func delayed(t *testing.T, server net.Listener, oneWay time.Duration) net.Listener {
	t.Helper()
	ln := listen(t, "127.0.0.1:0")
	forward := func(dst, src net.Conn) {
		defer dst.Close()
		buf := make([]byte, 64<<10)
		for {
			n, err := src.Read(buf)
			time.Sleep(oneWay)
			if n > 0 {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				out, err := net.Dial("tcp", server.Addr().String())
				if err != nil {
					_ = in.Close()
					return
				}
				go forward(out, in)
				forward(in, out)
			}()
		}
	}()
	return ln
}

// This uses the real time limits: 3 s until the second server is tried, and
// 300 ms for each round trip.
func TestSlowNetworkStillConnects(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	serveModal(t, ln)
	c := newConnectClient(t, urlOf(silentServer(t)), urlOf(delayed(t, ln, 150*time.Millisecond)))
	if err := c.CheckAuth(testContext(t)); err != nil {
		t.Fatal(err)
	}
}

// Whoever creates or ends sandboxes keeps trying, and finds a network that is
// back without waiting for gRPC's next attempt.
func TestPatientCallerOutlastsFailures(t *testing.T) {
	changeLimits(t, patient, func(l *connectLimits) { l.redial = 50 * time.Millisecond })
	addr := refusedAddr(t)
	c := newConnectClient(t, "http://"+addr, "http://"+refusedAddr(t))
	done := make(chan error, 1)
	go func() {
		_, err := c.ensureBackend(testContext(t))
		done <- err
	}()
	eventually(t, "the caller waits", func() bool { return c.attempts() == 1 })
	// A reader gives up meanwhile, and does not end the other's attempt.
	if _, err := c.RefreshStatus(testContext(t), connectBox); !errors.Is(err, types.ErrModalUnreachable) {
		t.Fatalf("RefreshStatus error = %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("patient caller gave up: %v", err)
	default:
	}
	serveModal(t, listen(t, addr))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNetworkBackBetweenTwoCalls(t *testing.T) {
	t.Setenv("MODAL_SANDBOX_EXPLICIT_RESUME", "0")
	addr := refusedAddr(t)
	c := newConnectClient(t, "http://"+addr, "http://"+refusedAddr(t))
	ctx := testContext(t)
	if _, err := c.RefreshStatus(ctx, connectBox); !errors.Is(err, types.ErrModalUnreachable) {
		t.Fatalf("RefreshStatus error = %v", err)
	}
	gone, cancel := context.WithCancel(ctx)
	go func() {
		eventually(t, "the caller waits", func() bool { return c.attempts() == 1 })
		cancel()
	}()
	if _, err := c.ensureBackend(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ensureBackend error = %v", err)
	}
	sdkEnvMu.Lock() // the cancelled attempt may still be constructing a client
	if got := os.Getenv("MODAL_SANDBOX_EXPLICIT_RESUME"); got != "0" {
		t.Errorf("MODAL_SANDBOX_EXPLICIT_RESUME = %q after two failures", got)
	}
	if got := os.Getenv("MODAL_SERVER_URL"); !strings.Contains(got, ",") {
		t.Errorf("MODAL_SERVER_URL = %q after two failures", got)
	}
	sdkEnvMu.Unlock()

	srv := serveModal(t, listen(t, addr))
	if err := c.CheckAuth(ctx); err != nil {
		t.Fatal(err)
	}
	backend, err := c.ensureBackend(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := backend.GetSandbox(ctx, "sx-box")
	if err != nil {
		t.Fatal(err)
	}
	if err := sb.WaitUntilReady(ctx, 10*time.Second); !isSandboxPausedError(err) {
		t.Errorf("WaitUntilReady error = %v, want SandboxPaused", err)
	}
	if n := srv.resumed.Load(); n != 0 {
		t.Errorf("the new client resumed the box %d times", n)
	}
}

// Every caller that creates, changes or removes something stops with its context,
// names the sandbox if one can be left running, and leaves nothing behind.
func TestCancelWhileConnecting(t *testing.T) {
	first, second := silentServer(t), silentServer(t)
	c := newConnectClient(t, urlOf(first), urlOf(second))
	gpu := &types.Box{Name: "g", SandboxID: "sb-gpu", Profile: types.ProfileGPU, Status: types.StatusRunning}
	for name, tc := range map[string]struct {
		call  func(context.Context) error
		names string
	}{
		"create":       {func(ctx context.Context) error { _, err := c.Create(ctx, types.CreateOpts{Name: "n"}); return err }, ""},
		"wake":         {func(ctx context.Context) error { _, err := c.EnsureRunning(ctx, connectBox); return err }, ""},
		"status":       {func(ctx context.Context) error { _, err := c.RefreshStatus(ctx, connectBox); return err }, ""},
		"pause":        {func(ctx context.Context) error { _, err := c.Pause(ctx, connectBox); return err }, "sx-box"},
		"pause gpu":    {func(ctx context.Context) error { _, err := c.Pause(ctx, gpu); return err }, "sb-gpu"},
		"terminate":    {func(ctx context.Context) error { return c.Terminate(ctx, connectBox) }, "sx-box"},
		"reap":         {func(ctx context.Context) error { return c.TerminateSandbox(ctx, "sb-orphan") }, "sb-orphan"},
		"delete image": {func(ctx context.Context) error { return c.DeleteImage(ctx, "im-1") }, ""},
	} {
		ctx, cancel := context.WithCancel(testContext(t))
		done := make(chan error, 1)
		go func() { done <- tc.call(ctx) }()
		eventually(t, name+" waits", func() bool { return c.attempts() == 1 })
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), tc.names) {
			t.Errorf("%s: error = %v, want context.Canceled and %q", name, err, tc.names)
		}
		if n := c.attempts(); n != 0 {
			t.Errorf("%s: %d callers still wait", name, n)
		}
	}
	eventually(t, "the connections are closed", func() bool { return first.open.Load() == 0 && second.open.Load() == 0 })
}

func TestCancelOfOneCallerLeavesTheOthers(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	c := newConnectClient(t, urlOf(ln), "http://"+refusedAddr(t))
	ctx, cancel := context.WithCancel(testContext(t))
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := c.ensureBackend(ctx); first <- err }()
	eventually(t, "the first waits", func() bool { return c.attempts() == 1 })
	go func() { _, err := c.ensureBackend(testContext(t)); second <- err }()
	eventually(t, "both wait", func() bool { return c.attempts() == 2 })
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("first error = %v", err)
	}
	serveModal(t, ln)
	if err := <-second; err != nil {
		t.Errorf("second error = %v", err)
	}
}

func TestCloseEndsTheAttempt(t *testing.T) {
	ln := silentServer(t)
	c := newConnectClient(t, urlOf(ln), urlOf(ln))
	done := make(chan error, 1)
	go func() { _, err := c.ensureBackend(testContext(t)); done <- err }()
	eventually(t, "the server is asked", func() bool { return ln.open.Load() > 0 })
	c.Close()
	if err := <-done; err == nil {
		t.Error("connected to a silent server")
	}
	eventually(t, "the connections are closed", func() bool { return ln.open.Load() == 0 })
}

// Waiting for a connection must not cost a request, and does not hold the lock
// that every other client needs.
func TestConnectingSendsNothingAndHoldsNoLock(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	srv := serveModal(t, ln)
	if _, err := newConnectClient(t, urlOf(ln), urlOf(ln)).ensureBackend(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if n := srv.authCalls.Load(); n != 0 {
		t.Errorf("%d requests while connecting", n)
	}

	silent := silentServer(t)
	c := newConnectClient(t, urlOf(silent), urlOf(silent))
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	go func() { _, _ = c.ensureBackend(ctx) }()
	eventually(t, "the server is asked", func() bool { return silent.open.Load() > 0 })
	eventually(t, "the lock is free", func() bool {
		if !sdkEnvMu.TryLock() {
			return false
		}
		sdkEnvMu.Unlock()
		return true
	})
}

// sdkServers reads an unexported field. If this fails after an upgrade of the
// SDK, see also whether its rules for several servers have changed.
func TestSDKServers(t *testing.T) {
	config := filepath.Join(t.TempDir(), "modal.toml")
	t.Setenv("MODAL_CONFIG_PATH", config)
	t.Setenv("MODAL_SERVER_URL", "")
	t.Setenv("MODAL_PROFILE", "")
	params := modal.ClientParams{TokenID: "ak-test", TokenSecret: "as-test"}
	check := func(want ...string) {
		t.Helper()
		if got, err := sdkServers(params, nil); err != nil || !slices.Equal(got, want) {
			t.Errorf("servers = %q, %v, want %q", got, err, want)
		}
	}
	check("https://api.modal.com:443", "https://api.modal2.com:443")
	if err := os.WriteFile(config, []byte("[me]\nactive = true\nserver_url = \"https://file.example\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("https://file.example")
	t.Setenv("MODAL_SERVER_URL", "https://a.example:1 , https://b.example:2")
	check("https://a.example:1", "https://b.example:2")
}
