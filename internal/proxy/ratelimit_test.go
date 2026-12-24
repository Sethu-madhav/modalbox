package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func failuresFor(l *authLimiter, key string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.entries[key].failures
}

// ---- limiter unit tests ----

func TestAuthLimiterBlocksAtLimitAndUnblocksAtWindowEnd(t *testing.T) {
	clock := newFakeClock()
	l := newAuthLimiter(3, time.Minute, 16, clock.Now)

	if d := l.blockedFor("a"); d != 0 {
		t.Fatalf("fresh key blocked for %v", d)
	}
	l.recordFailure("a")
	clock.Advance(10 * time.Second)
	l.recordFailure("a")
	if d := l.blockedFor("a"); d != 0 {
		t.Fatalf("blocked after 2 of 3 failures: %v", d)
	}
	clock.Advance(10 * time.Second)
	l.recordFailure("a") // third failure, 20s into the window
	if d := l.blockedFor("a"); d != 40*time.Second {
		t.Fatalf("blockedFor at limit = %v, want 40s (window opened at the first failure)", d)
	}
	if d := l.blockedFor("b"); d != 0 {
		t.Fatalf("other key blocked: %v", d)
	}

	clock.Advance(39*time.Second + 500*time.Millisecond)
	if d := l.blockedFor("a"); d != 500*time.Millisecond {
		t.Fatalf("blockedFor near end = %v, want 500ms", d)
	}
	clock.Advance(500 * time.Millisecond) // exactly at window end
	if d := l.blockedFor("a"); d != 0 {
		t.Fatalf("still blocked at window end: %v", d)
	}
	if n := l.size(); n != 0 {
		t.Fatalf("expired entry not deleted on lookup: size=%d", n)
	}

	// A new window starts from scratch.
	l.recordFailure("a")
	if got := failuresFor(l, "a"); got != 1 {
		t.Fatalf("failures in new window = %d, want 1", got)
	}
}

func TestAuthLimiterFailuresExpireWithWindow(t *testing.T) {
	clock := newFakeClock()
	l := newAuthLimiter(3, time.Minute, 16, clock.Now)
	l.recordFailure("a")
	l.recordFailure("a")
	clock.Advance(time.Minute)
	l.recordFailure("a") // previous window is over: counts as the first of a new one
	if d := l.blockedFor("a"); d != 0 {
		t.Fatalf("failures from an expired window still count: blocked %v", d)
	}
	if got := failuresFor(l, "a"); got != 1 {
		t.Fatalf("failures = %d, want 1", got)
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want int
	}{
		{0, 1},
		{-time.Second, 1},
		{time.Nanosecond, 1},
		{999 * time.Millisecond, 1},
		{time.Second, 1},
		{time.Second + time.Nanosecond, 2},
		{59*time.Second + time.Millisecond, 60},
		{time.Minute, 60},
	} {
		if got := retryAfterSeconds(tc.d); got != tc.want {
			t.Errorf("retryAfterSeconds(%v) = %d, want %d", tc.d, got, tc.want)
		}
	}
}

func TestAuthLimiterSweepsExpiredEntriesWhenFull(t *testing.T) {
	clock := newFakeClock()
	l := newAuthLimiter(3, time.Minute, 3, clock.Now)
	l.recordFailure("a")
	l.recordFailure("b")
	clock.Advance(30 * time.Second)
	l.recordFailure("c")
	clock.Advance(30 * time.Second) // a and b expired, c live
	l.recordFailure("d")
	if n := l.size(); n != 2 {
		t.Fatalf("size after sweep = %d, want 2 (c, d)", n)
	}
	l.mu.Lock()
	_, hasA := l.entries["a"]
	_, hasB := l.entries["b"]
	_, hasC := l.entries["c"]
	_, hasD := l.entries["d"]
	l.mu.Unlock()
	if hasA || hasB || !hasC || !hasD {
		t.Fatalf("entries a=%v b=%v c=%v d=%v, want only c and d", hasA, hasB, hasC, hasD)
	}
}

func TestAuthLimiterCapAndNewKeyWhenFull(t *testing.T) {
	clock := newFakeClock()
	const maxEntries = 8
	l := newAuthLimiter(2, time.Minute, maxEntries, clock.Now)
	for i := 0; i < 1000; i++ {
		l.recordFailure(fmt.Sprintf("k%d", i))
		if n := l.size(); n > maxEntries {
			t.Fatalf("size = %d after %d keys, exceeds cap %d", n, i+1, maxEntries)
		}
	}
	if n := l.size(); n != maxEntries {
		t.Fatalf("size = %d, want %d", n, maxEntries)
	}
	// The map is full of live entries; a new client is still tracked on its own.
	l.recordFailure("new")
	if d := l.blockedFor("new"); d != 0 {
		t.Fatalf("new key blocked after one failure: %v", d)
	}
	l.recordFailure("new")
	if d := l.blockedFor("new"); d <= 0 {
		t.Fatal("new key not blocked at the limit while the map was full")
	}
	if n := l.size(); n > maxEntries {
		t.Fatalf("size = %d exceeds cap", n)
	}
}

func TestAuthLimiterConcurrent(t *testing.T) {
	clock := newFakeClock()
	l := newAuthLimiter(authFailureLimit, time.Minute, 64, clock.Now)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				key := fmt.Sprintf("k%d", (g*7+i)%100)
				l.blockedFor(key)
				l.recordFailure(key)
				if i%50 == 0 {
					clock.Advance(time.Second)
				}
			}
		}(g)
	}
	wg.Wait()
	if n := l.size(); n > 64 {
		t.Fatalf("size = %d exceeds cap", n)
	}
	// Single shared key: every failure is counted exactly once.
	shared := newAuthLimiter(1000, time.Hour, 4, newFakeClock().Now)
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				shared.recordFailure("x")
			}
		}()
	}
	wg.Wait()
	if got := failuresFor(shared, "x"); got != 500 {
		t.Fatalf("concurrent failures = %d, want 500", got)
	}
}

func TestNilAuthLimiterIsNoop(t *testing.T) {
	var l *authLimiter
	l.recordFailure("a")
	if d := l.blockedFor("a"); d != 0 {
		t.Fatalf("nil limiter blocked: %v", d)
	}
}

// ---- client key ----

func TestClientKey(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		xff        []string
		realIP     []string
		want       string
	}{
		{name: "direct peer", remoteAddr: "203.0.113.5:1234", want: "203.0.113.5"},
		{name: "direct peer ignores forged XFF", remoteAddr: "203.0.113.5:1234", xff: []string{"1.2.3.4"}, want: "203.0.113.5"},
		{name: "direct peer ignores forged X-Real-Ip", remoteAddr: "203.0.113.5:1234", realIP: []string{"1.2.3.4"}, want: "203.0.113.5"},
		{name: "loopback no headers", remoteAddr: "127.0.0.1:40000", want: "127.0.0.1"},
		{name: "loopback single XFF", remoteAddr: "127.0.0.1:40000", xff: []string{"100.64.0.7"}, want: "100.64.0.7"},
		{name: "loopback rightmost XFF entry", remoteAddr: "127.0.0.1:40000", xff: []string{"1.1.1.1, 2.2.2.2,100.64.0.7"}, want: "100.64.0.7"},
		{name: "loopback last XFF header", remoteAddr: "127.0.0.1:40000", xff: []string{"9.9.9.9", "8.8.8.8, 100.64.0.9"}, want: "100.64.0.9"},
		{name: "loopback v6 peer uses XFF", remoteAddr: "[::1]:40000", xff: []string{"100.64.0.7"}, want: "100.64.0.7"},
		{name: "XFF entry with port", remoteAddr: "127.0.0.1:40000", xff: []string{"100.64.0.7:5555"}, want: "100.64.0.7"},
		{name: "XFF bracketed v6 with port", remoteAddr: "127.0.0.1:40000", xff: []string{"[2001:db8:1:2::9]:443"}, want: "2001:db8:1:2::/64"},
		{name: "X-Real-Ip fallback when no XFF", remoteAddr: "127.0.0.1:40000", realIP: []string{"100.64.0.3"}, want: "100.64.0.3"},
		{name: "X-Real-Ip fallback when XFF garbage", remoteAddr: "127.0.0.1:40000", xff: []string{"not-an-ip"}, realIP: []string{"100.64.0.3"}, want: "100.64.0.3"},
		{name: "rightmost XFF garbage does not fall back to earlier entries", remoteAddr: "127.0.0.1:40000", xff: []string{"100.64.0.7, junk"}, want: "127.0.0.1"},
		{name: "all forwarding garbage uses peer", remoteAddr: "127.0.0.1:40000", xff: []string{strings.Repeat("x", 5000)}, realIP: []string{"<script>"}, want: "127.0.0.1"},
		{name: "empty XFF uses peer", remoteAddr: "127.0.0.1:40000", xff: []string{""}, want: "127.0.0.1"},
		{name: "unparseable peer", remoteAddr: "garbage", xff: []string{"100.64.0.7"}, want: unknownClientKey},
		{name: "empty peer", remoteAddr: "", want: unknownClientKey},
		{name: "IPv4-mapped peer", remoteAddr: "[::ffff:203.0.113.5]:80", want: "203.0.113.5"},
		{name: "IPv4-mapped XFF", remoteAddr: "127.0.0.1:40000", xff: []string{"::ffff:100.64.0.7"}, want: "100.64.0.7"},
		{name: "IPv4-mapped loopback peer uses XFF", remoteAddr: "[::ffff:127.0.0.1]:40000", xff: []string{"100.64.0.7"}, want: "100.64.0.7"},
		{name: "IPv6 peer masked to /64", remoteAddr: "[2001:db8:1:2:aaaa:bbbb:cccc:dddd]:80", want: "2001:db8:1:2::/64"},
		{name: "IPv6 same /64 same key", remoteAddr: "[2001:db8:1:2::1]:80", want: "2001:db8:1:2::/64"},
		{name: "IPv6 other /64", remoteAddr: "[2001:db8:1:3::1]:80", want: "2001:db8:1:3::/64"},
		{name: "IPv6 loopback peer", remoteAddr: "[::1]:80", want: "::/64"},
		{name: "zone stripped from peer", remoteAddr: "[fe80::1%en0]:5000", want: "fe80::/64"},
		{name: "zone stripped from XFF", remoteAddr: "127.0.0.1:40000", xff: []string{"fe80::1%eth0"}, want: "fe80::/64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://hub.example/", nil)
			req.RemoteAddr = tc.remoteAddr
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			for _, v := range tc.realIP {
				req.Header.Add("X-Real-Ip", v)
			}
			if got := clientKey(req); got != tc.want {
				t.Fatalf("clientKey = %q, want %q", got, tc.want)
			}
		})
	}
}

// ---- handler-level tests ----

const (
	clientA = "100.64.0.7" // the address remoteRequest forwards for
	clientB = "100.64.0.8"
)

func newLimitedAuthServer(t *testing.T) (*Server, *fakeClock) {
	t.Helper()
	srv := newAuthTestServer(t, testHubToken)
	clock := newFakeClock()
	srv.authLimiter = newAuthLimiter(authFailureLimit, authFailureWindow, authLimiterMaxEntries, clock.Now)
	return srv, clock
}

func remoteFrom(method, target, client string) *http.Request {
	req := remoteRequest(method, target)
	req.Header.Set("X-Forwarded-For", client)
	return req
}

func withBearer(r *http.Request, token string) *http.Request {
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func assertTooMany(t *testing.T, what string, rr *httptest.ResponseRecorder, wantRetry string) {
	t.Helper()
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("%s: status=%d, want 429 (body=%s)", what, rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Retry-After"); got != wantRetry {
		t.Fatalf("%s: Retry-After = %q, want %q", what, got, wantRetry)
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("%s: Cache-Control = %q, want no-store", what, got)
	}
}

func TestLocalRequestsNeverRateLimited(t *testing.T) {
	srv, _ := newLimitedAuthServer(t)
	for i := 0; i < 5*authFailureLimit; i++ {
		req := withBearer(newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil), "wrong")
		if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("local wrong bearer #%d: status=%d, want 401", i, rr.Code)
		}
	}
	req := withBearer(newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil), testHubToken)
	if rr := serve(srv, req); rr.Code != http.StatusOK {
		t.Fatalf("local correct bearer: status=%d, want 200", rr.Code)
	}
	if n := srv.authLimiter.size(); n != 0 {
		t.Fatalf("local requests touched the limiter: size=%d", n)
	}
}

func TestHeaderCredentialFailuresShareLimit(t *testing.T) {
	srv, clock := newLimitedAuthServer(t)
	const api = "http://hub.my-tailnet.ts.net/api/v1/boxes"

	// 10 failures spread across Authorization: Bearer and X-Modalbox-Auth.
	for i := 0; i < 6; i++ {
		if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), "wrong")); rr.Code != http.StatusUnauthorized {
			t.Fatalf("API wrong bearer: status=%d, want 401", rr.Code)
		}
	}
	for i := 0; i < 4; i++ {
		req := remoteRequest(http.MethodGet, api)
		req.Header.Set("X-Modalbox-Auth", "wrong")
		if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("API wrong X-Modalbox-Auth: status=%d, want 401", rr.Code)
		}
	}
	if got := failuresFor(srv.authLimiter, clientA); got != authFailureLimit {
		t.Fatalf("failures = %d, want %d", got, authFailureLimit)
	}

	// Now requests answer 429, even with the correct credential.
	rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), testHubToken))
	assertTooMany(t, "API correct bearer while blocked", rr, "60")
	if msg := decodeAPIError(t, rr); !strings.Contains(msg, "too many failed authentication attempts") {
		t.Fatalf("API 429 error = %q", msg)
	}
	assertTooMany(t, "API wrong bearer while blocked", serve(srv, withBearer(remoteRequest(http.MethodGet, api), "wrong")), "60")

	if got := failuresFor(srv.authLimiter, clientA); got != authFailureLimit {
		t.Fatalf("429s were counted: failures = %d, want %d", got, authFailureLimit)
	}

	// Health stays open; other clients are unaffected.
	if rr := serve(srv, remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/api/v1/health")); rr.Code != http.StatusOK {
		t.Fatalf("health while blocked: status=%d, want 200", rr.Code)
	}
	if rr := serve(srv, withBearer(remoteFrom(http.MethodGet, api, clientB), testHubToken)); rr.Code != http.StatusOK {
		t.Fatalf("client B API: status=%d, want 200", rr.Code)
	}

	// 429s do not extend the block: Retry-After counts down from the first failure.
	clock.Advance(30 * time.Second)
	assertTooMany(t, "halfway", serve(srv, withBearer(remoteRequest(http.MethodGet, api), "wrong")), "30")
	clock.Advance(29*time.Second + 500*time.Millisecond)
	assertTooMany(t, "last half second", serve(srv, withBearer(remoteRequest(http.MethodGet, api), testHubToken)), "1")

	clock.Advance(500 * time.Millisecond)
	if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), testHubToken)); rr.Code != http.StatusOK {
		t.Fatalf("client A after window: status=%d, want 200", rr.Code)
	}
}

func TestNoCredentialNeverCountedOrLimited(t *testing.T) {
	srv, _ := newLimitedAuthServer(t)
	const api = "http://hub.my-tailnet.ts.net/api/v1/boxes"
	for i := 0; i < 3*authFailureLimit; i++ {
		if rr := serve(srv, remoteRequest(http.MethodGet, api)); rr.Code != http.StatusUnauthorized {
			t.Fatalf("API no credential #%d: status=%d, want 401", i, rr.Code)
		}
		// Non-hub-token schemes and empty values are not guesses either.
		req := remoteRequest(http.MethodGet, api)
		req.SetBasicAuth("x", "y")
		req.Header.Set("X-Modalbox-Auth", "  ")
		if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("API basic auth #%d: status=%d, want 401", i, rr.Code)
		}
	}
	if n := srv.authLimiter.size(); n != 0 {
		t.Fatalf("credential-less requests were counted: size=%d", n)
	}
}

func TestNoHubTokenBypassesLimiter(t *testing.T) {
	srv := newAuthTestServer(t, "")
	for i := 0; i < 3*authFailureLimit; i++ {
		if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/api/v1/boxes"), "x")); rr.Code != http.StatusForbidden {
			t.Fatalf("no hub token API: status=%d, want 403", rr.Code)
		}
	}
	if n := srv.authLimiter.size(); n != 0 {
		t.Fatalf("limiter used without a hub token: size=%d", n)
	}
}

func TestValidCredentialsAddNoFailures(t *testing.T) {
	srv, _ := newLimitedAuthServer(t)
	const api = "http://hub.my-tailnet.ts.net/api/v1/boxes"
	for i := 0; i < 3*authFailureLimit; i++ {
		if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), testHubToken)); rr.Code != http.StatusOK {
			t.Fatalf("API valid bearer: status=%d", rr.Code)
		}
		req := remoteRequest(http.MethodGet, api)
		req.Header.Set("X-Modalbox-Auth", testHubToken)
		if rr := serve(srv, req); rr.Code != http.StatusOK {
			t.Fatalf("API valid X-Modalbox-Auth: status=%d", rr.Code)
		}
	}
	if n := srv.authLimiter.size(); n != 0 {
		t.Fatalf("valid credentials were counted: size=%d", n)
	}

	// A success does not reset earlier failures.
	for i := 0; i < authFailureLimit-1; i++ {
		serve(srv, withBearer(remoteRequest(http.MethodGet, api), "wrong"))
	}
	if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), testHubToken)); rr.Code != http.StatusOK {
		t.Fatalf("correct bearer below the limit: status=%d, want 200", rr.Code)
	}
	if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), "wrong")); rr.Code != http.StatusUnauthorized {
		t.Fatalf("10th failure: status=%d, want 401", rr.Code)
	}
	if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), testHubToken)); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("after 10 failures with a success in between: status=%d, want 429", rr.Code)
	}
}

func TestDirectRemoteClientCannotForgeFreshBuckets(t *testing.T) {
	srv, _ := newLimitedAuthServer(t)
	for i := 0; i < authFailureLimit; i++ {
		req := withBearer(httptest.NewRequest(http.MethodGet, "http://hub.example/api/v1/boxes", nil), "wrong")
		req.RemoteAddr = "203.0.113.5:" + strconv.Itoa(40000+i)
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("10.0.0.%d", i))
		if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("direct wrong bearer #%d: status=%d, want 401", i, rr.Code)
		}
	}
	req := withBearer(httptest.NewRequest(http.MethodGet, "http://hub.example/api/v1/boxes", nil), testHubToken)
	req.RemoteAddr = "203.0.113.5:50000"
	req.Header.Set("X-Forwarded-For", "10.0.0.99")
	assertTooMany(t, "direct client with forged XFF", serve(srv, req), "60")
}
