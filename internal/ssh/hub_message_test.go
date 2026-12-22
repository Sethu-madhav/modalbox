package ssh

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRefusedHandshakeShowsTheServersError(t *testing.T) {
	jsonBody := func(msg string) string {
		b, err := json.Marshal(map[string]string{"error": msg})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	const token = "s3cret-hub-token"
	for name, tc := range map[string]struct {
		body string
		want string // start of the error
		not  []string
	}{
		"error":         {body: jsonBody(`wake box "gpu": no capacity`), want: `wake box "gpu": no capacity (dial ssh websocket`},
		"long error":    {body: jsonBody("wake failed: " + strings.Repeat("é\"<", 2000)), want: "wake failed: é\"<é\"<"},
		"control chars": {body: jsonBody("a\x1b[31mred\x07\r\nline\u202e2"), want: "a[31mred line2 (dial", not: []string{"\x1b", "\x07", "\n", "\u202e"}},
		"credentials": {body: jsonBody("token " + token + " ak-abcdefghij1234 Bearer xyz http://u:pw@h/"), want: "token [redacted] [redacted] [redacted] http[redacted]h/ (dial",
			not: []string{token, "ak-abc", "xyz", "pw"}},
		"not json": {body: "<html>Bad Gateway</html>", want: "dial ssh websocket", not: []string{"html"}},
		"empty":    {want: "dial ssh websocket"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			url := "ws://user:hunter2@" + strings.TrimPrefix(srv.URL, "http://")
			err := RunWSBridgeURL(context.Background(), url, token, strings.NewReader(""), io.Discard, io.Discard)
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) || !strings.Contains(err.Error(), "502") || len(err.Error()) > 1500 {
				t.Fatalf("error = %q", err)
			}
			for _, not := range append(tc.not, "hunter2") {
				if strings.Contains(err.Error(), not) {
					t.Errorf("error has %q: %q", not, err)
				}
			}
		})
	}
}

func TestJSONErrorCutOffAnywhere(t *testing.T) {
	full := `{"error":"a \u003cb\u003e \ud83d\ude00 \"q\" é end"}`
	for n := len(`{"error":"a `); n < len(full)-1; n++ {
		if got := jsonError(full[:n]); !strings.HasPrefix(got, "a ") || !strings.HasSuffix(got, "...") {
			t.Errorf("cut at %d (%s): %q", n, full[:n], got)
		}
	}
}

func TestWarningHeaderRoundTrip(t *testing.T) {
	msg := "the last state of \"gpu\" is lost;\r\nX-Evil: 1 é " + strings.Repeat("é", 1000)
	enc := EncodeWarning(msg)
	if strings.ContainsAny(enc, "\r\n ") || len(enc) > 4000 {
		t.Errorf("header value = %q", enc)
	}
	got := serverWarning(&http.Response{Header: http.Header{WarningHeader: {enc}}}, "")
	if !strings.HasPrefix(got, `the last state of "gpu" is lost; X-Evil: 1 é é`) || strings.Contains(got, "\n") {
		t.Errorf("warning = %q", got)
	}
}
