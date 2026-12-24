package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/stream"
	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// DefaultSSHDBinary is the sshd binary invoked in inetd mode inside sandboxes.
	// Using `sshd -i -e` consumes zero idle daemon RAM, exposes zero open TCP ports,
	// and natively supports OpenSSH SFTP subsystems.
	DefaultSSHDBinary = "/usr/sbin/sshd"

	copyBufSize      = 32 * 1024
	stderrDrainGrace = 50 * time.Millisecond
	execWaitTimeout  = 5 * time.Second
)

// errStdinTeardown is the reason remote stdin is aborted when the session is
// torn down (remote stdout ended or the context was cancelled).
var errStdinTeardown = errors.New("ssh proxy: session ended")

// shutdownWaitTimeout bounds how long streamExecPipes waits for pipes.WaitContext
// after remote stdout hits EOF. Configurable via package var for fast unit tests.
var shutdownWaitTimeout = execWaitTimeout

// ProxyOptions controls SSH ProxyCommand transport behavior.
type ProxyOptions struct {
	// Verbose forwards remote `sshd -e` stderr output to local stderr.
	Verbose bool
	// FallbackWS falls back to the WebSocket bridge if ExecStream fails
	// and either HubURL or the box's TunnelURL is configured.
	FallbackWS bool
	// ForceWS skips ExecStream and connects directly via the WebSocket bridge.
	ForceWS bool
	// SSHDBinary overrides the remote sshd binary path (defaults to DefaultSSHDBinary).
	SSHDBinary string
	// HubURL is the remote modalbox serve hub base URL (e.g. "https://hub.ts.net").
	// When configured alongside a hub client, WebSocket SSH connects directly to
	// the hub's `/api/v1/boxes/<name>/ssh` endpoint.
	HubURL string
	// HubToken is the optional Bearer token for authenticating against HubURL.
	HubToken string
	// OnFirstByte, when set, is called exactly once, right after the first bytes
	// from the remote sshd arrive (and after proxy.first_byte is recorded).
	OnFirstByte func()
}

// ParseHost normalizes an SSH host alias or box name (e.g. "modalbox-api" or "api")
// into a canonical box name ("api") and validates it against types.ValidateBoxName.
func ParseHost(host string) (string, error) {
	name := types.NormalizeBoxName(host)
	if err := types.ValidateBoxName(name); err != nil {
		return "", err
	}
	return name, nil
}

// RunProxy implements the universal SSH ProxyCommand transport using default
// options configured from environment variables:
//   - MODALBOX_VERBOSE=1 enables verbose remote sshd stderr forwarding.
//   - MODALBOX_SSH_TRANSPORT=ws forces the WebSocket bridge.
//   - MODALBOX_SSH_TRANSPORT=fallback enables WebSocket fallback when ExecStream fails.
//
// All human-readable status messages are written exclusively to stderr; stdout
// carries only raw SSH protocol bytes.
func RunProxy(
	ctx context.Context,
	host string,
	store types.Store,
	lifecycle types.LifecycleClient,
	hub types.HubClient,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
) error {
	opts := defaultProxyOptionsFromEnv()
	return RunProxyWithOptions(ctx, host, store, lifecycle, hub, stdin, stdout, stderr, opts)
}

func defaultProxyOptionsFromEnv() ProxyOptions {
	opts := ProxyOptions{
		Verbose:    isTruthyEnv("MODALBOX_VERBOSE"),
		SSHDBinary: DefaultSSHDBinary,
	}

	switch strings.ToLower(strings.TrimSpace(os.Getenv("MODALBOX_SSH_TRANSPORT"))) {
	case "ws":
		opts.ForceWS = true
		opts.FallbackWS = true
	case "fallback":
		opts.FallbackWS = true
	}

	return opts
}

func isTruthyEnv(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// RunProxyWithOptions resolves and wakes the target box, then streams raw
// full-duplex SSH protocol bytes between stdin/stdout and the sandbox.
//
// ABSOLUTE INVARIANT: stdout carries ONLY raw SSH protocol bytes. Never write
// logs, banners, status lines, or errors to stdout.
func RunProxyWithOptions(
	ctx context.Context,
	host string,
	store types.Store,
	lifecycle types.LifecycleClient,
	hub types.HubClient,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	opts ProxyOptions,
) error {
	if stdin == nil || stdout == nil {
		return fmt.Errorf("%w: stdin and stdout must not be nil", types.ErrInvalidConfig)
	}
	if stderr == nil {
		stderr = io.Discard
	}
	safeStderr := newLockedWriter(stderr)

	boxName, err := ParseHost(host)
	if err != nil {
		return err
	}

	hubURL := strings.TrimSpace(opts.HubURL)
	if hub != nil && hubURL != "" && (lifecycle == nil || opts.ForceWS) {
		wsURL, err := BuildHubSSHWebSocketURL(hubURL, boxName)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(safeStderr, "[modalbox] connecting to %s via hub...\n", boxName)
		return runWSBridgeURL(ctx, wsURL, opts.HubToken, stdin, stdout, safeStderr, func() {
			_, _ = fmt.Fprintf(safeStderr, "[modalbox] connected to %s via hub\n", boxName)
		})
	}

	stop := timing.Start(ctx, "proxy.wake")
	box, err := resolveAndWakeBox(ctx, boxName, store, lifecycle, hub, safeStderr)
	stop()
	if err != nil {
		return err
	}

	if opts.ForceWS {
		if strings.TrimSpace(box.TunnelURL) == "" {
			return fmt.Errorf("websocket transport requested for %q, but box has no tunnel URL", box.Name)
		}
		return runWSBridge(ctx, box.TunnelURL, box.AuthToken, stdin, stdout, safeStderr, func() {
			logConnected(safeStderr, box, "websocket")
		})
	}

	if lifecycle == nil {
		if strings.TrimSpace(box.TunnelURL) != "" {
			return runWSBridge(ctx, box.TunnelURL, box.AuthToken, stdin, stdout, safeStderr, func() {
				logConnected(safeStderr, box, "websocket")
			})
		}
		return fmt.Errorf("cannot connect to %q: no lifecycle client available and box has no tunnel URL", box.Name)
	}

	sshdBin := strings.TrimSpace(opts.SSHDBinary)
	if sshdBin == "" {
		sshdBin = DefaultSSHDBinary
	}
	cmd := []string{sshdBin, "-i", "-e"}

	stop = timing.Start(ctx, "proxy.exec_start")
	pipes, err := lifecycle.ExecStream(ctx, box, cmd, nil)
	stop()
	if err != nil {
		if opts.FallbackWS {
			if hub != nil && hubURL != "" {
				wsURL, urlErr := BuildHubSSHWebSocketURL(hubURL, box.Name)
				if urlErr != nil {
					return fmt.Errorf("start sshd stream on %q: %w (build hub websocket URL: %v)", box.Name, err, urlErr)
				}
				_, _ = fmt.Fprintf(safeStderr, "[modalbox] exec transport failed (%v), falling back to hub websocket...\n", err)
				return runWSBridgeURL(ctx, wsURL, opts.HubToken, stdin, stdout, safeStderr, func() {
					logConnected(safeStderr, box, "hub")
				})
			}
			if strings.TrimSpace(box.TunnelURL) != "" {
				_, _ = fmt.Fprintf(safeStderr, "[modalbox] exec transport failed (%v), falling back to websocket...\n", err)
				return runWSBridge(ctx, box.TunnelURL, box.AuthToken, stdin, stdout, safeStderr, func() {
					logConnected(safeStderr, box, "websocket")
				})
			}
		}
		return fmt.Errorf("start sshd stream on %q: %w", box.Name, err)
	}

	// The first-byte hook is only installed when someone is listening, so the
	// normal stdout copy loop stays untouched.
	var onFirstByte func()
	if timing.FromContext(ctx) != nil || opts.OnFirstByte != nil {
		stopFirstByte := timing.Start(ctx, "proxy.first_byte")
		callback := opts.OnFirstByte
		onFirstByte = func() {
			stopFirstByte()
			if callback != nil {
				callback()
			}
		}
	}

	logConnected(safeStderr, box, "")
	return streamExecPipes(ctx, pipes, stdin, stdout, safeStderr, opts.Verbose, onFirstByte)
}

func resolveAndWakeBox(
	ctx context.Context,
	boxName string,
	store types.Store,
	lifecycle types.LifecycleClient,
	hub types.HubClient,
	stderr io.Writer,
) (*types.Box, error) {
	if hub != nil {
		_, _ = fmt.Fprintf(stderr, "[modalbox] waking %s via hub...\n", boxName)
		box, err := hub.WakeBox(ctx, boxName)
		if err != nil {
			return nil, fmt.Errorf("wake box %q via hub: %w", boxName, err)
		}
		if box == nil {
			return nil, fmt.Errorf("hub returned nil box for %q", boxName)
		}
		if box.Name == "" {
			box.Name = boxName
		}
		if box.Warning != "" {
			_, _ = fmt.Fprintf(stderr, "[modalbox] warning: %s\n", box.Warning)
		}
		return box, nil
	}

	if store == nil {
		return nil, fmt.Errorf("%w: store must not be nil when hub is not configured", types.ErrInvalidConfig)
	}

	box, err := store.GetBox(ctx, boxName)
	if err != nil {
		return nil, fmt.Errorf("lookup box %q: %w", boxName, err)
	}
	if box == nil {
		return nil, fmt.Errorf("lookup box %q: %w", boxName, types.ErrBoxNotFound)
	}

	if lifecycle == nil {
		return box, nil
	}

	prevStatus := box.Status
	prevSandboxID := box.SandboxID
	prevTunnelURL, prevTunnelURLs := box.TunnelURL, maps.Clone(box.TunnelURLs)
	prevLastActive := box.LastActiveAt

	if prevStatus != types.StatusRunning {
		_, _ = fmt.Fprintf(stderr, "[modalbox] waking %s...\n", boxName)
	}

	updated, err := lifecycle.EnsureRunning(ctx, box)
	if err != nil {
		return nil, fmt.Errorf("ensure box %q running: %w", boxName, err)
	}
	if updated == nil {
		updated = box
	}
	if updated.Name == "" {
		updated.Name = boxName
	}
	if updated.Warning != "" {
		_, _ = fmt.Fprintf(stderr, "[modalbox] warning: %s\n", updated.Warning)
	}
	if updated.Status == "" {
		updated.Status = types.StatusRunning
	}

	now := time.Now().UTC()
	if updated.LastActiveAt.IsZero() || updated.LastActiveAt.Equal(prevLastActive) {
		updated.LastActiveAt = now
	}

	statusChanged := prevStatus != updated.Status
	metadataChanged := updated.SandboxID != prevSandboxID || updated.TunnelURL != prevTunnelURL ||
		!maps.Equal(updated.TunnelURLs, prevTunnelURLs)

	// As boxops.SaveWoken, which this package cannot import.
	if statusChanged || metadataChanged {
		if !types.PersistsTo(lifecycle, store) {
			if err := store.UpdateBox(ctx, updated); err != nil {
				_, _ = fmt.Fprintf(stderr, "[modalbox] warning: persist updated box %s: %v\n", updated.Name, err)
			}
		}
		if prevStatus != types.StatusRunning && updated.Status == types.StatusRunning {
			detail := fmt.Sprintf("woken via ssh (%s -> %s, sandbox=%s)", prevStatus, updated.Status, updated.SandboxID)
			if err := store.LogEvent(ctx, updated.Name, types.EventWoken, detail); err != nil {
				_, _ = fmt.Fprintf(stderr, "[modalbox] warning: log woken event for %s: %v\n", updated.Name, err)
			}
		}
	} else {
		err := store.UpdateBoxStatus(ctx, updated, updated.Status, updated.LastActiveAt)
		if err != nil && !errors.Is(err, types.ErrBoxConflict) {
			_, _ = fmt.Fprintf(stderr, "[modalbox] warning: update box status for %s: %v\n", updated.Name, err)
		}
	}

	return updated, nil
}

func logConnected(stderr io.Writer, box *types.Box, via string) {
	idPart := ""
	if box.SandboxID != "" {
		idPart = fmt.Sprintf(" (%s)", box.SandboxID)
	}
	viaPart := ""
	if via != "" {
		viaPart = " via " + via
	}
	_, _ = fmt.Fprintf(stderr, "[modalbox] connected to %s%s%s\n", box.Name, idPart, viaPart)
}

func streamExecPipes(
	ctx context.Context,
	pipes *types.ExecPipes,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	verbose bool,
	onFirstByte func(),
) error {
	if pipes == nil || pipes.Stdin == nil || pipes.Stdout == nil {
		return fmt.Errorf("invalid exec stream pipes")
	}

	// Each Write to Modal exec stdin is one awaited TaskExecStdinWrite RPC, so
	// writing every 32 KiB read on its own caps uploads at 32 KiB per round
	// trip. remoteStdin keeps one write in flight and batches whatever arrives
	// meanwhile into the next one. It owns pipes.Stdin from here on, so stdin
	// Write and Close are never called concurrently.
	remoteStdin := stream.WrapExecStdin(pipes.Stdin)

	var closeStdoutOnce sync.Once
	closeRemoteStdout := func() {
		closeStdoutOnce.Do(func() {
			_ = pipes.Stdout.Close()
		})
	}

	var closeStderrOnce sync.Once
	closeRemoteStderr := func() {
		if pipes.Stderr == nil {
			return
		}
		closeStderrOnce.Do(func() {
			_ = pipes.Stderr.Close()
		})
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		<-streamCtx.Done()
		remoteStdin.Abort(errStdinTeardown)
		closeRemoteStdout()
		closeRemoteStderr()
	}()

	// Always drain pipes.Stderr concurrently so remote stderr never blocks.
	stderrDone := make(chan struct{})
	if pipes.Stderr != nil {
		stderrDst := io.Discard
		if verbose {
			stderrDst = stderr
		}
		go func() {
			defer close(stderrDone)
			buf := make([]byte, copyBufSize)
			_ = copyBinary(stderrDst, pipes.Stderr, buf)
			closeRemoteStderr()
		}()
	} else {
		close(stderrDone)
	}

	// Copy local stdin -> remote stdin and, on local EOF, half-close it once
	// everything read so far has been delivered.
	go func() {
		buf := make([]byte, copyBufSize)
		_ = copyBinary(remoteStdin, stdin, buf)
		_ = remoteStdin.Close()
	}()

	// Copy remote pipes.Stdout -> local stdout using a 32KiB binary buffer.
	var remoteStdout io.Reader = pipes.Stdout
	if onFirstByte != nil {
		remoteStdout = &firstReadNotifier{r: pipes.Stdout, fn: onFirstByte}
	}
	stdoutErrCh := make(chan error, 1)
	go func() {
		buf := make([]byte, copyBufSize)
		err := copyBinary(stdout, remoteStdout, buf)
		closeRemoteStdout()
		stdoutErrCh <- err
	}()

	// Wait for remote stdout to finish draining (or unblock via context cancel).
	stdoutErr := <-stdoutErrCh

	// Wait for remote process exit with a bounded shutdown timeout so a dropped
	// network link cannot hang ssh-proxy indefinitely after stdout EOF.
	waitTimeout := shutdownWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = execWaitTimeout
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, waitTimeout)
	defer cancelWait()

	// Remote stdout has ended, so sshd reads nothing more: drop any stdin still
	// buffered and close remote stdin. As before, the close is sent before
	// waiting for the exit status, within the same bounded window.
	remoteStdin.Abort(errStdinTeardown)
	select {
	case <-remoteStdin.Done():
	case <-waitCtx.Done():
	}

	type waitResult struct {
		code int
		err  error
	}
	waitCh := make(chan waitResult, 1)
	go func() {
		code, err := pipes.WaitContext(waitCtx)
		waitCh <- waitResult{code: code, err: err}
	}()

	var (
		exitCode     int
		waitErr      error
		waitTimedOut bool
	)
	select {
	case res := <-waitCh:
		exitCode = res.code
		waitErr = res.err
		if ctx.Err() == nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) &&
			(waitErr != nil || exitCode != 0) {
			waitTimedOut = true
		}
	case <-waitCtx.Done():
		if ctx.Err() == nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			waitTimedOut = true
			// Give a responsive WaitContext implementation a brief window to finish cleanly.
			select {
			case <-waitCh:
			case <-time.After(stderrDrainGrace):
			}
		} else {
			grace := stderrDrainGrace
			if waitTimeout < grace {
				grace = waitTimeout
			}
			select {
			case res := <-waitCh:
				exitCode = res.code
				waitErr = res.err
			case <-time.After(grace):
				waitErr = ctx.Err()
			}
		}
	}

	// Give remote stderr a brief chance to finish flushing if not cancelled or timed out,
	// then cancel the stream context to guarantee all helper goroutines exit.
	if ctx.Err() == nil && !waitTimedOut {
		select {
		case <-stderrDone:
		case <-time.After(stderrDrainGrace):
		}
	}
	cancelStream()
	<-watcherDone
	<-stderrDone

	if stdoutErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("copy remote sshd stdout: %w", stdoutErr)
	}

	if waitTimedOut {
		if verbose {
			_, _ = fmt.Fprintf(stderr, "[modalbox] remote sshd exit wait timed out after %s following stdout EOF; closing cleanly\n", waitTimeout)
		}
		return nil
	}

	if waitErr != nil {
		if ctx.Err() != nil && (errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded)) {
			return nil
		}
		var ee *types.ExitError
		if errors.As(waitErr, &ee) {
			if ee.Code == 0 || (ee.Code == 255 && ctx.Err() != nil) {
				return nil
			}
		}
		return fmt.Errorf("wait remote sshd: %w", waitErr)
	}

	if exitCode == 0 {
		return nil
	}
	if exitCode == 255 && ctx.Err() != nil {
		return nil
	}
	return &types.ExitError{Code: exitCode}
}

// copyBinary performs an explicit, binary-safe copy from src to dst using buf.
// It never interprets line endings, NUL bytes, or arbitrary binary frames.
func copyBinary(dst io.Writer, src io.Reader, buf []byte) error {
	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[:nr])
			if ew != nil {
				return ew
			}
			if nw != nr {
				return io.ErrShortWrite
			}
		}
		if er != nil {
			if errors.Is(er, io.EOF) {
				return nil
			}
			return er
		}
	}
}

// firstReadNotifier calls fn once, synchronously, the first time a Read
// returns data. It never alters the bytes read.
type firstReadNotifier struct {
	r     io.Reader
	fn    func()
	fired bool
}

func (f *firstReadNotifier) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 && !f.fired {
		f.fired = true
		f.fn()
	}
	return n, err
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func newLockedWriter(w io.Writer) *lockedWriter {
	return &lockedWriter{w: w}
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
