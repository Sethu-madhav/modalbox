package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/coder/websocket"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	wsSSHPath        = "/__modalbox/ssh"
	hubSSHPathPrefix = "/api/v1/boxes/"
)

// BuildHubSSHWebSocketURL converts a hub base URL (https://, http://, wss://, or ws://)
// into the hub's WebSocket SSH endpoint (`wss://<hub>[<base>]/api/v1/boxes/<box>/ssh`),
// preserving any existing base path cleanly.
func BuildHubSSHWebSocketURL(hubURL, boxName string) (string, error) {
	raw := strings.TrimSpace(hubURL)
	if raw == "" {
		return "", fmt.Errorf("%w: hub URL is empty", types.ErrInvalidConfig)
	}
	name := strings.TrimSpace(boxName)
	if name == "" {
		return "", fmt.Errorf("%w: box name is empty", types.ErrInvalidConfig)
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: parse hub URL %q: %v", types.ErrInvalidConfig, raw, err)
	}

	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
		u.Scheme = strings.ToLower(u.Scheme)
	default:
		return "", fmt.Errorf("%w: unsupported hub URL scheme %q", types.ErrInvalidConfig, u.Scheme)
	}

	if u.Host == "" {
		return "", fmt.Errorf("%w: hub URL %q has empty host", types.ErrInvalidConfig, raw)
	}

	escapedName := url.PathEscape(name)
	suffix := hubSSHPathPrefix + name + "/ssh"
	escapedSuffix := hubSSHPathPrefix + escapedName + "/ssh"

	trimmedPath := strings.TrimRight(u.Path, "/")
	trimmedRaw := strings.TrimRight(u.EscapedPath(), "/")

	if !strings.HasSuffix(trimmedRaw, escapedSuffix) {
		u.Path = trimmedPath + suffix
		if escapedName != name || u.RawPath != "" {
			u.RawPath = trimmedRaw + escapedSuffix
		}
	} else {
		u.Path = trimmedPath
		if u.RawPath != "" {
			u.RawPath = trimmedRaw
		}
	}
	u.Fragment = ""

	return u.String(), nil
}

// BuildSSHWebSocketURL converts a box tunnel URL (https:// or http://) into
// the corresponding WebSocket SSH bridge endpoint (wss:// or ws:// with /__modalbox/ssh).
func BuildSSHWebSocketURL(tunnelURL string) (string, error) {
	raw := strings.TrimSpace(tunnelURL)
	if raw == "" {
		return "", fmt.Errorf("%w: tunnel URL is empty", types.ErrInvalidConfig)
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: parse tunnel URL %q: %v", types.ErrInvalidConfig, raw, err)
	}

	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
		u.Scheme = strings.ToLower(u.Scheme)
	default:
		return "", fmt.Errorf("%w: unsupported tunnel URL scheme %q", types.ErrInvalidConfig, u.Scheme)
	}

	if u.Host == "" {
		return "", fmt.Errorf("%w: tunnel URL %q has empty host", types.ErrInvalidConfig, raw)
	}

	trimmedPath := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(trimmedPath, wsSSHPath) {
		u.Path = trimmedPath + wsSSHPath
	} else {
		u.Path = trimmedPath
	}
	u.Fragment = ""

	return u.String(), nil
}

// RunWSBridge connects to the sandbox's WebSocket-to-TCP SSH endpoint
// (`wss://<tunnel-host>/__modalbox/ssh`) using Bearer authentication and
// streams raw binary WebSocket frames bidirectionally between stdin and stdout.
//
// ABSOLUTE INVARIANT: stdout carries ONLY raw binary SSH frames from the
// WebSocket connection. Never write logs or errors to stdout.
func RunWSBridge(
	ctx context.Context,
	tunnelURL string,
	authToken string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
) error {
	return runWSBridge(ctx, tunnelURL, authToken, stdin, stdout, stderr, nil)
}

func runWSBridge(
	ctx context.Context,
	tunnelURL string,
	authToken string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	onConnected func(),
) error {
	if stdin == nil || stdout == nil {
		return fmt.Errorf("%w: stdin and stdout must not be nil", types.ErrInvalidConfig)
	}
	wsURL, err := BuildSSHWebSocketURL(tunnelURL)
	if err != nil {
		return err
	}
	return runWSBridgeURL(ctx, wsURL, authToken, stdin, stdout, stderr, onConnected)
}

// RunWSBridgeURL connects to a pre-built WebSocket SSH endpoint (such as the
// hub `/api/v1/boxes/<name>/ssh` endpoint or a direct tunnel `/__modalbox/ssh`
// endpoint) using optional Bearer authentication and streams raw binary
// WebSocket frames bidirectionally between stdin and stdout.
//
// ABSOLUTE INVARIANT: stdout carries ONLY raw binary SSH frames from the
// WebSocket connection. Never write logs or errors to stdout.
func RunWSBridgeURL(
	ctx context.Context,
	wsURL string,
	authToken string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
) error {
	return runWSBridgeURL(ctx, wsURL, authToken, stdin, stdout, stderr, nil)
}

func runWSBridgeURL(
	ctx context.Context,
	wsURL string,
	authToken string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	onConnected func(),
) error {
	if stdin == nil || stdout == nil {
		return fmt.Errorf("%w: stdin and stdout must not be nil", types.ErrInvalidConfig)
	}
	if stderr == nil {
		stderr = io.Discard
	}

	wsURL = strings.TrimSpace(wsURL)
	if wsURL == "" {
		return fmt.Errorf("%w: websocket URL is empty", types.ErrInvalidConfig)
	}

	headers := make(http.Header)
	if tok := strings.TrimSpace(authToken); tok != "" {
		headers.Set("Authorization", "Bearer "+tok)
	}

	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: headers,
	})
	if err != nil {
		shownURL := wsURL
		if u, parseErr := url.Parse(wsURL); parseErr == nil {
			shownURL = u.Redacted()
		}
		if msg := serverError(resp, authToken); msg != "" {
			return fmt.Errorf("%s (dial ssh websocket %s: %w)", msg, shownURL, err)
		}
		return fmt.Errorf("dial ssh websocket %s: %w", shownURL, err)
	}
	if msg := serverWarning(resp, authToken); msg != "" {
		_, _ = fmt.Fprintf(stderr, "[modalbox] warning: %s\n", msg)
	}

	// Disable the default 32KiB read limit so large SSH/SFTP binary frames stream cleanly.
	conn.SetReadLimit(-1)
	if onConnected != nil {
		onConnected()
	}

	var closeOnce sync.Once
	closeNormal := func() {
		closeOnce.Do(func() {
			_ = conn.Close(websocket.StatusNormalClosure, "")
		})
	}
	closeNow := func() {
		closeOnce.Do(func() {
			_ = conn.CloseNow()
		})
	}
	defer closeNow()

	bridgeCtx, cancelBridge := context.WithCancel(ctx)
	defer cancelBridge()

	readErrCh := make(chan error, 1)
	go func() {
		buf := make([]byte, copyBufSize)
		for {
			msgType, r, err := conn.Reader(bridgeCtx)
			if err != nil {
				if isNormalWSClose(err) {
					readErrCh <- nil
					return
				}
				readErrCh <- err
				return
			}
			if msgType != websocket.MessageBinary {
				_ = conn.Close(websocket.StatusUnsupportedData, "expected binary frame")
				readErrCh <- fmt.Errorf("unexpected websocket message type: %v", msgType)
				return
			}
			if err := copyBinary(stdout, r, buf); err != nil {
				readErrCh <- err
				return
			}
		}
	}()

	writeErrCh := make(chan error, 1)
	go func() {
		buf := make([]byte, copyBufSize)
		for {
			nr, er := stdin.Read(buf)
			if nr > 0 {
				if err := conn.Write(bridgeCtx, websocket.MessageBinary, buf[:nr]); err != nil {
					if isNormalWSClose(err) || bridgeCtx.Err() != nil {
						writeErrCh <- nil
						return
					}
					writeErrCh <- err
					return
				}
			}
			if er != nil {
				if errors.Is(er, io.EOF) {
					writeErrCh <- nil
					return
				}
				writeErrCh <- er
				return
			}
		}
	}()

	select {
	case err := <-readErrCh:
		cancelBridge()
		closeNow()
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return err

	case err := <-writeErrCh:
		if err == nil {
			// Local stdin reached EOF cleanly; perform clean WebSocket close handshake.
			closeNormal()
			cancelBridge()
			<-readErrCh
			return nil
		}
		cancelBridge()
		closeNow()
		<-readErrCh
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err

	case <-ctx.Done():
		cancelBridge()
		closeNow()
		<-readErrCh
		return ctx.Err()
	}
}

func isNormalWSClose(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	status := websocket.CloseStatus(err)
	return status == websocket.StatusNormalClosure || status == websocket.StatusGoingAway
}
