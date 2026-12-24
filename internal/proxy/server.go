package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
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
	defaultRetryTimeout  = 15 * time.Second
	defaultServerVersion = "0.1.0"
	maxBufferedBodyBytes = 10 << 20 // 10 MiB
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

var retryBackoffs = []time.Duration{
	150 * time.Millisecond,
	300 * time.Millisecond,
	600 * time.Millisecond,
	1000 * time.Millisecond,
	1500 * time.Millisecond,
}

var staticHopByHopHeaders = map[string]struct{}{
	http.CanonicalHeaderKey("Connection"):          {},
	http.CanonicalHeaderKey("Proxy-Connection"):    {},
	http.CanonicalHeaderKey("Keep-Alive"):          {},
	http.CanonicalHeaderKey("Proxy-Authenticate"):  {},
	http.CanonicalHeaderKey("Proxy-Authorization"): {},
	http.CanonicalHeaderKey("Te"):                  {},
	http.CanonicalHeaderKey("Trailer"):             {},
	http.CanonicalHeaderKey("Transfer-Encoding"):   {},
	http.CanonicalHeaderKey("Upgrade"):             {},
}

var staticWSRequestSkipHeaders = map[string]struct{}{
	http.CanonicalHeaderKey("Host"):                     {},
	http.CanonicalHeaderKey("Content-Length"):           {},
	http.CanonicalHeaderKey("Sec-WebSocket-Key"):        {},
	http.CanonicalHeaderKey("Sec-WebSocket-Version"):    {},
	http.CanonicalHeaderKey("Sec-WebSocket-Extensions"): {},
	http.CanonicalHeaderKey("Sec-WebSocket-Protocol"):   {},
}

// ServerConfig configures the modalbox reverse proxy and hub control API server.
type ServerConfig struct {
	Addr            string
	HubToken        string
	TailscaleDomain string
	Version         string
	WakeTimeout     time.Duration // default 60s
	RetryTimeout    time.Duration // default 15s
	Store           types.Store
	Lifecycle       types.LifecycleClient
	HTTPClient      *http.Client // optional custom transport for tests
}

// Server is the single-port HTTP + WebSocket reverse proxy and hub control API.
type Server struct {
	addr     string
	hubToken string
	// sessionCookieValue is the expected modalbox_session cookie value derived
	// from hubToken; empty when no hub token is configured.
	sessionCookieValue string
	tailscaleDomain    string
	version            string
	wakeTimeout        time.Duration
	retryTimeout       time.Duration
	store              types.Store
	lifecycle          types.LifecycleClient
	httpClient         *http.Client
	// authLimiter throttles failed hub-token attempts from remote clients
	// across the login form, header credentials and the session cookie.
	authLimiter *authLimiter
	pauses      pauseTracker
}

// NewServer constructs a new reverse proxy and hub API server.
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

	retryTimeout := cfg.RetryTimeout
	if retryTimeout <= 0 {
		retryTimeout = defaultRetryTimeout
	}

	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = defaultServerVersion
	}

	httpClient := buildProxyHTTPClient(cfg.HTTPClient)

	hubToken := strings.TrimSpace(cfg.HubToken)

	return &Server{
		addr:               addr,
		hubToken:           hubToken,
		sessionCookieValue: sessionCookieValueFor(hubToken),
		tailscaleDomain:    normalizeDomain(cfg.TailscaleDomain),
		version:            version,
		wakeTimeout:        wakeTimeout,
		retryTimeout:       retryTimeout,
		store:              cfg.Store,
		lifecycle:          cfg.Lifecycle,
		httpClient:         httpClient,
		authLimiter:        newAuthLimiter(authFailureLimit, authFailureWindow, authLimiterMaxEntries, time.Now),
	}, nil
}

func buildProxyHTTPClient(custom *http.Client) *http.Client {
	noRedirect := func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if custom != nil {
		cloned := *custom
		cloned.CheckRedirect = noRedirect
		return &cloned
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ResponseHeaderTimeout = 0 // allow SSE / long-polling streams
	return &http.Client{
		Transport:     transport,
		CheckRedirect: noRedirect,
	}
}

// Handler returns the http.Handler serving both the hub control API and the reverse proxy.
func (s *Server) Handler() http.Handler {
	return s
}

// ServeHTTP dispatches incoming requests according to routing priority:
//  0. /__modalbox/login -> browser login page (reserved, never forwarded to a box)
//  1. /api/v1/* -> Hub Control REST API
//  2. /m/<box>[:<port>][/*] -> Path prefix fallback proxy
//  3. Host-header routing -> <box>[-<port>].<tailscale_domain>, <box>[-<port>].localhost, <box>[-<port>].<tailnet>.ts.net
//
// Every request is classified as local or remote (see isLocalRequest). Remote
// requests must present the hub token (header, or session cookie on box routes)
// for everything except GET /api/v1/health.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == LoginPath {
		s.handleLogin(w, r)
		return
	}

	local := isLocalRequest(r)

	if r.URL.Path == "/api/v1" || strings.HasPrefix(r.URL.Path, "/api/v1/") {
		s.handleHubAPI(w, r, local)
		return
	}

	boxName, port, strippedPath, ok := ResolveBoxPortFromRequest(r, s.tailscaleDomain)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "no box route matched request")
		return
	}

	if !s.authorizeBoxRequest(w, r, local) {
		return
	}

	s.handleBoxProxy(w, r, boxName, port, strippedPath)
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

// BoxProxyURL returns the user-facing proxy URL for boxName based on cfg.
// Returns https://<box>.<tailscale_domain> when TailscaleDomain is set,
// otherwise http://<box>.localhost:<port> (extracting port from ProxyAddr, defaulting to 4321).
func BoxProxyURL(boxName string, cfg *types.Config) string {
	name := strings.TrimSpace(boxName)
	if cfg != nil {
		if domain := normalizeDomain(cfg.TailscaleDomain); domain != "" {
			return fmt.Sprintf("https://%s.%s", name, domain)
		}
	}

	port := "4321"
	if cfg != nil && strings.TrimSpace(cfg.ProxyAddr) != "" {
		if _, p, err := net.SplitHostPort(strings.TrimSpace(cfg.ProxyAddr)); err == nil && p != "" {
			port = p
		}
	}
	return fmt.Sprintf("http://%s.localhost:%s", name, port)
}

// MainProxyURL is BoxProxyURL if box has a primary port for it to go to, and ""
// otherwise. Only boxes from older versions have one.
func MainProxyURL(box *types.Box, cfg *types.Config) string {
	if box.EncryptedPort <= 0 && box.TunnelURL == "" {
		return ""
	}
	return BoxProxyURL(box.Name, cfg)
}

// BoxPortProxyURL returns the user-facing proxy URL for a specific encrypted port on boxName.
// When port <= 0, it delegates to BoxProxyURL.
// Otherwise it returns https://<box>-<port>.<tailscale_domain> when TailscaleDomain is configured,
// or http://<box>-<port>.localhost:<proxyPort>.
func BoxPortProxyURL(boxName string, port int, cfg *types.Config) string {
	if port <= 0 {
		return BoxProxyURL(boxName, cfg)
	}
	name := strings.TrimSpace(boxName)
	return BoxProxyURL(fmt.Sprintf("%s-%d", name, port), cfg)
}

// ResolveBoxFromRequest determines the target box name and forwarded path from an HTTP request.
// Priority:
//  1. Path prefix fallback: /m/<box> or /m/<box>/* (strips /m/<box>, preserving / if empty)
//  2. Host-header routing:
//     - <box>.<tailscale_domain> (with optional :port)
//     - <box>.localhost (with optional :port)
//     - <box>.<tailnet>.ts.net (when tailscaleDomain is empty and host has >= 4 labels ending in .ts.net)
func ResolveBoxFromRequest(r *http.Request, tailscaleDomain string) (boxName string, strippedPath string, ok bool) {
	box, port, stripped, ok := ResolveBoxPortFromRequest(r, tailscaleDomain)
	if !ok || port != 0 {
		return "", "", false
	}
	return box, stripped, true
}

// ResolveBoxPortFromRequest determines the target box name, optional explicit port,
// and forwarded path from an HTTP request.
// Priority:
//  1. Path prefix fallback: /m/<box>[:<port>] or /m/<box>[:<port>]/* (extracts port 1..65535 when present)
//  2. Host-header routing: returns the matched subdomain label with port=0, leaving
//     -<port> disambiguation to handleBoxProxy so hyphenated box names (e.g. app-2026) match first.
func ResolveBoxPortFromRequest(r *http.Request, tailscaleDomain string) (boxName string, port int, strippedPath string, ok bool) {
	if r == nil || r.URL == nil {
		return "", 0, "", false
	}

	// 1. Path prefix fallback: /m/<box>[:<port>] or /m/<box>[:<port>]/*
	if strings.HasPrefix(r.URL.Path, "/m/") {
		rest := strings.TrimPrefix(r.URL.Path, "/m/")
		var candidate, stripped string
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			candidate = rest[:idx]
			stripped = rest[idx:]
		} else {
			candidate = rest
			stripped = "/"
		}
		candidate = strings.ToLower(strings.TrimSpace(candidate))
		parsedPort := 0
		if colonIdx := strings.IndexByte(candidate, ':'); colonIdx >= 0 {
			portStr := candidate[colonIdx+1:]
			candidate = candidate[:colonIdx]
			p, valid := parseValidPort(portStr)
			if !valid {
				return "", 0, "", false
			}
			parsedPort = p
		}
		if candidate != "" && types.ValidateBoxName(candidate) == nil {
			if stripped == "" {
				stripped = "/"
			}
			return candidate, parsedPort, stripped, true
		}
		return "", 0, "", false
	}

	// 2. Host-header routing
	rawHost := r.Host
	if rawHost == "" {
		rawHost = r.URL.Host
	}
	host := normalizeHost(rawHost)
	if host == "" {
		return "", 0, "", false
	}

	path := r.URL.Path
	if path == "" {
		path = "/"
	}

	td := normalizeDomain(tailscaleDomain)
	if td != "" {
		suffix := "." + td
		if strings.HasSuffix(host, suffix) {
			sub := strings.TrimSuffix(host, suffix)
			if sub != "" && !strings.Contains(sub, ".") && types.ValidateBoxName(sub) == nil {
				return sub, 0, path, true
			}
		}
	}

	if strings.HasSuffix(host, ".localhost") {
		sub := strings.TrimSuffix(host, ".localhost")
		if sub != "" && !strings.Contains(sub, ".") && types.ValidateBoxName(sub) == nil {
			return sub, 0, path, true
		}
	}

	if td == "" && strings.HasSuffix(host, ".ts.net") {
		labels := strings.Split(host, ".")
		if len(labels) >= 4 {
			candidate := labels[0]
			if candidate != "" && types.ValidateBoxName(candidate) == nil {
				return candidate, 0, path, true
			}
		}
	}

	return "", 0, "", false
}

func parseValidPort(s string) (int, bool) {
	if s == "" || len(s) > 5 || s[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

// primaryPortForBox returns the port that <box>.localhost goes to and that gets
// the box's token, or 0. Only boxes created by versions that ran an auth proxy
// on port 3773 have one.
func primaryPortForBox(box *types.Box) int {
	if box != nil && box.EncryptedPort > 0 {
		return box.EncryptedPort
	}
	return 0
}

func isPrimaryPort(box *types.Box, targetPort int) bool {
	if primary := primaryPortForBox(box); primary > 0 {
		return targetPort <= 0 || targetPort == primary
	}
	return targetPort <= 0 && box != nil && strings.TrimSpace(box.TunnelURL) != ""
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

// isAllowedOrigin defends WebSocket endpoints against Cross-Site WebSocket
// Hijacking (CSWSH) and DNS-rebinding attacks.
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
	if s.tailscaleDomain != "" {
		if originHost == s.tailscaleDomain || (len(originHost) > len(s.tailscaleDomain)+1 && strings.HasSuffix(originHost, "."+s.tailscaleDomain)) {
			return true
		}
		return false
	}

	// When tailscaleDomain is not explicitly configured, allow same-host *.ts.net
	// origins (at least 3 non-empty labels, e.g. <host>.<tailnet>.ts.net or
	// <box>.<tailnet>.ts.net) without permitting arbitrary DNS-rebound domains.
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

// --- Reverse Proxy (HTTP + WebSocket) ---

func (s *Server) handleBoxProxy(w http.ResponseWriter, r *http.Request, boxName string, port int, strippedPath string) {
	ctx := r.Context()

	if isWebSocketUpgrade(r) && !s.isAllowedOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden origin")
		return
	}

	targetPort := port
	box, err := s.store.GetBox(ctx, boxName)
	if err != nil {
		if errors.Is(err, types.ErrBoxNotFound) && targetPort == 0 {
			if dash := strings.LastIndexByte(boxName, '-'); dash > 0 && dash < len(boxName)-1 {
				baseBox := boxName[:dash]
				portStr := boxName[dash+1:]
				if parsedPort, valid := parseValidPort(portStr); valid && types.ValidateBoxName(baseBox) == nil {
					base, baseErr := s.store.GetBox(ctx, baseBox)
					if baseErr != nil {
						if errors.Is(baseErr, types.ErrBoxNotFound) {
							writeJSONError(w, http.StatusNotFound, fmt.Sprintf("box %q not found", boxName))
							return
						}
						writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("lookup box %q: %v", baseBox, baseErr))
						return
					}
					if !base.HasPort(parsedPort) {
						writeJSONError(w, http.StatusNotFound, fmt.Sprintf("port %d is not exposed on box %q", parsedPort, base.Name))
						return
					}
					box = base
					targetPort = parsedPort
					err = nil
				}
			}
		}
		if err != nil {
			if errors.Is(err, types.ErrBoxNotFound) {
				writeJSONError(w, http.StatusNotFound, fmt.Sprintf("box %q not found", boxName))
				return
			}
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("lookup box %q: %v", boxName, err))
			return
		}
	} else if targetPort > 0 && !box.HasPort(targetPort) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("port %d is not exposed on box %q", targetPort, box.Name))
		return
	}

	ensureCalled := false
	tunnelURL := box.TunnelURLForPort(targetPort)
	if targetPort <= 0 && primaryPortForBox(box) == 0 && tunnelURL == "" {
		// Waking the box would cost money and could not give it a main port.
		msg := fmt.Sprintf("box %q exposes no ports", box.Name)
		if ports := box.AllPorts(); len(ports) > 0 {
			msg = fmt.Sprintf("box %q has no main port; use %s-<port> or /m/%s:<port>/ with one of its ports %v", box.Name, box.Name, box.Name, ports)
		}
		writeJSONError(w, http.StatusNotFound, msg)
		return
	}
	if box.Status != types.StatusRunning || tunnelURL == "" {
		updated, wakeErr := s.ensureBoxRunning(ctx, box, "woken by proxy request")
		if wakeErr != nil {
			writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("wake box %q: %v", box.Name, wakeErr))
			return
		}
		box = updated
		ensureCalled = true
		tunnelURL = box.TunnelURLForPort(targetPort)
	}

	if tunnelURL == "" {
		if targetPort > 0 {
			writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("box %q has no tunnel URL for port %d", box.Name, targetPort))
		} else {
			writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("box %q has no tunnel URL", box.Name))
		}
		return
	}

	retryDeadline := time.Now().Add(s.retryTimeout)

	if isWebSocketUpgrade(r) {
		s.proxyWebSocket(w, r, box, targetPort, strippedPath, retryDeadline, ensureCalled)
		return
	}

	s.proxyHTTP(w, r, box, targetPort, strippedPath, retryDeadline, ensureCalled)
}

func (s *Server) proxyHTTP(w http.ResponseWriter, r *http.Request, box *types.Box, targetPort int, strippedPath string, retryDeadline time.Time, ensureCalled bool) {
	ctx := r.Context()

	bodyBytes, streamBody, retryable, err := bufferRequestBody(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("read request body: %v", err))
		return
	}

	var lastResp *http.Response
	var lastErr error
	backoffAttempt := 0

	for {
		targetURL, err := buildUpstreamURL(box.TunnelURLForPort(targetPort), strippedPath, r.URL.RawQuery, false)
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("invalid tunnel URL: %v", err))
			return
		}

		var bodyReader io.Reader
		if retryable {
			if len(bodyBytes) > 0 {
				bodyReader = bytes.NewReader(bodyBytes)
			}
		} else {
			bodyReader = streamBody
		}

		outReq, err := http.NewRequestWithContext(ctx, r.Method, targetURL.String(), bodyReader)
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("build upstream request: %v", err))
			return
		}
		if retryable {
			outReq.ContentLength = int64(len(bodyBytes))
		} else {
			outReq.ContentLength = r.ContentLength
		}
		outReq.Host = targetURL.Host
		copyProxyHeaders(outReq.Header, r, box.AuthToken, s.hubToken, isPrimaryPort(box, targetPort), false)

		resp, err := s.httpClient.Do(outReq)
		if err == nil && resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable {
			defer resp.Body.Close()
			copyResponse(w, resp)
			return
		}

		// Failed with transport error or 502/503.
		if err == nil {
			lastResp = resp
			lastErr = nil
		} else {
			lastErr = err
			lastResp = nil
		}

		if !retryable || ctx.Err() != nil {
			break
		}
		if (ensureCalled || s.lifecycle == nil) && !time.Now().Before(retryDeadline) {
			break
		}

		// Close retryable 502/503 response body before retrying.
		if lastResp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(lastResp.Body, 4096))
			_ = lastResp.Body.Close()
			lastResp = nil
		}

		if !ensureCalled && s.lifecycle != nil {
			updated, wakeErr := s.ensureBoxRunning(ctx, box, "woken after upstream retryable error")
			if wakeErr != nil {
				writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("wake box %q: %v", box.Name, wakeErr))
				return
			}
			box = updated
			ensureCalled = true
			retryDeadline = time.Now().Add(s.retryTimeout)
			continue
		}

		if !sleepBackoff(ctx, backoffAttempt, retryDeadline) {
			break
		}
		backoffAttempt++
	}

	if lastResp != nil {
		defer lastResp.Body.Close()
		copyResponse(w, lastResp)
		return
	}
	if lastErr != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", lastErr))
		return
	}
	writeJSONError(w, http.StatusBadGateway, "upstream unavailable")
}

func (s *Server) proxyWebSocket(w http.ResponseWriter, r *http.Request, box *types.Box, targetPort int, strippedPath string, retryDeadline time.Time, ensureCalled bool) {
	if !s.isAllowedOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden origin")
		return
	}

	ctx := r.Context()
	requestedSubprotocols := parseWebSocketSubprotocols(r.Header)

	var upstreamConn *websocket.Conn
	var lastStatus int
	var lastErr error
	backoffAttempt := 0

	for {
		wsURL, err := buildUpstreamURL(box.TunnelURLForPort(targetPort), strippedPath, r.URL.RawQuery, true)
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("invalid tunnel URL: %v", err))
			return
		}

		dialHeaders := make(http.Header)
		copyProxyHeaders(dialHeaders, r, box.AuthToken, s.hubToken, isPrimaryPort(box, targetPort), true)

		dialCtx, cancel := context.WithDeadline(ctx, retryDeadline)
		conn, resp, err := websocket.Dial(dialCtx, wsURL.String(), &websocket.DialOptions{
			HTTPClient:   s.httpClient,
			HTTPHeader:   dialHeaders,
			Subprotocols: requestedSubprotocols,
		})

		if err == nil {
			cancel()
			upstreamConn = conn
			break
		}

		lastErr = err
		lastStatus = 0
		if resp != nil {
			lastStatus = resp.StatusCode
			if resp.Body != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
			}
		}
		cancel()

		retryableStatus := resp == nil || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable
		if !retryableStatus || ctx.Err() != nil {
			break
		}
		if (ensureCalled || s.lifecycle == nil) && !time.Now().Before(retryDeadline) {
			break
		}

		if !ensureCalled && s.lifecycle != nil {
			updated, wakeErr := s.ensureBoxRunning(ctx, box, "woken by websocket retry")
			if wakeErr != nil {
				writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("wake box %q: %v", box.Name, wakeErr))
				return
			}
			box = updated
			ensureCalled = true
			retryDeadline = time.Now().Add(s.retryTimeout)
			continue
		}

		if !sleepBackoff(ctx, backoffAttempt, retryDeadline) {
			break
		}
		backoffAttempt++
	}

	if upstreamConn == nil {
		status := http.StatusBadGateway
		if lastStatus >= 400 && lastStatus < 600 {
			status = lastStatus
		}
		writeJSONError(w, status, fmt.Sprintf("upstream websocket dial failed: %v", lastErr))
		return
	}
	defer upstreamConn.CloseNow()

	acceptOpts := &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	}
	if sp := upstreamConn.Subprotocol(); sp != "" {
		acceptOpts.Subprotocols = []string{sp}
	}

	clientConn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		return
	}
	defer clientConn.CloseNow()

	clientConn.SetReadLimit(-1)
	upstreamConn.SetReadLimit(-1)

	pumpCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type pumpResult struct {
		dst *websocket.Conn
		err error
	}
	errCh := make(chan pumpResult, 2)

	go func() {
		errCh <- pumpResult{
			dst: upstreamConn,
			err: pumpWebSocket(pumpCtx, upstreamConn, clientConn),
		}
	}()
	go func() {
		errCh <- pumpResult{
			dst: clientConn,
			err: pumpWebSocket(pumpCtx, clientConn, upstreamConn),
		}
	}()

	first := <-errCh
	forwardWebSocketClose(first.dst, first.err)
	cancel()
	<-errCh
}

func pumpWebSocket(ctx context.Context, dst, src *websocket.Conn) error {
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr

	for {
		msgType, reader, err := src.Reader(ctx)
		if err != nil {
			return err
		}
		writer, err := dst.Writer(ctx, msgType)
		if err != nil {
			return err
		}
		if _, err := io.CopyBuffer(writer, reader, buf); err != nil {
			_ = writer.Close()
			return err
		}
		if err := writer.Close(); err != nil {
			return err
		}
	}
}

func forwardWebSocketClose(dst *websocket.Conn, err error) {
	if err == nil {
		_ = dst.Close(websocket.StatusNormalClosure, "")
		return
	}
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		if isSendableCloseCode(ce.Code) {
			_ = dst.Close(ce.Code, ce.Reason)
			return
		}
		_ = dst.Close(websocket.StatusNormalClosure, "")
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		_ = dst.Close(websocket.StatusGoingAway, "")
		return
	}
	_ = dst.Close(websocket.StatusBadGateway, "peer connection closed")
}

func isSendableCloseCode(code websocket.StatusCode) bool {
	if code >= 3000 && code <= 4999 {
		return true
	}
	switch code {
	case websocket.StatusNormalClosure,
		websocket.StatusGoingAway,
		websocket.StatusProtocolError,
		websocket.StatusUnsupportedData,
		websocket.StatusInvalidFramePayloadData,
		websocket.StatusPolicyViolation,
		websocket.StatusMessageTooBig,
		websocket.StatusMandatoryExtension,
		websocket.StatusInternalError,
		websocket.StatusServiceRestart,
		websocket.StatusTryAgainLater,
		websocket.StatusBadGateway:
		return true
	default:
		return false
	}
}

// --- Helpers ---

func bufferRequestBody(r *http.Request) (buffered []byte, stream io.Reader, retryable bool, err error) {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return nil, nil, true, nil
	}
	if r.ContentLength > maxBufferedBodyBytes {
		return nil, r.Body, false, nil
	}
	limited := io.LimitReader(r.Body, maxBufferedBodyBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, nil, false, err
	}
	if len(data) > maxBufferedBodyBytes {
		return nil, io.MultiReader(bytes.NewReader(data), r.Body), false, nil
	}
	_ = r.Body.Close()
	return data, nil, true, nil
}

func buildUpstreamURL(tunnelURL, strippedPath, rawQuery string, forWebSocket bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(tunnelURL))
	if err != nil {
		return nil, err
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("tunnel URL %q missing scheme or host", tunnelURL)
	}
	if forWebSocket {
		switch strings.ToLower(u.Scheme) {
		case "https":
			u.Scheme = "wss"
		case "http":
			u.Scheme = "ws"
		}
	}
	u.Path = joinURLPath(u.Path, strippedPath)
	u.RawPath = ""
	u.RawQuery = rawQuery
	return u, nil
}

func joinURLPath(basePath, reqPath string) string {
	if reqPath == "" {
		reqPath = "/"
	}
	if basePath == "" || basePath == "/" {
		return reqPath
	}
	basePath = strings.TrimRight(basePath, "/")
	if !strings.HasPrefix(reqPath, "/") {
		reqPath = "/" + reqPath
	}
	return basePath + reqPath
}

func parseConnectionHeaderTokens(h http.Header) map[string]struct{} {
	connVals := h.Values("Connection")
	if len(connVals) == 0 {
		return nil
	}
	var extra map[string]struct{}
	for _, connVal := range connVals {
		for _, tok := range strings.Split(connVal, ",") {
			if tok = strings.TrimSpace(tok); tok != "" {
				ck := http.CanonicalHeaderKey(tok)
				if _, already := staticHopByHopHeaders[ck]; already {
					continue
				}
				if extra == nil {
					extra = make(map[string]struct{}, 4)
				}
				extra[ck] = struct{}{}
			}
		}
	}
	return extra
}

// copyProxyHeaders copies client request headers to an upstream request.
// The hub credential never reaches the box: X-Modalbox-Auth is dropped, the
// modalbox_session cookie is removed from Cookie (other cookies are kept), and
// on non-primary ports an Authorization header carrying the hub token is
// dropped. On the primary port Authorization is replaced by the box token.
func copyProxyHeaders(dst http.Header, r *http.Request, boxAuthToken, hubToken string, injectBoxAuth bool, forWebSocket bool) {
	extraSkip := parseConnectionHeaderTokens(r.Header)

	for k, vals := range r.Header {
		ck := http.CanonicalHeaderKey(k)
		if _, excluded := staticHopByHopHeaders[ck]; excluded {
			continue
		}
		if ck == "X-Modalbox-Auth" {
			continue
		}
		if injectBoxAuth && ck == "Authorization" {
			continue
		}
		if forWebSocket {
			if _, excluded := staticWSRequestSkipHeaders[ck]; excluded {
				continue
			}
		}
		if extraSkip != nil {
			if _, excluded := extraSkip[ck]; excluded {
				continue
			}
		}
		if ck == "Cookie" {
			if remaining := stripSessionCookie(vals); remaining != "" {
				dst.Set("Cookie", remaining)
			}
			continue
		}
		if ck == "Authorization" {
			for _, v := range vals {
				if bv, ok := bearerValue(v); ok && tokensEqual(bv, hubToken) {
					continue
				}
				dst.Add(k, v)
			}
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}

	// Inject Modalbox upstream bearer auth token only for the primary encrypted port.
	// User preview ports preserve client Authorization headers unmodified.
	if injectBoxAuth && boxAuthToken != "" {
		dst.Set("Authorization", "Bearer "+boxAuthToken)
	}

	// Preserve or populate X-Forwarded-* headers.
	if dst.Get("X-Forwarded-Host") == "" && r.Host != "" {
		dst.Set("X-Forwarded-Host", r.Host)
	}
	if dst.Get("X-Forwarded-Proto") == "" {
		if r.TLS != nil {
			dst.Set("X-Forwarded-Proto", "https")
		} else {
			dst.Set("X-Forwarded-Proto", "http")
		}
	}
	if clientIP, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && clientIP != "" {
		if prior := dst.Get("X-Forwarded-For"); prior != "" {
			dst.Set("X-Forwarded-For", prior+", "+clientIP)
		} else {
			dst.Set("X-Forwarded-For", clientIP)
		}
	}
}

func copyResponse(w http.ResponseWriter, resp *http.Response) {
	extraSkip := parseConnectionHeaderTokens(resp.Header)

	dst := w.Header()
	for k, vals := range resp.Header {
		ck := http.CanonicalHeaderKey(k)
		if _, excluded := staticHopByHopHeaders[ck]; excluded {
			continue
		}
		if extraSkip != nil {
			if _, excluded := extraSkip[ck]; excluded {
				continue
			}
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}

	w.WriteHeader(resp.StatusCode)
	if flusher, ok := w.(http.Flusher); ok && isStreamingResponse(resp) {
		copyWithFlush(w, flusher, resp.Body)
		return
	}
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	_, _ = io.CopyBuffer(w, resp.Body, *bufPtr)
}

func isStreamingResponse(resp *http.Response) bool {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	return strings.Contains(ct, "text/event-stream") || resp.ContentLength < 0
}

func copyWithFlush(w io.Writer, flusher http.Flusher, src io.Reader) {
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flusher.Flush()
		}
		if err != nil {
			return
		}
	}
}

func sleepBackoff(ctx context.Context, attempt int, deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	delay := retryBackoffs[len(retryBackoffs)-1]
	if attempt < len(retryBackoffs) {
		delay = retryBackoffs[attempt]
	}
	if delay > remaining {
		delay = remaining
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func isWebSocketUpgrade(r *http.Request) bool {
	if !headerContainsToken(r.Header, "Connection", "upgrade") {
		return false
	}
	return headerContainsToken(r.Header, "Upgrade", "websocket")
}

func headerContainsToken(h http.Header, key, token string) bool {
	for _, val := range h.Values(key) {
		for _, part := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func parseWebSocketSubprotocols(h http.Header) []string {
	var out []string
	for _, val := range h.Values("Sec-WebSocket-Protocol") {
		for _, part := range strings.Split(val, ",") {
			if sp := strings.TrimSpace(part); sp != "" {
				out = append(out, sp)
			}
		}
	}
	return out
}

func normalizeDomain(d string) string {
	d = strings.TrimSpace(strings.ToLower(d))
	d = strings.TrimPrefix(d, "https://")
	d = strings.TrimPrefix(d, "http://")
	d = strings.TrimRight(d, "/")
	d = strings.Trim(d, ".")
	return d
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
