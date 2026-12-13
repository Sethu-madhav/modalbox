package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	clientA = "100.64.0.7" // the address remoteRequest/postLogin forward for
	clientB = "100.64.0.8"
)

func newLimitedAuthServer(t *testing.T) (*Server, *capturedUpstream, *fakeClock) {
	t.Helper()
	srv, primary, _ := newAuthTestServer(t, testHubToken)
	clock := newFakeClock()
	srv.authLimiter = newAuthLimiter(authFailureLimit, authFailureWindow, authLimiterMaxEntries, clock.Now)
	return srv, primary, clock
}

func remoteFrom(method, target, client string) *http.Request {
	req := remoteRequest(method, target)
	req.Header.Set("X-Forwarded-For", client)
	return req
}

func loginFrom(srv *Server, client, token string) *httptest.ResponseRecorder {
	return postLogin(srv, url.Values{"token": {token}, "next": {"/m/app/"}}, func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", client)
	})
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
	if sc := rr.Header().Values("Set-Cookie"); len(sc) != 0 {
		t.Fatalf("%s: 429 must not set cookies, got %v", what, sc)
	}
}

func TestLoginRateLimited(t *testing.T) {
	srv, _, clock := newLimitedAuthServer(t)

	for i := 1; i <= authFailureLimit; i++ {
		if rr := loginFrom(srv, clientA, "wrong"); rr.Code != http.StatusUnauthorized {
			t.Fatalf("wrong login #%d: status=%d, want 401", i, rr.Code)
		}
	}
	rr := loginFrom(srv, clientA, "wrong")
	assertTooMany(t, "11th wrong login", rr, "60")
	body := rr.Body.String()
	if !strings.Contains(body, "Too many failed attempts. Try again in 60 seconds.") ||
		!strings.Contains(body, `name="token"`) || !strings.Contains(body, `value="/m/app/"`) {
		t.Fatalf("429 login page missing message/form/next:\n%s", body)
	}

	// The correct token from the blocked client is not evaluated.
	rr = loginFrom(srv, clientA, testHubToken)
	assertTooMany(t, "correct token while blocked", rr, "60")

	// A hostile next is still sanitised on the 429 page.
	rr = postLogin(srv, url.Values{"token": {"x"}, "next": {"//evil.example/"}}, nil)
	if rr.Code != http.StatusTooManyRequests || !strings.Contains(rr.Body.String(), `name="next" value="/"`) {
		t.Fatalf("429 page next not sanitised: status=%d\n%s", rr.Code, rr.Body.String())
	}

	// Another client is unaffected.
	rr = loginFrom(srv, clientB, testHubToken)
	if rr.Code != http.StatusSeeOther || len(rr.Result().Cookies()) != 1 {
		t.Fatalf("client B login while A blocked: status=%d cookies=%v, want 303 + cookie", rr.Code, rr.Result().Cookies())
	}

	// 429s do not extend the block: Retry-After counts down from the first failure.
	clock.Advance(30 * time.Second)
	assertTooMany(t, "halfway", loginFrom(srv, clientA, "wrong"), "30")
	clock.Advance(29*time.Second + 500*time.Millisecond)
	assertTooMany(t, "last half second", loginFrom(srv, clientA, testHubToken), "1")

	clock.Advance(500 * time.Millisecond)
	rr = loginFrom(srv, clientA, testHubToken)
	if rr.Code != http.StatusSeeOther || len(rr.Result().Cookies()) != 1 {
		t.Fatalf("client A after window: status=%d, want 303 + cookie", rr.Code)
	}
}

func TestLoginBadFormNotCounted(t *testing.T) {
	srv, _, _ := newLimitedAuthServer(t)
	huge := url.Values{"token": {"wrong"}, "pad": {strings.Repeat("a", 64<<10)}}
	for i := 0; i < 3*authFailureLimit; i++ {
		if rr := postLogin(srv, huge, nil); rr.Code != http.StatusBadRequest {
			t.Fatalf("oversized login #%d: status=%d, want 400", i, rr.Code)
		}
	}
	if n := srv.authLimiter.size(); n != 0 {
		t.Fatalf("unparseable login forms were counted: size=%d", n)
	}
}

func TestLocalRequestsNeverRateLimited(t *testing.T) {
	srv, _, _ := newLimitedAuthServer(t)
	localLogin := func(token string) *httptest.ResponseRecorder {
		form := url.Values{"token": {token}}
		req := httptest.NewRequest(http.MethodPost, "http://localhost:4321"+LoginPath, strings.NewReader(form.Encode()))
		req.RemoteAddr = "127.0.0.1:40000"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return serve(srv, req)
	}
	for i := 0; i < 5*authFailureLimit; i++ {
		if rr := localLogin("wrong"); rr.Code != http.StatusUnauthorized {
			t.Fatalf("local wrong login #%d: status=%d, want 401", i, rr.Code)
		}
		req := withBearer(newLocalRequest(http.MethodGet, "http://127.0.0.1:4321/api/v1/boxes", nil), "wrong")
		if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("local wrong bearer #%d: status=%d, want 401", i, rr.Code)
		}
	}
	if rr := localLogin(testHubToken); rr.Code != http.StatusSeeOther {
		t.Fatalf("local correct login: status=%d, want 303", rr.Code)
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
	srv, primary, _ := newLimitedAuthServer(t)
	const api = "http://hub.my-tailnet.ts.net/api/v1/boxes"
	const box = "http://hub.my-tailnet.ts.net/m/app/"

	// 10 failures spread over every channel.
	for i := 0; i < 4; i++ {
		if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), "wrong")); rr.Code != http.StatusUnauthorized {
			t.Fatalf("API wrong bearer: status=%d, want 401", rr.Code)
		}
	}
	for i := 0; i < 2; i++ {
		req := remoteRequest(http.MethodGet, box)
		req.Header.Set("X-Modalbox-Auth", "wrong")
		if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("box wrong X-Modalbox-Auth: status=%d, want 401", rr.Code)
		}
	}
	if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, box), "wrong")); rr.Code != http.StatusUnauthorized {
		t.Fatalf("box wrong bearer: status=%d, want 401", rr.Code)
	}
	for i := 0; i < 3; i++ {
		if rr := loginFrom(srv, clientA, "wrong"); rr.Code != http.StatusUnauthorized {
			t.Fatalf("wrong login: status=%d, want 401", rr.Code)
		}
	}
	if got := failuresFor(srv.authLimiter, clientA); got != authFailureLimit {
		t.Fatalf("failures = %d, want %d", got, authFailureLimit)
	}

	// Now every channel answers 429, even with the correct credential.
	rr := serve(srv, withBearer(remoteRequest(http.MethodGet, api), testHubToken))
	assertTooMany(t, "API correct bearer while blocked", rr, "60")
	if msg := decodeAPIError(t, rr); !strings.Contains(msg, "too many failed authentication attempts") {
		t.Fatalf("API 429 error = %q", msg)
	}
	assertTooMany(t, "API wrong bearer while blocked", serve(srv, withBearer(remoteRequest(http.MethodGet, api), "wrong")), "60")
	assertTooMany(t, "box correct bearer while blocked", serve(srv, withBearer(remoteRequest(http.MethodGet, box), testHubToken)), "60")
	cookieReq := remoteRequest(http.MethodGet, box)
	cookieReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: expectedSessionCookie(testHubToken)})
	assertTooMany(t, "box valid cookie while blocked", serve(srv, cookieReq), "60")
	assertTooMany(t, "login correct token while blocked", loginFrom(srv, clientA, testHubToken), "60")

	if got := failuresFor(srv.authLimiter, clientA); got != authFailureLimit {
		t.Fatalf("429s were counted: failures = %d, want %d", got, authFailureLimit)
	}
	if _, hits := primary.last(); hits != 0 {
		t.Fatalf("blocked requests reached the box: hits=%d", hits)
	}

	// Health stays open; other clients are unaffected.
	if rr := serve(srv, remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/api/v1/health")); rr.Code != http.StatusOK {
		t.Fatalf("health while blocked: status=%d, want 200", rr.Code)
	}
	if rr := serve(srv, withBearer(remoteFrom(http.MethodGet, api, clientB), testHubToken)); rr.Code != http.StatusOK {
		t.Fatalf("client B API: status=%d, want 200", rr.Code)
	}
}

func TestNoCredentialNeverCountedOrLimited(t *testing.T) {
	srv, _, _ := newLimitedAuthServer(t)
	for i := 0; i < 3*authFailureLimit; i++ {
		if rr := serve(srv, remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/api/v1/boxes")); rr.Code != http.StatusUnauthorized {
			t.Fatalf("API no credential #%d: status=%d, want 401", i, rr.Code)
		}
		req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
		req.Header.Set("Accept", "text/html")
		if rr := serve(srv, req); rr.Code != http.StatusFound {
			t.Fatalf("box browser no credential #%d: status=%d, want 302", i, rr.Code)
		} else if sc := rr.Header().Values("Set-Cookie"); len(sc) != 0 {
			t.Fatalf("302 without a cookie must not set one: %v", sc)
		}
		if rr := serve(srv, remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")); rr.Code != http.StatusUnauthorized {
			t.Fatalf("box no credential #%d: status=%d, want 401", i, rr.Code)
		}
		// Non-hub-token schemes and empty values are not guesses either.
		req = remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
		req.SetBasicAuth("x", "y")
		req.Header.Set("X-Modalbox-Auth", "  ")
		if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("box basic auth #%d: status=%d, want 401", i, rr.Code)
		}
	}
	if n := srv.authLimiter.size(); n != 0 {
		t.Fatalf("credential-less requests were counted: size=%d", n)
	}
}

func TestNoHubTokenBypassesLimiter(t *testing.T) {
	srv, _, _ := newAuthTestServer(t, "")
	for i := 0; i < 3*authFailureLimit; i++ {
		if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/"), "x")); rr.Code != http.StatusForbidden {
			t.Fatalf("no hub token box: status=%d, want 403", rr.Code)
		}
		if rr := loginFrom(srv, clientA, "x"); rr.Code != http.StatusForbidden {
			t.Fatalf("no hub token login: status=%d, want 403", rr.Code)
		}
	}
	if n := srv.authLimiter.size(); n != 0 {
		t.Fatalf("limiter used without a hub token: size=%d", n)
	}
}

func TestInvalidSessionCookieCountedAndExpired(t *testing.T) {
	srv, primary, _ := newLimitedAuthServer(t)
	stale := &http.Cookie{Name: SessionCookieName, Value: expectedSessionCookie("rotated-old-token")}

	checkExpired := func(what string, rr *httptest.ResponseRecorder, wantSecure bool) {
		t.Helper()
		cookies := rr.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("%s: cookies = %v, want one expiring cookie", what, cookies)
		}
		c := cookies[0]
		if c.Name != SessionCookieName || c.Value != "" || c.MaxAge >= 0 || c.Path != "/" ||
			!c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure != wantSecure {
			t.Fatalf("%s: expiring cookie = %+v (raw %q)", what, c, rr.Header().Get("Set-Cookie"))
		}
	}

	// Browser navigation: 302 to login plus cookie expiry; counted once.
	req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/page")
	req.Header.Set("Accept", "text/html")
	req.AddCookie(stale)
	rr := serve(srv, req)
	if rr.Code != http.StatusFound || !strings.HasPrefix(rr.Header().Get("Location"), LoginPath+"?next=") {
		t.Fatalf("stale cookie navigation: status=%d Location=%q, want 302 to login", rr.Code, rr.Header().Get("Location"))
	}
	checkExpired("302", rr, false)
	if got := failuresFor(srv.authLimiter, clientA); got != 1 {
		t.Fatalf("failures after one stale-cookie request = %d, want 1", got)
	}

	// Non-navigation: 401, cookie expired, Secure over HTTPS. Header + cookie
	// both wrong still counts only once.
	req = remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/x")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Authorization", "Bearer wrong")
	req.AddCookie(stale)
	rr = serve(srv, req)
	if rr.Code != http.StatusUnauthorized || rr.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("stale cookie XHR: status=%d, want 401 with WWW-Authenticate", rr.Code)
	}
	checkExpired("401 https", rr, true)
	if got := failuresFor(srv.authLimiter, clientA); got != 2 {
		t.Fatalf("failures = %d, want 2", got)
	}

	// A wrong header without a cookie does not emit a cookie (third failure).
	rr = serve(srv, withBearer(remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/"), "wrong"))
	if sc := rr.Header().Values("Set-Cookie"); rr.Code != http.StatusUnauthorized || len(sc) != 0 {
		t.Fatalf("wrong bearer only: status=%d Set-Cookie=%v, want 401 and no cookie", rr.Code, sc)
	}

	for i := 4; i <= authFailureLimit; i++ {
		req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
		req.AddCookie(stale)
		if rr := serve(srv, req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("stale cookie #%d: status=%d, want 401", i, rr.Code)
		}
	}

	// Blocked: 429, and the stale cookie is NOT cleared (that would reveal it is invalid).
	req = remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
	req.Header.Set("Accept", "text/html")
	req.AddCookie(stale)
	assertTooMany(t, "stale cookie while blocked", serve(srv, req), "60")

	if _, hits := primary.last(); hits != 0 {
		t.Fatalf("invalid cookies reached the box: hits=%d", hits)
	}
}

func TestValidCredentialsAddNoFailures(t *testing.T) {
	srv, _, _ := newLimitedAuthServer(t)
	cookie := &http.Cookie{Name: SessionCookieName, Value: expectedSessionCookie(testHubToken)}
	for i := 0; i < 3*authFailureLimit; i++ {
		if rr := serve(srv, withBearer(remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/api/v1/boxes"), testHubToken)); rr.Code != http.StatusOK {
			t.Fatalf("API valid bearer: status=%d", rr.Code)
		}
		req := remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
		req.AddCookie(cookie)
		if rr := serve(srv, req); rr.Code != http.StatusOK {
			t.Fatalf("box valid cookie: status=%d", rr.Code)
		}
		if sc := serve(srv, req.Clone(req.Context())).Header().Values("Set-Cookie"); len(sc) != 0 {
			t.Fatalf("valid cookie must not be expired: %v", sc)
		}
		req = remoteRequest(http.MethodGet, "http://hub.my-tailnet.ts.net/m/app/")
		req.Header.Set("X-Modalbox-Auth", testHubToken)
		if rr := serve(srv, req); rr.Code != http.StatusOK {
			t.Fatalf("box valid X-Modalbox-Auth: status=%d", rr.Code)
		}
	}
	if n := srv.authLimiter.size(); n != 0 {
		t.Fatalf("valid credentials were counted: size=%d", n)
	}

	// A success does not reset earlier failures.
	for i := 0; i < authFailureLimit-1; i++ {
		loginFrom(srv, clientA, "wrong")
	}
	if rr := loginFrom(srv, clientA, testHubToken); rr.Code != http.StatusSeeOther {
		t.Fatalf("correct login below the limit: status=%d, want 303", rr.Code)
	}
	if rr := loginFrom(srv, clientA, "wrong"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("10th failure: status=%d, want 401", rr.Code)
	}
	if rr := loginFrom(srv, clientA, testHubToken); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("after 10 failures with a success in between: status=%d, want 429", rr.Code)
	}
}

func TestLoginPageRendersForBlockedClient(t *testing.T) {
	srv, _, _ := newLimitedAuthServer(t)
	for i := 0; i < authFailureLimit; i++ {
		loginFrom(srv, clientA, "wrong")
	}
	if d := srv.authLimiter.blockedFor(clientA); d <= 0 {
		t.Fatal("client A should be blocked")
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rr := serve(srv, remoteRequest(method, "http://hub.my-tailnet.ts.net"+LoginPath+"?next=%2Fm%2Fapp%2F"))
		if rr.Code != http.StatusOK || rr.Header().Get("Retry-After") != "" {
			t.Fatalf("%s login page while blocked: status=%d Retry-After=%q, want 200", method, rr.Code, rr.Header().Get("Retry-After"))
		}
		if method == http.MethodGet && !strings.Contains(rr.Body.String(), `name="token"`) {
			t.Fatalf("login page missing form:\n%s", rr.Body.String())
		}
	}
}

func TestDirectRemoteClientCannotForgeFreshBuckets(t *testing.T) {
	srv, _, _ := newLimitedAuthServer(t)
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
