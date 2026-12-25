package batch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/stream"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// scriptBox runs the scripts of a run as local processes and looks at what they
// get on stdin.
type scriptBox struct {
	types.LifecycleClient
	path string // PATH in the box; empty: that of the test

	// onStdin, if set, is called before each write to an upload's stdin with the
	// number of bytes that came before. Its error breaks the connection.
	onStdin func(sent int) error

	mu    sync.Mutex
	execs int
	sent  []byte // to the last upload
}

func newScriptBox(t *testing.T) *scriptBox {
	t.Helper()
	for _, tool := range []string{"/bin/bash", "tar", "find", "gzip"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	return &scriptBox{}
}

type scriptStdin struct {
	io.WriteCloser
	b *scriptBox
}

func (w scriptStdin) Write(p []byte) (int, error) {
	if w.b.onStdin != nil {
		if err := w.b.onStdin(len(w.b.sent)); err != nil {
			return 0, err
		}
	}
	w.b.sent = append(w.b.sent, p...)
	return w.WriteCloser.Write(p)
}

func (b *scriptBox) ExecStream(ctx context.Context, _ *types.Box, argv []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
	b.mu.Lock()
	b.execs++
	b.mu.Unlock()
	argv = slices.Clone(argv)
	if b.path != "" {
		for i := range argv { // DevArgv puts directories of the box in front
			argv[i] = strings.ReplaceAll(argv[i], `export PATH="`, `export PATH="`+b.path+`" #`)
		}
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
		_, _ = outW.Write(stdout.Bytes())
		_ = outW.Close()
		_, _ = errW.Write(stderr.Bytes())
		_ = errW.Close()
	}()
	pipes := &types.ExecPipes{Stdin: in, Stdout: outR, Stderr: errR, WaitContextFunc: func(ctx context.Context) (int, error) {
		select {
		case <-done:
			return cmd.ProcessState.ExitCode(), nil
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}}
	if slices.Contains(argv, "modalbox-run-input") {
		b.sent = nil
		pipes.Stdin = scriptStdin{in, b}
	}
	return pipes, nil
}

// copyIn prepares a sandbox with the file or directory local as its input, and
// returns where that went.
func (b *scriptBox) copyIn(t *testing.T, local string) (string, string, error) {
	t.Helper()
	fi, err := os.Stat(local)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dest := filepath.Join(root, "inputs", "in")
	var log bytes.Buffer
	r := &runner{deps: Deps{Lifecycle: b}, console: fanout.NewConsole(nil, &log, false)}
	r.opts.OutputPath, r.opts.inputDir = filepath.Join(root, "out"), filepath.Join(root, "inputs")
	r.opts.inputs = []Input{{Local: local, Remote: dest, isDir: fi.IsDir()}}
	err = r.prepare(context.Background(), &Sandbox{Member: &fanout.Member{Name: "b", Box: &types.Box{Name: "b"}}})
	return dest, log.String(), err
}

// tree lists what is below dir: name, type and mode, time, and content.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		what := ""
		switch {
		case fi.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			what = fmt.Sprintf("%d %x", fi.ModTime().Unix(), sha256.Sum256(data))
		case fi.Mode()&fs.ModeSymlink != 0:
			if what, err = os.Readlink(p); err != nil {
				return err
			}
		}
		fmt.Fprintf(&out, "%s %s %s\n", rel, fi.Mode(), what)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.New(rand.NewSource(1)).Read(b)
	return b
}

// inputTree is a directory with everything that a tar can get wrong.
func inputTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	text := strings.Repeat("a line of a scene description\n", 40_000)
	long := filepath.Join(strings.Repeat("directory", 12), strings.Repeat("name", 40)+".txt")
	mustWrite(t, text, dir, "scene.txt")
	mustWrite(t, string(noise(300_000)), dir, "photo.jpg")
	mustWrite(t, "", dir, "empty")
	mustWrite(t, "umlaut", dir, "sub", "ø 日本.txt")
	mustWrite(t, "long", dir, long)
	run := mustWrite(t, "#!/bin/sh\n", dir, "sub", "run.sh")
	secret := mustWrite(t, "key", dir, "sub", "secret")
	for p, mode := range map[string]fs.FileMode{run: 0o755, secret: 0o600} {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "hollow", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	whole := time.Unix(1_700_000_000, 0) // tar has no fractions of a second
	for _, f := range []string{"scene.txt", "photo.jpg", "empty", long, "sub/ø 日本.txt", "sub/run.sh", "sub/secret"} {
		if err := os.Chtimes(filepath.Join(dir, f), whole, whole); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{"link": "sub/run.sh", "dangling": "nowhere"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// boxPath is a PATH with only the tools that the scripts need.
func boxPath(t *testing.T, tools ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range append(tools, "bash", "id", "mkdir", "find", "rm", "tar") {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not available", tool)
		}
		if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestInputsAreCompressedIfTheBoxCanUnpackThem(t *testing.T) {
	newScriptBox(t) // skips without the tools
	realGzip, _ := exec.LookPath("gzip")
	fakeGzip := func(script string) string {
		dir := boxPath(t)
		if err := os.WriteFile(filepath.Join(dir, "gzip"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	src := inputTree(t)
	var plain bytes.Buffer
	if _, err := fanout.WriteTar(&plain, src, ""); err != nil {
		t.Fatal(err)
	}
	want, wantLog := "", ""
	for _, tc := range []struct {
		name, path string
		compressed bool
	}{
		{"without gzip", boxPath(t), false},
		{"with a gzip that does not work", fakeGzip("exit 1"), false},
		{"with a gzip that changes nothing", fakeGzip("exec /bin/cat"), false},
		{"with a gzip that unpacks but fails", fakeGzip(realGzip + ` "$@"; exit 2`), false},
		{"with gzip", boxPath(t, "gzip"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newScriptBox(t)
			b.path = tc.path
			dest, log, err := b.copyIn(t, src)
			if err != nil {
				t.Fatal(err)
			}
			if b.execs != 2 {
				t.Errorf("%d execs, want 2: the output directory and the upload", b.execs)
			}
			if tc.compressed && len(b.sent) > plain.Len()/2 {
				t.Errorf("sent %d bytes for a tar of %d", len(b.sent), plain.Len())
			}
			if !tc.compressed && !bytes.Equal(b.sent, plain.Bytes()) {
				t.Errorf("sent %d bytes that are not the plain tar of %d", len(b.sent), plain.Len())
			}
			got := tree(t, dest)
			log = log[:strings.LastIndex(log, " in ")] // without the time it took
			log = strings.ReplaceAll(log, dest, "DEST")
			if want == "" {
				want, wantLog = got, log
			}
			if got != want {
				t.Errorf("arrived:\n%s\nas a plain tar:\n%s", got, want)
			}
			if log != wantLog || !strings.Contains(log, "7 file(s), 1500023 bytes") {
				t.Errorf("progress %q, with a plain tar %q", log, wantLog)
			}
			if local := tree(t, src); got != local {
				t.Errorf("arrived:\n%s\nlocally:\n%s", got, local)
			}
		})
	}
}

func TestSmallestInputsArrive(t *testing.T) {
	newScriptBox(t)
	for _, chunk := range []string{"", "off"} {
		for _, tools := range [][]string{nil, {"gzip"}} {
			t.Run(fmt.Sprintf("chunk=%s,tools=%v", chunk, tools), func(t *testing.T) {
				t.Setenv(stream.ExecStdinChunkEnv, chunk)
				b := newScriptBox(t)
				b.path = boxPath(t, tools...)

				dest, _, err := b.copyIn(t, t.TempDir())
				if err != nil {
					t.Fatalf("empty directory: %v", err)
				}
				if fi, err := os.Stat(dest); err != nil || !fi.IsDir() || tree(t, dest) != "" {
					t.Errorf("empty directory: %v, %v, with %q", fi, err, tree(t, dest))
				}
				for name, content := range map[string]string{"empty": "", "small": "x", "large": string(noise(1 << 20))} {
					dest, log, err := b.copyIn(t, mustWrite(t, content, t.TempDir(), "file"))
					if err != nil {
						t.Fatalf("%s file: %v", name, err)
					}
					if got, err := os.ReadFile(dest); err != nil || string(got) != content {
						t.Errorf("%s file: %d bytes arrived of %d, %v", name, len(got), len(content), err)
					}
					if want := fmt.Sprintf("1 file(s), %d bytes", len(content)); !strings.Contains(log, want) {
						t.Errorf("%s file: progress %q, want %q", name, log, want)
					}
				}
			})
		}
	}
}

// Every cut has to show in the box itself: also one between two files, one before
// the end of the tar, and one in the checksum behind it.
func TestCutCompressedInputFails(t *testing.T) {
	newScriptBox(t)
	src := t.TempDir()
	mustWrite(t, string(noise(40_000)), src, "a")
	mustWrite(t, strings.Repeat("text ", 10_000), src, "b")
	var whole bytes.Buffer
	if _, err := writeInput(&whole, src, "", true); err != nil {
		t.Fatal(err)
	}
	unpack := func(data []byte) error {
		cmd := exec.Command("/bin/bash", "-c", uploadGzipScript, "x", filepath.Join(t.TempDir(), "in"))
		cmd.Stdin = bytes.NewReader(data)
		return cmd.Run()
	}
	n := whole.Len()
	if err := unpack(whole.Bytes()); err != nil {
		t.Fatalf("whole: %v", err)
	}
	for _, cut := range []int{0, 1, 9, 10, 500, n / 2, n - 100, n - 20, n - 9, n - 8, n - 4, n - 1} {
		if unpack(whole.Bytes()[:cut]) == nil {
			t.Errorf("the first %d of %d bytes passed for the whole", cut, n)
		}
	}
	damaged := bytes.Clone(whole.Bytes())
	damaged[20_000] ^= 1
	if unpack(damaged) == nil {
		t.Error("a damaged stream passed")
	}
}

// Whatever goes wrong here, the input counts as not copied, and the message says
// what it was rather than that the box received too little.
func TestInputThatCannotBeReadFails(t *testing.T) {
	const size = 8 << 20 // more than all buffers on the way hold
	for _, tc := range []struct {
		name   string
		change func(file string) error // while it is being sent, or nil
		setup  func(file string) error
		want   string
	}{
		{name: "shrinks", change: func(f string) error { return os.Truncate(f, size/2) }, want: "missed writing"},
		{name: "grows", change: func(f string) error { return os.Truncate(f, size+1) }, want: "write too long"},
		{name: "unreadable", setup: func(f string) error { return os.Chmod(f, 0) }, want: "permission denied"},
		{name: "unreadable directory", setup: func(f string) error {
			t.Cleanup(func() { _ = os.Chmod(f, 0o755) })
			return errors.Join(os.Remove(f), os.Mkdir(f, 0))
		}, want: "permission denied"},
	} {
		for _, path := range []string{boxPath(t), boxPath(t, "gzip")} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.setup != nil && os.Getuid() == 0 {
					t.Skip("root can read everything")
				}
				b := newScriptBox(t)
				b.path = path
				src := t.TempDir()
				mustWrite(t, "first", src, "a")
				file := mustWrite(t, string(noise(size)), src, "b")
				mustWrite(t, "last", src, "c")
				if tc.setup != nil {
					if err := tc.setup(file); err != nil {
						t.Fatal(err)
					}
				}
				var once sync.Once
				b.onStdin = func(sent int) error {
					if tc.change != nil && sent > 64<<10 { // well into the file
						once.Do(func() {
							if err := tc.change(file); err != nil {
								t.Error(err)
							}
						})
					}
					return nil
				}
				_, _, err := b.copyIn(t, src)
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--input "+src) {
					t.Errorf("error = %v, want one with %q", err, tc.want)
				}
			})
		}
	}
}

func TestBrokenConnectionDuringInputFails(t *testing.T) {
	for _, path := range []string{boxPath(t), boxPath(t, "gzip")} {
		b := newScriptBox(t)
		b.path = path
		b.onStdin = func(sent int) error {
			if sent > 1<<20 {
				return errors.New("connection reset")
			}
			return nil
		}
		src := t.TempDir()
		mustWrite(t, string(noise(4<<20)), src, "a")
		if _, log, err := b.copyIn(t, src); err == nil || strings.Contains(log, "copied") {
			t.Errorf("error = %v, progress %q", err, log)
		}
	}
}

// If the box is what fails, its message has to arrive, although this side then
// cannot send the rest.
func TestInputThatTheBoxCannotUnpackFails(t *testing.T) {
	newScriptBox(t)
	for _, tools := range [][]string{nil, {"gzip"}} {
		b := newScriptBox(t)
		b.path = boxPath(t, tools...)
		tar := filepath.Join(b.path, "tar")
		if err := os.Remove(tar); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tar, []byte("#!/bin/sh\necho 'tar: No space left on device' >&2\nexit 2\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, _, err := b.copyIn(t, mustWrite(t, string(noise(4<<20)), t.TempDir(), "file"))
		if err == nil || !strings.Contains(err.Error(), "code 2: tar: No space left on device") {
			t.Errorf("tools %v: error = %v, want what tar said", tools, err)
		}
	}
}

// gzipBox is a lostFake whose boxes have gzip. Like a tar that sees nothing wrong,
// its uploads exit with 0 whatever they get.
type gzipBox struct{ *lostFake }

func (b gzipBox) ExecStream(ctx context.Context, box *types.Box, argv []string, o *types.ExecOpts) (*types.ExecPipes, error) {
	pipes, err := b.lostFake.ExecStream(ctx, box, argv, o)
	if err == nil && slices.Contains(argv, "modalbox-run-prepare") {
		pipes.Stderr = io.NopCloser(strings.NewReader(hasGzip + "\n"))
	}
	return pipes, err
}

func TestCommandDoesNotRunWithoutAllOfItsInput(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	src := t.TempDir()
	mustWrite(t, "first", src, "a")
	if err := os.Chmod(mustWrite(t, "second", src, "b"), 0); err != nil {
		t.Fatal(err)
	}
	for _, items := range [][]string{nil, {"x", "y"}} {
		for _, compress := range []bool{false, true} {
			f := newLostFake()
			var lc types.LifecycleClient = f
			if compress {
				lc = gzipBox{f}
			}
			st := forkStore(t)
			var log bytes.Buffer
			res, err := Run(context.Background(), lostDeps(st, lc, &log), Options{Count: 1, Command: []string{"work"}, Items: items, Inputs: []string{src}})
			if err == nil || res == nil || !strings.Contains(res.Sandboxes[0].PrepareError, "permission denied") {
				t.Fatalf("items %v, compressed %v: error = %v\n%s", items, compress, err, &log)
			}
			if len(f.uploads) != 1 || len(f.envs) != 0 {
				t.Errorf("items %v, compressed %v: uploads %v, and the command ran %d times", items, compress, f.uploads, len(f.envs))
			}
			requireTornDown(t, f, st, res)
		}
	}
}

// stuckBox accepts an exec, if err is not set, but takes nothing from its stdin
// for the time that the SDK keeps trying to send it.
type stuckBox struct {
	types.LifecycleClient
	err error
}

type stuckStdin struct{}

func (stuckStdin) Write([]byte) (int, error) {
	time.Sleep(15 * time.Second) // longer than ExecWithStdin waits for it
	return 0, errors.New("connection lost")
}
func (stuckStdin) Close() error { return nil }

func (b stuckBox) ExecStream(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
	if b.err != nil {
		return nil, b.err
	}
	return &types.ExecPipes{Stdin: stuckStdin{}, WaitContextFunc: func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return -1, ctx.Err()
	}}, nil
}

// synctest fails this if a goroutine is left behind.
func TestUploadThatEndsEarlyLeavesNothingBehind(t *testing.T) {
	src := t.TempDir()
	mustWrite(t, string(noise(4<<20)), src, "a")
	refused := errors.New("no such sandbox")
	for _, chunk := range []string{"", "off"} {
		t.Setenv(stream.ExecStdinChunkEnv, chunk)
		for _, compress := range []bool{false, true} {
			for _, tc := range []struct {
				box  stuckBox
				want error
			}{{stuckBox{err: refused}, refused}, {stuckBox{}, context.Canceled}} {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					time.AfterFunc(time.Second, cancel)
					r := &runner{deps: Deps{Lifecycle: tc.box}}
					s := &Sandbox{Member: &fanout.Member{Name: "b", Box: &types.Box{Name: "b"}}}
					start := time.Now()
					_, err := r.upload(ctx, s, Input{Local: src, Remote: "/in", isDir: true}, compress)
					if !errors.Is(err, tc.want) {
						t.Errorf("chunk %q, compressed %v: error = %v, want %v", chunk, compress, err, tc.want)
					}
					if d := time.Since(start); d > 12*time.Second {
						t.Errorf("chunk %q, compressed %v: returned after %s", chunk, compress, d)
					}
					time.Sleep(time.Minute) // the clock stops with this function; let the SDK give up first
				})
			}
		}
	}
}

// A read from a network disk that is gone does not return, whatever has happened to
// the upload. The error is then the only thing to report.
func TestStuckLocalReadDoesNotHoldUpAFailedUpload(t *testing.T) {
	lost := errors.New("no such sandbox")
	synctest.Test(t, func(t *testing.T) {
		disk := make(chan struct{})
		defer close(disk)
		archiveInput = func(io.Writer, string, string, bool) (fanout.TarResult, error) {
			<-disk
			return fanout.TarResult{}, errors.New("disk error")
		}
		defer func() { archiveInput = writeInput }()
		r := &runner{deps: Deps{Lifecycle: stuckBox{err: lost}}}
		s := &Sandbox{Member: &fanout.Member{Name: "b", Box: &types.Box{Name: "b"}}}
		start := time.Now()
		_, err := r.upload(t.Context(), s, Input{Local: "x", Remote: "/in", isDir: true}, true)
		if !errors.Is(err, lost) || time.Since(start) != archiverGrace {
			t.Errorf("error = %v after %s, want %v after %s", err, time.Since(start), lost, archiverGrace)
		}
	})
}
