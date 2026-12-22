package fanout

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRetryTransfer(t *testing.T) {
	broken := errors.New("stream reset")
	run := func(ctx context.Context, results ...error) (err error, calls, retries int) {
		err = RetryTransfer(ctx, time.Millisecond, func(error, time.Duration) { retries++ }, func() error {
			calls++
			return results[calls-1]
		})
		return err, calls, retries
	}
	if err, calls, retries := run(t.Context(), broken, nil); err != nil || calls != 2 || retries != 1 {
		t.Errorf("one failure: %v after %d calls, %d retries", err, calls, retries)
	}
	if err, calls, _ := run(t.Context(), broken, broken, broken); err != broken || calls != TransferAttempts {
		t.Errorf("always failing: %v after %d calls", err, calls)
	}
	full := Permanent(errors.New("disk full"))
	if err, calls, _ := run(t.Context(), full); err != full || calls != 1 || err.Error() != "disk full" {
		t.Errorf("permanent: %v after %d calls", err, calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err, calls, _ := run(ctx, broken); err != broken || calls != 1 {
		t.Errorf("interrupted: %v after %d calls", err, calls)
	}
}

func TestExtractTarSaysWhetherAnotherTryHelps(t *testing.T) {
	twice := buildTar(t, tarEntry{name: "a", body: "1"}, tarEntry{name: "a", body: "2"})
	_, _, _, err := extractInto(t, twice)
	if !IsPermanent(err) || !strings.Contains(err.Error(), "upper and lower case") {
		t.Errorf("a name the disk has already: %v", err)
	}
	if _, _, _, err := extractInto(t, buildTar(t, tarEntry{name: "../a", body: "1"})); !IsPermanent(err) {
		t.Errorf("a bad name: %v", err)
	}
	whole := buildTar(t, tarEntry{name: "a", body: strings.Repeat("x", 2000)}).Bytes()
	for _, n := range []int{0, 700, 1500, len(whole) - 1024} {
		if _, _, _, err := extractInto(t, bytes.NewBuffer(whole[:n:n])); err == nil || IsPermanent(err) {
			t.Errorf("stream cut after %d bytes: %v; want an error worth another try", n, err)
		}
	}
	garbled := bytes.Repeat([]byte("garbage "), 200)
	if _, _, _, err := extractInto(t, bytes.NewBuffer(garbled)); !errors.Is(err, tar.ErrHeader) || IsPermanent(err) {
		t.Errorf("garbled stream: %v", err)
	}
	requireSymlinks(t)
	if _, _, _, err := extractInto(t, buildTar(t, tarEntry{name: "a", body: "1"}, tarEntry{name: "a", typ: tar.TypeSymlink, link: "b"})); !IsPermanent(err) {
		t.Errorf("a symlink whose name is taken must not be dropped silently: %v", err)
	}
}

func TestNewUnsavedCommands(t *testing.T) {
	if u := NewUnsaved("b1", "/home/dev/outputs"); u.CopyCommand != "modalbox ssh b1 tar -C /home/dev/outputs -cf - . > b1.tar" {
		t.Errorf("copy = %q", u.CopyCommand)
	}
	// ssh joins its arguments and a shell in the sandbox splits them again.
	if u := NewUnsaved("b1", "/home/dev/my out"); !strings.Contains(u.CopyCommand, `-C ''\''/home/dev/my out'\''' -cf`) {
		t.Errorf("copy = %q", u.CopyCommand)
	}
}
