package fanout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
)

const (
	// TransferAttempts is how often copying results out of a sandbox is tried.
	TransferAttempts = 3
	// TransferBackoff is the default wait before the second try; it doubles
	// after each one.
	TransferBackoff = 2 * time.Second
)

// permanentError marks an error that trying again cannot fix.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marks err so that RetryTransfer gives up at once, for example for
// a full local disk. The text stays the same.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err}
}

// IsPermanent reports whether err was marked with Permanent.
func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// RetryTransfer calls transfer up to TransferAttempts times, until it succeeds,
// fails with a Permanent error, or ctx ends, and returns its last error. onRetry
// is called before each wait. backoff <= 0 means TransferBackoff.
func RetryTransfer(ctx context.Context, backoff time.Duration, onRetry func(err error, wait time.Duration), transfer func() error) error {
	if backoff <= 0 {
		backoff = TransferBackoff
	}
	for attempt := 1; ; attempt++ {
		err := transfer()
		if err == nil || IsPermanent(err) || attempt == TransferAttempts || ctx.Err() != nil {
			return err
		}
		onRetry(err, backoff)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// Unsaved describes results that could not be copied to this machine and so
// exist only in their sandbox, which is therefore not removed.
type Unsaved struct {
	Path string `json:"path"` // directory in the sandbox
	// Item is the index of the item the results belong to, if there are items.
	Item          *int   `json:"item,omitempty"`
	CopyCommand   string `json:"copy_command"`
	RemoveCommand string `json:"remove_command"`
}

var plainPath = regexp.MustCompile(`^[A-Za-z0-9._/@%+=:,-]+$`)

// NewUnsaved describes the results in directory dir of the sandbox called name.
func NewUnsaved(name, dir string) *Unsaved {
	quoted := dir
	if !plainPath.MatchString(dir) {
		// Quoted for the shell in the sandbox, and that again for the local one.
		quoted = shellQuote(shellQuote(dir))
	}
	return &Unsaved{
		Path: dir,
		// One archive, not files: names that this disk cannot keep apart may be
		// why copying failed.
		CopyCommand:   fmt.Sprintf("modalbox ssh %s tar -C %s -cf - . > %s.tar", name, quoted, name),
		RemoveCommand: "modalbox rm " + name,
	}
}

func shellQuote(s string) string {
	out := "'"
	for _, r := range s {
		if r == '\'' {
			out += `'\''`
		} else {
			out += string(r)
		}
	}
	return out + "'"
}

// what names the results, for messages.
func (u *Unsaved) what() string {
	if u.Item != nil {
		return fmt.Sprintf("the output of item #%d", *u.Item)
	}
	return "the output"
}

// AfterUnsaved is the --after action for a sandbox with unsaved results: it is
// paused instead of removed, which keeps its disk and costs nothing.
func AfterUnsaved(after string) string {
	if after == AfterRm {
		return AfterPause
	}
	return after
}

// unsavedState says what becomes of a sandbox with unsaved results, once
// --after has been applied to it.
func unsavedState(m *Member) string {
	switch m.Status {
	case StatePaused:
		return "paused ($0/hr)"
	}
	if m.Lost {
		return "not running any more, but could not be recorded as paused, so whether Modal saved its disk is not known"
	}
	switch m.Status {
	case StatePauseFailed:
		return "still running and billed, because pausing it failed; its disk is lost when it ends"
	default:
		return "still running and billed"
	}
}

// Problem is the entry for the list of what went wrong.
func (u *Unsaved) Problem(m *Member) string {
	return fmt.Sprintf("%s: %s was not copied and exists only in this sandbox, in %s; the sandbox is %s", m.Name, u.what(), u.Path, unsavedState(m))
}

// LostProblem is Problem for results that are gone.
func (u *Unsaved) LostProblem(m *Member) string {
	if m.Lost {
		return fmt.Sprintf("%s: %s is lost, because the sandbox ended before it was copied and Modal has no snapshot of its disk", m.Name, u.what())
	}
	return fmt.Sprintf("%s: %s is lost, because the sandbox was removed before it was copied", m.Name, u.what())
}

// ReportUnsaved tells the user, after --after has been applied to m, where its
// results are.
func (c *Console) ReportUnsaved(m *Member, u *Unsaved, after string) {
	instead := ""
	if after == AfterRm {
		instead = ", not removed"
	}
	c.Progressf("[%s] %s exists only in this sandbox now, in %s. The sandbox is %s%s. Copy it before removing the sandbox: %s", m.Name, u.what(), u.Path, unsavedState(m), instead, u.CopyCommand)
}

// RenderUnsaved writes the summary's entry about the results still in m.
func RenderUnsaved(w io.Writer, m *Member, u *Unsaved) {
	fmt.Fprintf(w, "  %s: %s in %s; the sandbox is %s\n", m.Name, u.what(), u.Path, unsavedState(m))
	fmt.Fprintf(w, "    copy:    %s\n", u.CopyCommand)
	if m.Status == StatePaused {
		fmt.Fprintf(w, "             (this wakes the sandbox, which is billed until `modalbox pause %s`)\n", m.Name)
	}
	fmt.Fprintf(w, "    discard: %s\n", u.RemoveCommand)
}

// UnsavedHeading introduces RenderUnsaved's entries.
const UnsavedHeading = "Output NOT copied to this machine:"
