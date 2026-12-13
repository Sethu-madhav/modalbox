package fanout

import (
	"bytes"
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestPrefixLineWriterNeverInterleaves(t *testing.T) {
	var mu sync.Mutex
	var out bytes.Buffer
	const writers, lines = 8, 200
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		pw := NewPrefixLineWriter(&mu, &out, fmt.Sprintf("[w%d] ", w))
		wg.Go(func() {
			rng := rand.New(rand.NewSource(int64(w)))
			var all bytes.Buffer
			for i := 0; i < lines; i++ {
				fmt.Fprintf(&all, "line-%d-%s\n", i, strings.Repeat("x", rng.Intn(80)))
			}
			all.WriteString("tail")
			data := all.Bytes()
			for len(data) > 0 {
				n := 1 + rng.Intn(17)
				if n > len(data) {
					n = len(data)
				}
				_, _ = pw.Write(data[:n])
				data = data[n:]
			}
			_ = pw.Close()
			_, _ = pw.Write([]byte("dropped after close\n"))
		})
	}
	wg.Wait()

	lineRe := regexp.MustCompile(`^\[w(\d)\] (line-\d+-x*|tail)$`)
	counts := map[string]int{}
	for _, l := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		m := lineRe.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("interleaved or malformed line %q", l)
		}
		counts[m[1]]++
	}
	for w := 0; w < writers; w++ {
		if got := counts[fmt.Sprint(w)]; got != lines+1 {
			t.Errorf("writer %d emitted %d lines, want %d", w, got, lines+1)
		}
	}
}

func TestConsoleJSONModeSendsLiveOutputToStderr(t *testing.T) {
	var out, errOut bytes.Buffer
	c := NewConsole(&out, &errOut, true)
	w := c.LiveWriter("box")
	_, _ = w.Write([]byte("hello\npartial"))
	_ = w.Close()
	c.Progressf("progress %d", 1)
	if out.Len() != 0 {
		t.Fatalf("stdout must stay empty in JSON mode, got %q", out.String())
	}
	if got, want := errOut.String(), "[box] hello\n[box] partial\nprogress 1\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}

	out.Reset()
	errOut.Reset()
	c = NewConsole(&out, &errOut, false)
	w = c.LiveWriter("box")
	_, _ = w.Write([]byte("x\n"))
	if out.String() != "[box] x\n" || errOut.Len() != 0 {
		t.Fatalf("live output should go to stdout without --json: out=%q err=%q", out.String(), errOut.String())
	}
}
