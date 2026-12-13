package proxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// LoginPath is the reserved browser login endpoint on the serve listener.
	// It is matched before box routing, so it is never forwarded to a box.
	LoginPath = "/__modalbox/login"

	// SessionCookieName is the browser session cookie accepted on box proxy routes.
	SessionCookieName = "modalbox_session"

	// sessionCookieMessage is the fixed HMAC message for the stateless session
	// cookie. Bump the version suffix to invalidate every issued cookie.
	sessionCookieMessage = "modalbox-session-v1"

	sessionCookieMaxAge = 30 * 24 * time.Hour
	maxLoginBodyBytes   = 16 << 10 // 16 KiB

	remoteAccessNeedsTokenMsg = "remote access requires a hub token: restart with `modalbox serve --hub-token ...` (or set hub_token in ~/.modalbox/config.toml or MODALBOX_HUB_TOKEN)"
)

// forwardingHeaders are added by reverse proxies (Tailscale Serve, nginx,
// Caddy, ...) in front of the listener. Any header whose canonical name starts
// with "Tailscale-" is treated the same way.
var forwardingHeaders = []string{
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"Forwarded",
	"X-Real-Ip",
}

// isLocalRequest reports whether r came from a process on this machine talking
// to the listener directly, as opposed to through a reverse proxy or from
// another host.
//
// A request is local only when ALL of the following hold:
//   - r.RemoteAddr is a loopback IP;
//   - it carries no forwarding header (X-Forwarded-*, Forwarded, X-Real-Ip,
//     Tailscale-*);
//   - its Host is localhost, *.localhost, or a loopback IP literal.
//
// The loopback check alone is not enough: Tailscale Serve (and any other
// reverse proxy on this machine) connects to the listener from 127.0.0.1 on
// behalf of remote clients. Those proxies always add forwarding headers that a
// remote client cannot strip, so the presence of any of them downgrades a
// loopback connection to remote. The Host check stops DNS rebinding: a web
// page on an attacker domain that resolves to 127.0.0.1 still sends its own
// domain as Host, so the user's browser cannot be used to read box responses.
func isLocalRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if !isLoopbackIPString(hostFromRemoteAddr(r.RemoteAddr)) {
		return false
	}
	for name := range r.Header {
		ck := http.CanonicalHeaderKey(name)
		if strings.HasPrefix(ck, "Tailscale-") {
			return false
		}
		for _, fh := range forwardingHeaders {
			if ck == fh {
				return false
			}
		}
	}
	host := normalizeHost(r.Host)
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	return isLoopbackIPString(host)
}

func hostFromRemoteAddr(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return h
	}
	return strings.Trim(remoteAddr, "[]")
}

func isLoopbackIPString(s string) bool {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '%'); i >= 0 {
		s = s[:i]
	}
	ip := net.ParseIP(s)
	return ip != nil && ip.IsLoopback()
}

// tokensEqual compares two secrets in constant time. Both sides are hashed
// first so the comparison does not leak the length of the expected value.
func tokensEqual(provided, expected string) bool {
	if provided == "" || expected == "" {
		return false
	}
	a := sha256.Sum256([]byte(provided))
	b := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// sessionCookieValueFor returns hex(HMAC-SHA256(key=hubToken, msg="modalbox-session-v1")).
// The cookie is stateless: restarts keep browsers logged in, and rotating the
// hub token invalidates every previously issued cookie.
func sessionCookieValueFor(hubToken string) string {
	if hubToken == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(hubToken))
	mac.Write([]byte(sessionCookieMessage))
	return hex.EncodeToString(mac.Sum(nil))
}

// bearerValue extracts the credential from an "Authorization: Bearer <v>" header value.
func bearerValue(auth string) (string, bool) {
	auth = strings.TrimSpace(auth)
	parts := strings.SplitN(auth, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	v := strings.TrimSpace(parts[1])
	return v, v != ""
}

// hasHeaderCredential reports whether r presents the hub token via
// Authorization: Bearer or X-Modalbox-Auth.
func (s *Server) hasHeaderCredential(r *http.Request) bool {
	if s.hubToken == "" {
		return false
	}
	ok := false
	for _, auth := range r.Header.Values("Authorization") {
		if v, isBearer := bearerValue(auth); isBearer && tokensEqual(v, s.hubToken) {
			ok = true
		}
	}
	for _, v := range r.Header.Values("X-Modalbox-Auth") {
		if tokensEqual(strings.TrimSpace(v), s.hubToken) {
			ok = true
		}
	}
	return ok
}

// hasSessionCookie reports whether r carries a valid modalbox_session cookie.
func (s *Server) hasSessionCookie(r *http.Request) bool {
	if s.sessionCookieValue == "" {
		return false
	}
	ok := false
	for _, c := range r.Cookies() {
		if c.Name == SessionCookieName && tokensEqual(c.Value, s.sessionCookieValue) {
			ok = true
		}
	}
	return ok
}

// presentsHeaderCredential reports whether r attempts header authentication at
// all: a non-empty Authorization: Bearer value or X-Modalbox-Auth value,
// whether or not it is correct.
func presentsHeaderCredential(r *http.Request) bool {
	for _, auth := range r.Header.Values("Authorization") {
		if _, isBearer := bearerValue(auth); isBearer {
			return true
		}
	}
	for _, v := range r.Header.Values("X-Modalbox-Auth") {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// presentsSessionCookie reports whether r carries a non-empty modalbox_session
// cookie, whether or not it is valid.
func presentsSessionCookie(r *http.Request) bool {
	for _, c := range r.Cookies() {
		if c.Name == SessionCookieName && c.Value != "" {
			return true
		}
	}
	return false
}

// expireSessionCookie tells the browser to drop its modalbox_session cookie.
// Used when a remote box request carried an invalid one (e.g. after the hub
// token was rotated), so a stale cookie is not resent, and counted as a failed
// attempt, on every request.
func expireSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// authorizeHubRequest gates /api/v1/* (except health). The API accepts header
// credentials only, never the session cookie, so it cannot be driven by
// cross-site browser requests. It writes the error response and returns false
// when the request is refused.
//
// Remote requests that present a header credential go through the shared
// failed-attempt limiter: a blocked client gets 429 without its credential
// being evaluated, and a wrong credential counts as one failure.
func (s *Server) authorizeHubRequest(w http.ResponseWriter, r *http.Request, local bool) bool {
	if local {
		if s.hubToken == "" || s.hasHeaderCredential(r) {
			return true
		}
		writeUnauthorized(w)
		return false
	}
	if s.hubToken == "" {
		writeJSONError(w, http.StatusForbidden, remoteAccessNeedsTokenMsg)
		return false
	}
	if !presentsHeaderCredential(r) {
		writeUnauthorized(w)
		return false
	}
	key := clientKey(r)
	if d := s.authLimiter.blockedFor(key); d > 0 {
		writeTooManyAuthFailures(w, d)
		return false
	}
	if s.hasHeaderCredential(r) {
		return true
	}
	s.authLimiter.recordFailure(key)
	writeUnauthorized(w)
	return false
}

// authorizeBoxRequest gates box proxy routes. Local requests need no
// credentials. Remote requests need the hub token via header or a valid
// session cookie; unauthenticated browser navigations are sent to the login page.
//
// Remote requests that present a header credential or a session cookie go
// through the shared failed-attempt limiter (see authorizeHubRequest). A
// request presenting nothing is not a guess and is neither counted nor blocked.
func (s *Server) authorizeBoxRequest(w http.ResponseWriter, r *http.Request, local bool) bool {
	if local {
		return true
	}
	if s.hubToken == "" {
		writeJSONError(w, http.StatusForbidden, remoteAccessNeedsTokenMsg)
		return false
	}
	presentedCookie := presentsSessionCookie(r)
	if presentedCookie || presentsHeaderCredential(r) {
		key := clientKey(r)
		if d := s.authLimiter.blockedFor(key); d > 0 {
			// Do not expire the cookie here: blocked requests are not
			// evaluated, and clearing it would reveal that it was invalid.
			writeTooManyAuthFailures(w, d)
			return false
		}
		if s.hasHeaderCredential(r) || s.hasSessionCookie(r) {
			return true
		}
		s.authLimiter.recordFailure(key)
		if presentedCookie {
			expireSessionCookie(w, r)
		}
	}
	if wantsLoginRedirect(r) {
		target := LoginPath + "?next=" + url.QueryEscape(r.URL.RequestURI())
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusFound)
		return false
	}
	writeUnauthorized(w)
	return false
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeJSONError(w, http.StatusUnauthorized, "unauthorized")
}

// wantsLoginRedirect reports whether an unauthenticated request looks like a
// top-level browser navigation that should be redirected to the login page.
func wantsLoginRedirect(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if isWebSocketUpgrade(r) {
		return false
	}
	for _, accept := range r.Header.Values("Accept") {
		if strings.Contains(strings.ToLower(accept), "text/html") {
			return true
		}
	}
	return false
}

// sanitizeNext returns next if it is a same-origin relative path, otherwise "/".
func sanitizeNext(next string) string {
	if next == "" || len(next) > 4096 {
		return "/"
	}
	if next[0] != '/' {
		return "/"
	}
	if len(next) > 1 && (next[1] == '/' || next[1] == '\\') {
		return "/"
	}
	for i := 0; i < len(next); i++ {
		c := next[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "/"
		}
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return "/"
	}
	return next
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

var loginPageTmpl = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>modalbox login</title>
<style>
  :root { color-scheme: light dark; }
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; margin: 0; min-height: 100vh; display: flex; align-items: center; justify-content: center; background: Canvas; color: CanvasText; }
  form { width: min(360px, 90vw); padding: 24px; border: 1px solid rgba(127,127,127,.35); border-radius: 10px; }
  h1 { font-size: 1.15rem; margin: 0 0 8px; }
  p { font-size: .9rem; opacity: .8; margin: 0 0 16px; }
  label { display: block; font-size: .85rem; margin-bottom: 6px; }
  input[type=password] { width: 100%; box-sizing: border-box; padding: 8px 10px; font: inherit; border-radius: 6px; border: 1px solid rgba(127,127,127,.5); background: Field; color: FieldText; }
  button { margin-top: 14px; width: 100%; padding: 9px; font: inherit; border-radius: 6px; border: 0; background: #2f6fed; color: #fff; cursor: pointer; }
  .err { color: #d33; font-size: .85rem; margin: 0 0 12px; }
  code { font-size: .85em; }
</style>
</head>
<body>
<form method="post" action="{{.Action}}" autocomplete="off">
  <h1>modalbox</h1>
  <p>Enter the hub token to open this box. <code>modalbox serve</code> printed it when it was created; it is stored as <code>hub_token</code> in <code>~/.modalbox/config.toml</code> on the hub machine.</p>
  {{if .Error}}<div class="err" role="alert">{{.Error}}</div>{{end}}
  <label for="token">Hub token</label>
  <input id="token" name="token" type="password" required autofocus>
  <input type="hidden" name="next" value="{{.Next}}">
  <button type="submit">Sign in</button>
</form>
</body>
</html>
`))

type loginPageData struct {
	Action string
	Next   string
	Error  string
}

func renderLoginPage(w http.ResponseWriter, status int, next, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_ = loginPageTmpl.Execute(w, loginPageData{Action: LoginPath, Next: next, Error: errMsg})
}

// handleLogin serves GET/POST /__modalbox/login.
//
// Remote POSTs go through the shared failed-attempt limiter: a blocked client
// gets 429 without its token being compared, and a wrong token counts as one
// failure. Local requests are never limited; GET/HEAD always render.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.hubToken == "" {
		writeJSONError(w, http.StatusForbidden, remoteAccessNeedsTokenMsg)
		return
	}
	local := isLocalRequest(r)

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		renderLoginPage(w, http.StatusOK, sanitizeNext(r.URL.Query().Get("next")), "")

	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxLoginBodyBytes)
		if err := r.ParseForm(); err != nil {
			renderLoginPage(w, http.StatusBadRequest, "/", "Invalid login request.")
			return
		}
		next := sanitizeNext(r.PostForm.Get("next"))
		var key string
		if !local {
			key = clientKey(r)
			if d := s.authLimiter.blockedFor(key); d > 0 {
				secs := retryAfterSeconds(d)
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				renderLoginPage(w, http.StatusTooManyRequests, next,
					"Too many failed attempts. Try again in "+pluralSeconds(secs)+".")
				return
			}
		}
		if !tokensEqual(strings.TrimSpace(r.PostForm.Get("token")), s.hubToken) {
			if !local {
				s.authLimiter.recordFailure(key)
			}
			renderLoginPage(w, http.StatusUnauthorized, next, "Invalid token.")
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     SessionCookieName,
			Value:    s.sessionCookieValue,
			Path:     "/",
			MaxAge:   int(sessionCookieMaxAge / time.Second),
			HttpOnly: true,
			Secure:   requestIsHTTPS(r),
			SameSite: http.SameSiteLaxMode,
		})
		w.Header().Set("Location", next)
		w.WriteHeader(http.StatusSeeOther)

	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// stripSessionCookie removes modalbox_session from Cookie header values and
// returns the remaining cookies joined into one header value ("" if none remain).
func stripSessionCookie(values []string) string {
	var kept []string
	for _, v := range values {
		for _, part := range strings.Split(v, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			name := part
			if eq := strings.IndexByte(part, '='); eq >= 0 {
				name = part[:eq]
			}
			if strings.TrimSpace(name) == SessionCookieName {
				continue
			}
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "; ")
}
