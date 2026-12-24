// Package fanout runs the same work on many Modal sandboxes at once: parallel
// creates with a concurrency limit, per-sandbox prefixed output, command
// execution with output draining, safe file transfer as tar streams, a shared
// work queue with retries, the --after pause|keep|rm teardown (applied even
// after Ctrl-C), and leftover reporting. `modalbox fork` and `modalbox run`
// are both built on it.
package fanout

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
)

// MaxLineBytes bounds the per-stream line buffer of a PrefixLineWriter;
// longer lines are emitted in chunks.
const MaxLineBytes = 64 * 1024

// Console serializes all local output so lines from concurrent sandboxes and
// progress messages never interleave mid-line.
type Console struct {
	mu     sync.Mutex
	out    io.Writer // summary destination (stdout)
	errOut io.Writer // progress (stderr)
	live   io.Writer // live command stdout (stdout, or stderr with --json)
	log    io.Writer // copy of the progress lines; nil for none
}

// NewConsole returns a console writing the summary to out and progress to
// errOut. Live command stdout goes to out, or to errOut when jsonMode is set
// so stdout carries only the JSON document.
func NewConsole(out, errOut io.Writer, jsonMode bool) *Console {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	c := &Console{out: out, errOut: errOut, live: out}
	if jsonMode {
		c.live = errOut
	}
	return c
}

// SetLog makes the console write what goes to Progressf and ErrWriter, but not the
// commands' output, to w as well. Call it before the console is shared.
func (c *Console) SetLog(w io.Writer) { c.log = w }

// Out is the summary destination (stdout). It is not locked: write to it only
// once all concurrent work has finished.
func (c *Console) Out() io.Writer { return c.out }

// Progressf writes one progress line to stderr.
func (c *Console) Progressf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.WriteString(c.errOut, line)
	if c.log != nil {
		_, _ = io.WriteString(c.log, line)
	}
}

// ErrWriter returns a stderr writer that holds the console lock per Write.
func (c *Console) ErrWriter() io.Writer { return &lockedWriter{mu: &c.mu, w: c.errOut, log: c.log} }

// LiveWriter returns a line writer for a command's stdout, prefixed with
// "[name] ". Close it when the command is done to flush a partial last line.
func (c *Console) LiveWriter(name string) *PrefixLineWriter {
	return NewPrefixLineWriter(&c.mu, c.live, "["+name+"] ")
}

// StderrWriter returns a line writer for a command's stderr, prefixed with
// "[name] ".
func (c *Console) StderrWriter(name string) *PrefixLineWriter {
	return NewPrefixLineWriter(&c.mu, c.errOut, "["+name+"] ")
}

type lockedWriter struct {
	mu  *sync.Mutex
	w   io.Writer
	log io.Writer // may be nil
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.log != nil {
		_, _ = l.log.Write(p)
	}
	return l.w.Write(p)
}

// PrefixLineWriter emits each complete line written to it as one
// "<prefix><line>\n" write under a shared lock. Close flushes a trailing
// partial line and drops anything written afterwards.
type PrefixLineWriter struct {
	mu     *sync.Mutex
	dst    io.Writer
	prefix []byte
	buf    []byte
	closed bool
}

// NewPrefixLineWriter returns a writer that prefixes every line with prefix
// and writes it to dst while holding mu.
func NewPrefixLineWriter(mu *sync.Mutex, dst io.Writer, prefix string) *PrefixLineWriter {
	return &PrefixLineWriter{mu: mu, dst: dst, prefix: []byte(prefix)}
}

func (w *PrefixLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return len(p), nil
	}
	w.buf = append(w.buf, p...)
	start := 0
	for {
		i := bytes.IndexByte(w.buf[start:], '\n')
		if i < 0 {
			break
		}
		w.emit(w.buf[start : start+i+1])
		start += i + 1
	}
	for len(w.buf)-start >= MaxLineBytes {
		w.emit(append(w.buf[start:start+MaxLineBytes:start+MaxLineBytes], '\n'))
		start += MaxLineBytes
	}
	w.buf = append(w.buf[:0], w.buf[start:]...)
	return len(p), nil
}

func (w *PrefixLineWriter) emit(line []byte) {
	out := make([]byte, 0, len(w.prefix)+len(line))
	out = append(out, w.prefix...)
	out = append(out, line...)
	_, _ = w.dst.Write(out)
}

// Close flushes a trailing partial line. Later writes are discarded.
func (w *PrefixLineWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	if len(w.buf) > 0 {
		w.emit(append(w.buf, '\n'))
		w.buf = nil
	}
	w.closed = true
	return nil
}
