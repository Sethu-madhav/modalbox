package ssh

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// WarningHeader carries what the user should know about the wake behind a
// successful WebSocket handshake of the hub's SSH endpoint, in the form made by
// EncodeWarning. The connection itself has only room for SSH bytes.
const WarningHeader = "X-Modalbox-Warning"

// maxServerText bounds, in bytes, the text of a server that is shown to the user.
const maxServerText = 1000

// EncodeWarning makes msg a valid header value.
func EncodeWarning(msg string) string {
	return url.QueryEscape(truncate(msg, maxServerText))
}

// serverWarning returns the warning in the header of resp, or "".
func serverWarning(resp *http.Response, authToken string) string {
	if resp == nil {
		return ""
	}
	msg, err := url.QueryUnescape(resp.Header.Get(WarningHeader))
	if err != nil {
		return ""
	}
	return printable(msg, authToken)
}

// serverError returns the error in the JSON body of a refused handshake, or "" if
// there is none, for example because a proxy in between answered.
func serverError(resp *http.Response, authToken string) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	// The WebSocket package keeps only the first 1024 bytes.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return printable(jsonError(strings.TrimSpace(string(body))), authToken)
}

// jsonError returns the "error" member of a JSON object that may be cut off.
func jsonError(body string) string {
	var msg struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(body), &msg) == nil {
		return msg.Error
	}
	rest, ok := strings.CutPrefix(body, `{"error":"`)
	if !ok {
		return ""
	}
	// The cut can be inside an escape sequence; the longest has 12 bytes.
	for range 12 {
		var text string
		if json.Unmarshal([]byte(`"`+rest+`"`), &text) == nil {
			return text + "..."
		}
		if rest == "" {
			break
		}
		rest = rest[:len(rest)-1]
	}
	return ""
}

var credentialPattern = regexp.MustCompile(`(?i)\bbearer\s+\S+|\b(ak|as)-[a-z0-9]{10,}|://[^/\s@]+@`)

// printable makes text from a server fit for a terminal: one line of bounded
// length without control characters or credentials.
func printable(s, authToken string) string {
	if tok := strings.TrimSpace(authToken); tok != "" {
		s = strings.ReplaceAll(s, tok, "[redacted]")
	}
	s = credentialPattern.ReplaceAllString(s, "[redacted]")
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == utf8.RuneError || !unicode.IsPrint(r):
			return -1
		}
		return r
	}, s)
	return truncate(strings.Join(strings.Fields(s), " "), maxServerText)
}

func truncate(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
