package proxy

import (
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// authFailureLimit is how many failed hub-token attempts one client may
	// make within authFailureWindow before it is blocked until the window ends.
	authFailureLimit = 10
	// authFailureWindow is the fixed window over which failures are counted.
	authFailureWindow = time.Minute
	// authLimiterMaxEntries caps the number of clients tracked at once.
	authLimiterMaxEntries = 4096

	// unknownClientKey is the shared bucket for requests whose client address
	// cannot be parsed. Raw request text is never used as a key.
	unknownClientKey = "unknown"
)

// authLimiter counts failed hub-token attempts per client in fixed windows.
//
// The first failure opens a window of length window for that client. Once the
// client has limit failures in the window it is blocked until the window ends;
// then the entry expires and the client starts afresh. A successful attempt
// does not reset the count, so a legitimate user sharing an address with an
// attacker cannot keep clearing the attacker's counter.
//
// Entries exist only for clients with at least one failure in a live window.
// Expired entries are removed lazily (on lookup, and in a sweep when the map is
// full); there is no background goroutine. Memory is bounded by maxEntries.
type authLimiter struct {
	mu         sync.Mutex
	limit      int
	window     time.Duration
	maxEntries int
	now        func() time.Time
	entries    map[string]authLimiterEntry
}

type authLimiterEntry struct {
	windowEnd time.Time
	failures  int
}

func newAuthLimiter(limit int, window time.Duration, maxEntries int, now func() time.Time) *authLimiter {
	if limit < 1 {
		limit = 1
	}
	if maxEntries < 1 {
		maxEntries = 1
	}
	if now == nil {
		now = time.Now
	}
	return &authLimiter{
		limit:      limit,
		window:     window,
		maxEntries: maxEntries,
		now:        now,
		entries:    make(map[string]authLimiterEntry),
	}
}

// blockedFor returns how long key remains blocked, or 0 when it is not
// blocked. A nil limiter never blocks.
func (l *authLimiter) blockedFor(key string) time.Duration {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	if !ok {
		return 0
	}
	now := l.now()
	if !now.Before(e.windowEnd) {
		delete(l.entries, key)
		return 0
	}
	if e.failures < l.limit {
		return 0
	}
	return e.windowEnd.Sub(now)
}

// recordFailure counts one failed attempt for key. A nil limiter is a no-op.
func (l *authLimiter) recordFailure(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if e, ok := l.entries[key]; ok {
		if now.Before(e.windowEnd) {
			e.failures++
			l.entries[key] = e
			return
		}
		delete(l.entries, key)
	}
	if len(l.entries) >= l.maxEntries {
		for k, e := range l.entries {
			if !now.Before(e.windowEnd) {
				delete(l.entries, k)
			}
		}
		// Still full: evict one arbitrary entry so a new client is never
		// refused or merged with others because other clients failed.
		for k := range l.entries {
			if len(l.entries) < l.maxEntries {
				break
			}
			delete(l.entries, k)
		}
	}
	l.entries[key] = authLimiterEntry{windowEnd: now.Add(l.window), failures: 1}
}

// size returns the number of tracked clients (for tests).
func (l *authLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// retryAfterSeconds converts a remaining block into whole seconds, rounded up,
// minimum 1.
func retryAfterSeconds(d time.Duration) int {
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs
}

// clientKey identifies the client a request is counted against.
//
// The TCP peer is used, except when it is loopback: then a reverse proxy on
// this machine (Tailscale Serve, nginx, Caddy) is speaking for a remote client
// and the client address that proxy reported is used instead. That is the LAST
// comma-separated entry of the LAST X-Forwarded-For header value: each proxy
// appends the address it received the connection from, so the rightmost entry
// was written by the proxy nearest to us, while every earlier entry arrived
// from the client and can be forged at will. X-Real-Ip is the fallback. A
// non-loopback peer is a direct client, so its forwarding headers are ignored
// entirely (otherwise it could claim a fresh address on every request).
//
// The result is normalised (see normalizeClientAddr) and never contains raw
// request text.
func clientKey(r *http.Request) string {
	peer, ok := parseLooseAddr(hostFromRemoteAddr(r.RemoteAddr))
	if !ok {
		return unknownClientKey
	}
	if peer.Unmap().IsLoopback() {
		if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
			last := vals[len(vals)-1]
			if i := strings.LastIndexByte(last, ','); i >= 0 {
				last = last[i+1:]
			}
			if a, ok := parseLooseAddr(last); ok {
				return normalizeClientAddr(a)
			}
		}
		if vals := r.Header.Values("X-Real-Ip"); len(vals) > 0 {
			if a, ok := parseLooseAddr(vals[len(vals)-1]); ok {
				return normalizeClientAddr(a)
			}
		}
	}
	return normalizeClientAddr(peer)
}

// parseLooseAddr parses an IP address that may carry a port, brackets, an IPv6
// zone, or surrounding whitespace.
func parseLooseAddr(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return netip.Addr{}, false
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr(), true
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return a, true
}

// normalizeClientAddr drops any zone, maps IPv4-mapped IPv6 to IPv4, and masks
// IPv6 to its /64 (a single host typically owns a whole /64, so per-address
// buckets would be trivially sidestepped).
func normalizeClientAddr(a netip.Addr) string {
	a = a.WithZone("").Unmap()
	if a.Is4() {
		return a.String()
	}
	if a.Is6() {
		if p, err := a.Prefix(64); err == nil {
			return p.String()
		}
	}
	return unknownClientKey
}

// writeTooManyAuthFailures writes the 429 JSON response for API and box routes.
func writeTooManyAuthFailures(w http.ResponseWriter, retryAfter time.Duration) {
	secs := retryAfterSeconds(retryAfter)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	w.Header().Set("Cache-Control", "no-store")
	writeJSONError(w, http.StatusTooManyRequests, "too many failed authentication attempts; try again in "+pluralSeconds(secs))
}

func pluralSeconds(n int) string {
	if n == 1 {
		return "1 second"
	}
	return strconv.Itoa(n) + " seconds"
}
