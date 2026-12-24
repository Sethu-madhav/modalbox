package batch

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// RunLogFile is the file in a run's log directory with its progress lines. The
// commands' output is in files of its own, see SandboxLogFile and
// types.RunItemRecord.LogFile.
const RunLogFile = "run.log"

// SandboxLogFile is where, below a run's log directory, the output of the command
// is that ran in the sandbox called name. Runs with items have a file per item
// instead.
func SandboxLogFile(name string) string { return path.Join("sandboxes", name+".log") }

func itemLogFile(label string) string { return path.Join("items", label+".log") }

// runLogs saves the output of one run below dir. It never makes a run fail: what
// cannot be written is left out, and the user is told once. A nil *runLogs saves
// nothing.
type runLogs struct {
	dir     string
	console *fanout.Console
	run     *logFile
	warn    sync.Once
}

// openRunLogs creates <runsDir>/<runID>, which must not exist yet, and sends a
// copy of the console's progress lines there.
func openRunLogs(runsDir, runID string, console *fanout.Console) (*runLogs, error) {
	dir, err := filepath.Abs(filepath.Join(runsDir, runID))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	l := &runLogs{dir: dir, console: console}
	if l.run, err = openLogFile(filepath.Join(dir, RunLogFile)); err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	console.SetLog(l.run)
	return l, nil
}

// path is the log directory, or "" if there is none.
func (l *runLogs) path() string {
	if l == nil {
		return ""
	}
	return l.dir
}

// note adds a line to run.log only.
func (l *runLogs) note(format string, args ...any) {
	if l != nil {
		fmt.Fprintf(l.run, format+"\n", args...)
	}
}

func (l *runLogs) close() {
	if l != nil {
		l.check(l.run.Close())
	}
}

// discard deletes the logs of a run that did not start and has no record.
func (l *runLogs) discard() {
	if l != nil {
		_ = l.run.Close()
		_ = os.RemoveAll(l.dir)
	}
}

// adopt makes the file rel of another run's log directory available in this one,
// so that this run can be shown without the other. It returns false if it cannot.
func (l *runLogs) adopt(fromDir, rel string) bool {
	if l == nil || fromDir == "" || rel == "" {
		return false
	}
	name := filepath.Join(l.dir, filepath.FromSlash(rel))
	if os.MkdirAll(filepath.Dir(name), 0o700) != nil || saveNew(filepath.Join(fromDir, filepath.FromSlash(rel)), name) != nil {
		return false
	}
	_ = os.Chmod(name, 0o600)
	return true
}

func (l *runLogs) check(err error) {
	if err != nil {
		l.warn.Do(func() { l.console.Progressf("Warning: the saved logs in %s are incomplete: %v", l.dir, err) })
	}
}

// command opens the file rel, below the log directory, for the output of a
// command. An existing one is continued. The result is nil if there is no log.
func (l *runLogs) command(rel string) *commandLog {
	if l == nil {
		return nil
	}
	name := filepath.Join(l.dir, filepath.FromSlash(rel))
	err := os.MkdirAll(filepath.Dir(name), 0o700)
	var f *logFile
	if err == nil {
		f, err = openLogFile(name)
	}
	if err != nil {
		l.check(err)
		return nil
	}
	return &commandLog{logs: l, file: f}
}

// commandLog receives stdout and stderr of one command, line by line in the order
// in which they arrive. A nil *commandLog drops them.
type commandLog struct {
	logs  *runLogs
	file  *logFile
	lines sync.Mutex
}

// tee returns a writer to live that copies to the log.
func (c *commandLog) tee(live io.WriteCloser) io.WriteCloser {
	if c == nil {
		return live
	}
	return teeWriter{live: live, log: fanout.NewPrefixLineWriter(&c.lines, c.file, "")}
}

// mark writes a line that is not from the command.
func (c *commandLog) mark(format string, args ...any) {
	if c != nil {
		fmt.Fprintf(c.file, "=== "+format+" ===\n", args...)
	}
}

// end closes the log. If the command did not end by itself, the last line says why;
// info is not nil if that is because its sandbox has ended.
func (c *commandLog) end(err error, info *types.TerminationInfo) {
	switch {
	case info != nil:
		c.mark("the sandbox has ended: %s", info.Summary())
	case err != nil:
		c.mark("%v", err)
	}
	c.close()
}

func (c *commandLog) close() {
	if c != nil {
		c.logs.check(c.file.Close())
	}
}

type teeWriter struct {
	live io.WriteCloser
	log  *fanout.PrefixLineWriter
}

func (t teeWriter) Write(p []byte) (int, error) {
	_, _ = t.log.Write(p)
	return t.live.Write(p)
}

func (t teeWriter) Close() error {
	_ = t.log.Close()
	return t.live.Close()
}

// logFile is a file whose Write never fails, so that a full disk does not cut off
// the output on the screen. Close returns the first error.
type logFile struct {
	mu  sync.Mutex
	f   *os.File // nil once closed
	err error
}

func openLogFile(name string) (*logFile, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &logFile{f: f}, nil
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil && l.err == nil {
		_, l.err = l.f.Write(p)
	}
	return len(p), nil
}

func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	if err := l.f.Close(); l.err == nil {
		l.err = err
	}
	l.f = nil
	return l.err
}

// SandboxNames returns the names of the sandboxes of a run on record, each
// replacement after the one it replaced, and with those that an earlier run had for
// it. Until the run has a result, only its own are known, and of the replacements
// those whose command has a log; see PossibleSandboxNames.
func SandboxNames(run *types.RunRecord) []string {
	var res struct {
		Sandboxes []struct {
			Name string `json:"name"`
		} `json:"sandboxes"`
	}
	if json.Unmarshal([]byte(run.ResultJSON), &res) == nil && len(res.Sandboxes) > 0 {
		names := make([]string, len(res.Sandboxes))
		for i, s := range res.Sandboxes {
			names[i] = s.Name
		}
		return names
	}
	var names []string
	for _, slot := range possibleNames(run) {
		names = append(names, slot[0])
		for _, name := range slot[1:] {
			if run.LogDir == "" {
				break
			}
			if _, err := os.Stat(filepath.Join(run.LogDir, filepath.FromSlash(SandboxLogFile(name)))); err == nil {
				names = append(names, name)
			}
		}
	}
	return names
}

// PossibleSandboxNames returns the names of all sandboxes that a run on record can
// have created, also of replacements that it may never have needed.
func PossibleSandboxNames(run *types.RunRecord) []string {
	return slices.Concat(possibleNames(run)...)
}

// possibleNames has, for each sandbox that the run was to create, its name and
// those of its replacements.
func possibleNames(run *types.RunRecord) [][]string {
	base := DefaultBaseName
	if run.Spec != nil && run.Spec.BaseName != "" {
		base = run.Spec.BaseName
	}
	slots := make([][]string, run.SandboxesCount)
	for i := range slots {
		index := i
		if run.Spec != nil && i < len(run.Spec.Indexes) {
			index = run.Spec.Indexes[i]
		}
		slots[i] = []string{sandboxName(base, run.ID, index)}
		for n := 1; n <= MaxReplacementsPerSlot; n++ {
			slots[i] = append(slots[i], replacementName(base, run.ID, index, n))
		}
	}
	return slots
}
