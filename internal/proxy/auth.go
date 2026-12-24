package proxy

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

const (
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
// The loopback check alone is not enough: reverse proxies on this machine
// (Tailscale Serve, nginx, Caddy) connect to the listener from 127.0.0.1 on
// behalf of remote clients. Those proxies add forwarding headers that a
// remote client cannot strip, so the presence of any of them downgrades a
// loopback connection to remote. The Host check stops DNS rebinding: a web
// page on an attacker domain that resolves to 127.0.0.1 still sends its own
// domain as Host.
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

// authorizeHubRequest gates /api/v1/* (except health). It accepts header
// credentials only, writes the error response and returns false when the
// request is refused.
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

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeJSONError(w, http.StatusUnauthorized, "unauthorized")
}
