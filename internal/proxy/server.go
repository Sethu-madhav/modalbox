package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/stream"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	defaultWakeTimeout   = 60 * time.Second
	defaultServerVersion = "0.1.0"
	sshTeardownTimeout   = 5 * time.Second
)

// errSSHTeardown is the reason exec stdin is aborted when a hub SSH session
// is torn down.
var errSSHTeardown = errors.New("hub ssh: session ended")

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

// ServerConfig configures the modalbox hub control API and SSH WebSocket bridge server.
type ServerConfig struct {
	Addr        string
	HubToken    string
	Version     string
	WakeTimeout time.Duration // default 60s
	Store       types.Store
	Lifecycle   types.LifecycleClient
}

// Server serves the hub control REST API and SSH WebSocket bridge.
type Server struct {
	addr        string
	hubToken    string
	version     string
	wakeTimeout time.Duration
	store       types.Store
	lifecycle   types.LifecycleClient
	// authLimiter throttles failed hub-token attempts from remote clients.
	authLimiter *authLimiter
	pauses      pauseTracker
}

// NewServer constructs a new hub API and SSH WebSocket bridge server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: store is required", types.ErrInvalidConfig)
	}

	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		addr = types.DefaultProxyAddr
	}

	wakeTimeout := cfg.WakeTimeout
	if wakeTimeout <= 0 {
		wakeTimeout = defaultWakeTimeout
	}

	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = defaultServerVersion
	}

	return &Server{
		addr:        addr,
		hubToken:    strings.TrimSpace(cfg.HubToken),
		version:     version,
		wakeTimeout: wakeTimeout,
		store:       cfg.Store,
		lifecycle:   cfg.Lifecycle,
		authLimiter: newAuthLimiter(authFailureLimit, authFailureWindow, authLimiterMaxEntries, time.Now),
	}, nil
}

// Handler returns the http.Handler serving the hub control API and SSH WebSocket bridge.
func (s *Server) Handler() http.Handler {
	return s
}

// ServeHTTP dispatches incoming requests:
//   - /api/v1/* -> Hub Control REST API and SSH WebSocket bridge
//   - everything else -> 404 Not Found
//
// Every request is classified as local or remote (see isLocalRequest). Remote
// requests must present the hub token via header credentials for everything
// except GET /api/v1/health.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1" || strings.HasPrefix(r.URL.Path, "/api/v1/") {
		s.handleHubAPI(w, r, isLocalRequest(r))
		return
	}
	writeJSONError(w, http.StatusNotFound, "not found")
}

// ListenAndServe starts the HTTP server and shuts down gracefully when ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	lc := net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.addr, err)
	}

	httpSrv := &http.Server{
		Addr:              s.addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		s.pauses.stop()
		return errors.Join(err, s.pauses.wait(types.SandboxCleanupTimeout))
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.pauses.stop()
		_ = httpSrv.Shutdown(shutdownCtx)
		err := <-errCh
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		// The caller closes the store and the Modal client next.
		return errors.Join(err, s.pauses.wait(types.SandboxCleanupTimeout))
	}
}

// --- Hub Control REST API ---

func (s *Server) handleHubAPI(w http.ResponseWriter, r *http.Request, local bool) {
	rel := strings.TrimPrefix(r.URL.Path, "/api/v1")
	rel = strings.Trim(rel, "/")
	var segs []string
	if rel != "" {
		segs = strings.Split(rel, "/")
	}

	// GET /api/v1/health is always allowed (unauthenticated or authenticated).
	if len(segs) == 1 && segs[0] == "health" {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, types.HealthResponse{
			Status:  "ok",
			Version: s.version,
		})
		return
	}

	// Auth check for all other /api/v1/* endpoints (header credentials only).
	if !s.authorizeHubRequest(w, r, local) {
		return
	}

	switch {
	case len(segs) == 1 && segs[0] == "boxes":
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.handleListBoxes(w, r)

	case len(segs) == 2 && segs[0] == "boxes":
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.handleGetBox(w, r, types.NormalizeBoxName(segs[1]))

	case len(segs) == 3 && segs[0] == "boxes" && segs[2] == "wake":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.handleWakeBox(w, r, types.NormalizeBoxName(segs[1]))

	case len(segs) == 3 && segs[0] == "boxes" && segs[2] == "pause":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.handlePauseBox(w, r, types.NormalizeBoxName(segs[1]))

	case len(segs) == 3 && segs[0] == "boxes" && segs[2] == "ssh":
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.handleBoxSSH(w, r, types.NormalizeBoxName(segs[1]))

	default:
		writeJSONError(w, http.StatusNotFound, "api endpoint not found")
	}
}

func (s *Server) handleListBoxes(w http.ResponseWriter, r *http.Request) {
	boxes, err := s.store.ListBoxes(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("list boxes: %v", err))
		return
	}
	if boxes == nil {
		boxes = []*types.Box{}
	}
	writeJSON(w, http.StatusOK, boxes)
}

func (s *Server) handleGetBox(w http.ResponseWriter, r *http.Request, name string) {
	box, err := s.store.GetBox(r.Context(), name)
	if err != nil {
		if errors.Is(err, types.ErrBoxNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("box %q not found", name))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get box: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, box)
}

func (s *Server) handleWakeBox(w http.ResponseWriter, r *http.Request, name string) {
	box, err := s.store.GetBox(r.Context(), name)
	if err != nil {
		if errors.Is(err, types.ErrBoxNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("box %q not found", name))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get box: %v", err))
		return
	}
	if s.lifecycle == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "lifecycle client not configured")
		return
	}

	updated, err := s.ensureBoxRunning(r.Context(), box, "woken via hub api")
	if err != nil {
		writeJSONError(w, wakeErrorStatus(err), fmt.Sprintf("wake box %q: %v", name, err))
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handlePauseBox(w http.ResponseWriter, r *http.Request, name string) {
	box, err := s.store.GetBox(r.Context(), name)
	if err != nil {
		if errors.Is(err, types.ErrBoxNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("box %q not found", name))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get box: %v", err))
		return
	}
	if s.lifecycle == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "lifecycle client not configured")
		return
	}

	// A client that hangs up must not end the pause halfway.
	pauseCtx, done, ok := s.pauses.start(r.Context(), box.Name)
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "the hub is shutting down")
		return
	}
	defer func() { done(err) }()

	_ = closeControlMaster(pauseCtx, box.SSHHost())

	var updated *types.Box
	if updated, err = s.lifecycle.Pause(pauseCtx, box); err == nil {
		updated, err = boxops.SavePaused(pauseCtx, s.store, s.lifecycle, box, updated)
	}
	if err != nil {
		_ = s.store.LogEvent(context.WithoutCancel(pauseCtx), box.Name, types.EventError, fmt.Sprintf("pause failed: %v", err))
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("pause box %q: %v", name, err))
		return
	}
	_ = s.store.LogEvent(context.WithoutCancel(pauseCtx), updated.Name, types.EventPaused, "paused via hub api")
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleBoxSSH(w http.ResponseWriter, r *http.Request, rawName string) {
	if !s.isAllowedOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden origin")
		return
	}

	boxName := types.NormalizeBoxName(rawName)
	if err := types.ValidateBoxName(boxName); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx := r.Context()
	box, err := s.store.GetBox(ctx, boxName)
	if err != nil {
		if errors.Is(err, types.ErrBoxNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("box %q not found", boxName))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get box: %v", err))
		return
	}
	if s.lifecycle == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "lifecycle client not configured")
		return
	}

	updated, err := s.ensureBoxRunning(ctx, box, "woken via hub ssh")
	if err != nil {
		writeJSONError(w, wakeErrorStatus(err), fmt.Sprintf("wake box %q: %v", boxName, err))
		return
	}
	box = updated
	// The next wake does not repeat the warning, so errors below include it.
	warning := ""
	if box.Warning != "" {
		w.Header().Set(ssh.WarningHeader, ssh.EncodeWarning(box.Warning))
		warning = " (warning: " + box.Warning + ")"
	}

	pipes, err := s.lifecycle.ExecStream(ctx, box, []string{"/usr/sbin/sshd", "-i", "-e"}, nil)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("start sshd on %q: %v%s", boxName, err, warning))
		return
	}
	if pipes == nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("start sshd on %q: empty stdio pipes%s", boxName, warning))
		return
	}

	// Each Write to Modal exec stdin is one awaited RPC; batch the WebSocket
	// frames that arrive while one is in flight (see stream.CoalescingWriter).
	// remoteStdin owns pipes.Stdin from here on.
	var remoteStdin stream.StdinPipe
	if pipes.Stdin != nil {
		remoteStdin = stream.WrapExecStdin(pipes.Stdin)
	}
	// finishStdin half-closes after delivering what the client sent;
	// abortStdin is for teardown and does not wait for a write in flight.
	finishStdin := func() {
		if remoteStdin != nil {
			_ = remoteStdin.Close()
		}
	}
	abortStdin := func() {
		if remoteStdin != nil {
			remoteStdin.Abort(errSSHTeardown)
		}
	}
	waitStdinClosed := func(ctx context.Context) {
		if remoteStdin == nil {
			return
		}
		select {
		case <-remoteStdin.Done():
		case <-ctx.Done():
		}
	}
	var closeStdoutOnce sync.Once
	closeStdout := func() {
		closeStdoutOnce.Do(func() {
			if pipes.Stdout != nil {
				_ = pipes.Stdout.Close()
			}
		})
	}
	var closeStderrOnce sync.Once
	closeStderr := func() {
		closeStderrOnce.Do(func() {
			if pipes.Stderr != nil {
				_ = pipes.Stderr.Close()
			}
		})
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		abortStdin()
		closeStdout()
		closeStderr()
		waitCtx, waitCancel := context.WithTimeout(context.Background(), sshTeardownTimeout)
		waitStdinClosed(waitCtx)
		_, _ = pipes.WaitContext(waitCtx)
		waitCancel()
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(-1)

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	stderrDone := make(chan struct{})
	if pipes.Stderr != nil {
		go func() {
			defer close(stderrDone)
			defer closeStderr()
			_, _ = io.Copy(io.Discard, pipes.Stderr)
		}()
	} else {
		close(stderrDone)
	}

	stdinDone := make(chan error, 1)
	go func() {
		defer finishStdin()
		bufPtr := copyBufPool.Get().(*[]byte)
		defer copyBufPool.Put(bufPtr)
		buf := *bufPtr

		for {
			msgType, reader, err := conn.Reader(streamCtx)
			if err != nil {
				stdinDone <- err
				return
			}
			if msgType != websocket.MessageBinary {
				_ = conn.Close(websocket.StatusUnsupportedData, "expected binary frame")
				stdinDone <- fmt.Errorf("unexpected websocket message type: %v", msgType)
				return
			}
			if remoteStdin == nil {
				_, _ = io.CopyBuffer(io.Discard, reader, buf)
				continue
			}
			if _, err := io.CopyBuffer(remoteStdin, reader, buf); err != nil {
				stdinDone <- err
				return
			}
		}
	}()

	stdoutDone := make(chan error, 1)
	go func() {
		defer closeStdout()
		if pipes.Stdout == nil {
			_ = conn.Close(websocket.StatusNormalClosure, "")
			stdoutDone <- nil
			return
		}
		bufPtr := copyBufPool.Get().(*[]byte)
		defer copyBufPool.Put(bufPtr)
		buf := *bufPtr

		for {
			n, readErr := pipes.Stdout.Read(buf)
			if n > 0 {
				if err := conn.Write(streamCtx, websocket.MessageBinary, buf[:n]); err != nil {
					stdoutDone <- err
					return
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					_ = conn.Close(websocket.StatusNormalClosure, "")
					stdoutDone <- nil
					return
				}
				stdoutDone <- readErr
				return
			}
		}
	}()

	var waitCtx context.Context
	var waitCancel context.CancelFunc
	ensureWaitCtx := func() context.Context {
		if waitCtx == nil {
			waitCtx, waitCancel = context.WithTimeout(context.Background(), sshTeardownTimeout)
		}
		return waitCtx
	}
	defer func() {
		if waitCancel != nil {
			waitCancel()
		}
	}()

	select {
	case err := <-stdoutDone:
		if err != nil {
			_ = conn.CloseNow()
		}
		abortStdin()
		cancelStream()
		<-stdinDone

	case <-stdinDone:
		// The client half-closed; finishStdin delivers what is buffered and
		// then closes remote stdin. Give remote sshd a bounded window to flush
		// stdout and exit on stdin EOF.
		tCtx := ensureWaitCtx()
		select {
		case <-stdoutDone:
		case <-tCtx.Done():
			cancelStream()
			_ = conn.CloseNow()
			closeStdout()
			<-stdoutDone
		case <-ctx.Done():
			cancelStream()
			_ = conn.CloseNow()
			closeStdout()
			<-stdoutDone
		}

	case <-ctx.Done():
		cancelStream()
		_ = conn.CloseNow()
		abortStdin()
		closeStdout()
		<-stdinDone
		<-stdoutDone
	}

	tCtx := ensureWaitCtx()
	abortStdin()
	closeStdout()
	closeStderr()
	select {
	case <-stderrDone:
	case <-tCtx.Done():
	}
	waitStdinClosed(tCtx)
	_, _ = pipes.WaitContext(tCtx)
}

// wakeErrorStatus is the HTTP status for an error of ensureBoxRunning.
func wakeErrorStatus(err error) int {
	if errors.Is(err, types.ErrBoxNotFound) && !errors.Is(err, types.ErrSandboxLeftRunning) {
		return http.StatusNotFound // removed meanwhile
	}
	return http.StatusBadGateway
}

func (s *Server) ensureBoxRunning(ctx context.Context, box *types.Box, detail string) (*types.Box, error) {
	if s.lifecycle == nil {
		return nil, errors.New("lifecycle client not configured")
	}
	wakeCtx, cancel := context.WithTimeout(ctx, s.wakeTimeout)
	defer cancel()

	before := *box
	updated, err := s.lifecycle.EnsureRunning(wakeCtx, box)
	if err != nil {
		_ = s.store.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("wake failed: %v", err))
		return nil, err
	}
	if updated == nil {
		updated = box
	}
	if updated.Status == "" {
		updated.Status = types.StatusRunning
	}
	updated.LastActiveAt = time.Now().UTC()
	if err := boxops.SaveWoken(ctx, s.store, s.lifecycle, before, updated); err != nil {
		if updated.Warning != "" {
			err = fmt.Errorf("%w (warning: %s)", err, updated.Warning)
		}
		return nil, fmt.Errorf("persist woken box: %w", err)
	}
	_ = s.store.LogEvent(ctx, updated.Name, types.EventWoken, detail)
	return updated, nil
}

// isAllowedOrigin defends the WebSocket SSH endpoint against Cross-Site WebSocket
// Hijacking (CSWSH) and DNS-rebinding attacks. Non-browser clients (such as
// modalbox ssh-proxy) omit Origin and are always allowed.
func (s *Server) isAllowedOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	originHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if originHost == "" {
		return false
	}

	if originHost == "localhost" || originHost == "127.0.0.1" || originHost == "::1" {
		return true
	}
	if len(originHost) > len(".localhost") && strings.HasSuffix(originHost, ".localhost") {
		return true
	}

	// Allow same-host *.ts.net origins (at least 3 non-empty labels, e.g.
	// <host>.<tailnet>.ts.net) without permitting arbitrary DNS-rebound domains.
	reqHost := stripPort(r.Host)
	if reqHost != "" && originHost == reqHost && isTailscaleNetHost(originHost) {
		return true
	}
	return false
}

func isTailscaleNetHost(host string) bool {
	if !strings.HasSuffix(host, ".ts.net") {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 3 {
		return false
	}
	for _, lbl := range labels {
		if lbl == "" {
			return false
		}
	}
	return true
}

func stripPort(raw string) string {
	return normalizeHost(raw)
}

func normalizeHost(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else {
		h = strings.TrimPrefix(h, "[")
		h = strings.TrimSuffix(h, "]")
	}
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, types.APIError{Error: msg})
}
