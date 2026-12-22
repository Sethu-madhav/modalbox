package bench

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/timing"
)

const (
	// sshConnectTimeoutSecs bounds ssh's own TCP/banner wait. With a ProxyCommand
	// this covers the wake inside ssh-proxy, so it must exceed a slow resume.
	sshConnectTimeoutSecs = 120

	connectDeadline  = 10 * time.Minute
	execDeadline     = 5 * time.Minute
	masterDeadline   = 10 * time.Minute
	transferDeadline = 30 * time.Minute
	rttBaseDeadline  = 5 * time.Minute
	rttPerPing       = 30 * time.Second
	controlDeadline  = 10 * time.Second

	// traceWait bounds how long Connect waits for ssh-proxy's trace line to
	// appear after ssh exits (the proxy may finish writing slightly later).
	traceWait = 1500 * time.Millisecond

	// maxUnixSocketPath is the smallest sun_path limit we target (macOS: 104,
	// including the NUL). OpenSSH binds the ControlPath with a 17-byte random
	// suffix before renaming it, and %C expands to 40 hex characters.
	maxUnixSocketPath = 104
	controlPathSlack  = 17
)

// OpenSSHOptions configures NewOpenSSHDriver.
type OpenSSHOptions struct {
	// BinaryPath is the modalbox executable used in the ProxyCommand.
	BinaryPath string
	// User overrides the remote user (default "dev"); tests use the local user.
	User string
	// TempDir overrides the parent of the driver's private directory.
	TempDir string
}

// OpenSSHDriver drives the system ssh and sftp binaries with a private config,
// key, known_hosts file and ControlPath, so it never reads or writes the user's
// ~/.ssh files.
type OpenSSHDriver struct {
	dir            string
	configPath     string
	keyPath        string
	knownHostsPath string
	tracePath      string
	pubKey         string
	sshPath        string
	sftpPath       string
	mux            bool
	env            []string

	mu        sync.Mutex
	master    *masterProc
	closeOnce sync.Once
}

type masterProc struct {
	host    string
	cmd     *exec.Cmd
	errFile *os.File
	stdin   io.WriteCloser
	done    chan struct{}
	waitErr error
}

var _ SSHDriver = (*OpenSSHDriver)(nil)

// NewOpenSSHDriver creates the private directory, a throwaway ed25519 keypair
// and an ssh config, and locates ssh and sftp on PATH.
func NewOpenSSHDriver(opts OpenSSHOptions) (*OpenSSHDriver, error) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return nil, fmt.Errorf("find ssh client: %w", err)
	}
	sftpPath, err := exec.LookPath("sftp")
	if err != nil {
		return nil, fmt.Errorf("find sftp client: %w", err)
	}
	binPath := strings.TrimSpace(opts.BinaryPath)
	if binPath == "" {
		return nil, errors.New("modalbox binary path is required for the ssh ProxyCommand")
	}

	mux := runtime.GOOS != "windows"
	dir, err := makePrivateDir(opts.TempDir, mux)
	if err != nil {
		return nil, err
	}
	d := &OpenSSHDriver{
		dir:            dir,
		configPath:     filepath.Join(dir, "ssh_config"),
		knownHostsPath: filepath.Join(dir, "known_hosts"),
		tracePath:      filepath.Join(dir, "trace.jsonl"),
		sshPath:        sshPath,
		sftpPath:       sftpPath,
		mux:            mux,
	}
	d.env = childEnv(os.Environ(), d.tracePath)

	fail := func(err error) (*OpenSSHDriver, error) {
		_ = os.RemoveAll(dir)
		return nil, err
	}

	// An empty sshDir and configured path make this generate into dir instead
	// of picking up ~/.ssh/id_ed25519.
	keyPath, pubKey, _, err := ssh.EnsureSSHKeypairInDir(dir, "", "")
	if err != nil {
		return fail(fmt.Errorf("generate bench ssh key: %w", err))
	}
	d.keyPath = keyPath
	d.pubKey = pubKey

	cfg := ssh.RenderSSHConfigBlock(ssh.ConfigBlockOptions{
		BinaryPath:     binPath,
		IdentityFile:   keyPath,
		KnownHostsPath: d.knownHostsPath,
		ControlPath:    filepath.Join(dir, "cm-%C"),
		User:           opts.User,
	})
	if err := os.WriteFile(d.configPath, []byte(cfg), 0o600); err != nil {
		return fail(fmt.Errorf("write bench ssh config: %w", err))
	}
	return d, nil
}

// makePrivateDir creates a 0700 directory with a short path: the ControlPath
// socket lives inside it and Unix socket paths are limited to ~104 bytes.
func makePrivateDir(parent string, needShort bool) (string, error) {
	var candidates []string
	switch {
	case parent != "":
		candidates = []string{parent}
	case runtime.GOOS != "windows":
		candidates = []string{"/tmp", ""}
	default:
		candidates = []string{""}
	}
	var lastErr error
	for _, p := range candidates {
		dir, err := os.MkdirTemp(p, "mbb-")
		if err != nil {
			lastErr = err
			continue
		}
		if needShort && len(dir)+len("/cm-")+40+controlPathSlack >= maxUnixSocketPath {
			_ = os.RemoveAll(dir)
			lastErr = fmt.Errorf("temp dir %s is too long for an ssh ControlPath socket", dir)
			continue
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("chmod bench temp dir: %w", err)
		}
		return dir, nil
	}
	return "", fmt.Errorf("create bench temp dir: %w", lastErr)
}

func childEnv(base []string, tracePath string) []string {
	env := make([]string, 0, len(base)+1)
	prefix := timing.EnvTraceFile + "="
	for _, kv := range base {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		env = append(env, kv)
	}
	return append(env, prefix+tracePath)
}

// Dir is the driver's private directory (removed by Close).
func (d *OpenSSHDriver) Dir() string { return d.dir }

// ConfigPath is the generated ssh config passed to every invocation with -F.
func (d *OpenSSHDriver) ConfigPath() string { return d.configPath }

// PublicKey implements SSHDriver.
func (d *OpenSSHDriver) PublicKey() string { return d.pubKey }

// MuxSupported implements SSHDriver. Windows OpenSSH has no ControlMaster.
func (d *OpenSSHDriver) MuxSupported() bool { return d.mux }

func (d *OpenSSHDriver) baseArgs() []string {
	return []string{
		"-F", d.configPath,
		"-o", "BatchMode=yes",
		"-o", fmt.Sprintf("ConnectTimeout=%d", sshConnectTimeoutSecs),
	}
}

func (d *OpenSSHDriver) freshArgs() []string {
	if !d.mux {
		return nil
	}
	return []string{"-o", "ControlMaster=no", "-o", "ControlPath=none"}
}

// muxClientArgs makes ssh use the existing master and never become one.
// ControlPersist=no only matters if the master is gone and ssh connects on its
// own: with ControlPersist set, OpenSSH sends the ProxyCommand's stderr to
// /dev/null, which would hide ssh-proxy's error from our error message.
func (d *OpenSSHDriver) muxClientArgs() []string {
	if !d.mux {
		return nil
	}
	return []string{"-o", "ControlMaster=no", "-o", "ControlPersist=no"}
}

func (d *OpenSSHDriver) connectArgs(host string) []string {
	args := append(d.baseArgs(), d.freshArgs()...)
	return append(args, host, "true")
}

func (d *OpenSSHDriver) execArgs(host string) []string {
	args := append(d.baseArgs(), d.muxClientArgs()...)
	return append(args, host, "true")
}

func (d *OpenSSHDriver) masterArgs(host string) []string {
	// ControlPersist=no keeps the master in the foreground as our child (the
	// rendered config's ControlPersist would fork it into the background) and
	// ends it with its own session. That session is a remote `cat` reading our
	// stdin pipe, so if the bench is killed the pipe closes, cat exits and the
	// master goes away instead of keeping the sandbox busy (-N would not).
	args := append(d.baseArgs(), "-o", "ControlMaster=yes", "-o", "ControlPersist=no", "-T")
	return append(args, host, "cat")
}

func (d *OpenSSHDriver) controlArgs(op, host string) []string {
	return []string{"-F", d.configPath, "-o", "BatchMode=yes", "-O", op, host}
}

func (d *OpenSSHDriver) rttArgs(host string) []string {
	args := append(d.baseArgs(), d.muxClientArgs()...)
	return append(args, "-T", host, "cat")
}

func (d *OpenSSHDriver) sftpArgs(host, batchPath string) []string {
	args := []string{
		"-F", d.configPath,
		"-S", d.sshPath,
		"-o", "BatchMode=yes",
		"-o", fmt.Sprintf("ConnectTimeout=%d", sshConnectTimeoutSecs),
	}
	args = append(args, d.muxClientArgs()...)
	return append(args, "-b", batchPath, host)
}

// Connect implements SSHDriver.
func (d *OpenSSHDriver) Connect(ctx context.Context, host string) (time.Duration, []timing.Phase, error) {
	_ = os.Remove(d.tracePath)
	wall, err := d.runTimed(ctx, connectDeadline, d.sshPath, d.connectArgs(host), "ssh "+host+" true", "")
	if err != nil {
		phases, trace := d.readTrace(0)
		if trace != nil && trace.Error != "" {
			err = fmt.Errorf("%w (ssh-proxy: %s)", err, trace.Error)
		}
		return wall, phases, err
	}
	phases, _ := d.readTrace(traceWait)
	return wall, phases, nil
}

// readTrace returns the phases of the last trace line, polling up to wait for
// the file to appear. A missing or unreadable trace yields nil.
func (d *OpenSSHDriver) readTrace(wait time.Duration) ([]timing.Phase, *timing.Trace) {
	deadline := time.Now().Add(wait)
	for {
		traces, err := timing.ReadTraces(d.tracePath)
		if err == nil && len(traces) > 0 {
			t := traces[len(traces)-1]
			return t.Phases, &t
		}
		if time.Now().After(deadline) {
			return nil, nil
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// Exec implements SSHDriver.
func (d *OpenSSHDriver) Exec(ctx context.Context, host string) (time.Duration, error) {
	wall, err := d.runTimed(ctx, execDeadline, d.sshPath, d.execArgs(host), "ssh "+host+" true (mux)", "")
	if err != nil {
		return wall, err
	}
	return wall, d.verifyMaster(ctx, host)
}

// OpenMaster implements SSHDriver.
func (d *OpenSSHDriver) OpenMaster(ctx context.Context, host string) error {
	if !d.mux {
		return errors.New("ssh connection multiplexing is not supported on this platform")
	}
	d.mu.Lock()
	existing := d.master
	d.mu.Unlock()
	if existing != nil {
		_ = d.CloseMaster(ctx, existing.host)
	}

	errFile, err := os.Create(filepath.Join(d.dir, "master.stderr"))
	if err != nil {
		return fmt.Errorf("create master stderr log: %w", err)
	}
	cmd := exec.Command(d.sshPath, d.masterArgs(host)...)
	cmd.Env = d.env
	cmd.Dir = d.dir
	cmd.Stderr = errFile
	isolate(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = errFile.Close()
		return fmt.Errorf("start ssh control master for %s: %w", host, err)
	}
	if err := cmd.Start(); err != nil {
		_ = errFile.Close()
		return fmt.Errorf("start ssh control master for %s: %w", host, err)
	}
	m := &masterProc{host: host, cmd: cmd, errFile: errFile, stdin: stdin, done: make(chan struct{})}
	go func() {
		m.waitErr = cmd.Wait()
		close(m.done)
	}()
	d.mu.Lock()
	d.master = m
	d.mu.Unlock()

	wctx, cancel := context.WithTimeout(ctx, masterDeadline)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-m.done:
			d.mu.Lock()
			d.master = nil
			d.mu.Unlock()
			_ = errFile.Close()
			return fmt.Errorf("ssh control master for %s exited: %v%s", host, m.waitErr, stderrTail(errFile.Name()))
		case <-wctx.Done():
			_ = d.CloseMaster(context.WithoutCancel(ctx), host)
			return fmt.Errorf("ssh control master for %s not ready: %w", host, wctx.Err())
		case <-tick.C:
			if d.checkMaster(wctx, host) == nil {
				return nil
			}
		}
	}
}

func (d *OpenSSHDriver) checkMaster(ctx context.Context, host string) error {
	_, err := d.runTimed(ctx, controlDeadline, d.sshPath, d.controlArgs("check", host), "ssh -O check "+host, "")
	return err
}

// verifyMaster fails the sample when a master was open but is gone: ssh with
// ControlMaster=no silently falls back to a fresh connection, which would
// make the sample measure the wrong thing.
func (d *OpenSSHDriver) verifyMaster(ctx context.Context, host string) error {
	d.mu.Lock()
	m := d.master
	d.mu.Unlock()
	if m == nil || m.host != host {
		return nil
	}
	if err := d.checkMaster(ctx, host); err != nil {
		return fmt.Errorf("ssh control master for %s is gone, sample did not use it: %w", host, err)
	}
	return nil
}

// CloseMaster implements SSHDriver. It asks the master to exit, then kills it
// if it has not exited within a few seconds.
func (d *OpenSSHDriver) CloseMaster(ctx context.Context, host string) error {
	d.mu.Lock()
	m := d.master
	if m == nil || (host != "" && m.host != host) {
		d.mu.Unlock()
		return nil
	}
	d.master = nil
	d.mu.Unlock()

	ctx = context.WithoutCancel(ctx)
	_, _ = d.runTimed(ctx, controlDeadline, d.sshPath, d.controlArgs("exit", m.host), "ssh -O exit "+m.host, "")
	_ = m.stdin.Close()

	var err error
	select {
	case <-m.done:
	case <-time.After(5 * time.Second):
		_ = killGroup(m.cmd)
		select {
		case <-m.done:
		case <-time.After(5 * time.Second):
			err = fmt.Errorf("ssh control master for %s (pid %d) did not exit", m.host, m.cmd.Process.Pid)
		}
	}
	_ = m.errFile.Close()
	return err
}

// RoundTrips implements SSHDriver.
func (d *OpenSSHDriver) RoundTrips(ctx context.Context, host string, n int) (_ []time.Duration, retErr error) {
	if n < 1 {
		return nil, nil
	}
	cctx, cancel := context.WithTimeout(ctx, rttBaseDeadline+time.Duration(n)*rttPerPing)
	defer cancel()

	errFile, err := os.CreateTemp(d.dir, "stderr-*")
	if err != nil {
		return nil, fmt.Errorf("create stderr log: %w", err)
	}
	defer os.Remove(errFile.Name())
	defer errFile.Close()

	args := d.rttArgs(host)
	cmd := d.command(cctx, d.sshPath, args...)
	cmd.Stderr = errFile
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ssh %s cat: %w", host, err)
	}
	started := true
	defer func() {
		if started && retErr != nil {
			cancel()
			_ = cmd.Wait()
			retErr = fmt.Errorf("%w%s", retErr, stderrTail(errFile.Name()))
		}
	}()

	token, err := randomHex(6)
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(stdout)
	out := make([]time.Duration, 0, n)
	// i == -1 is the unmeasured warm-up ping.
	for i := -1; i < n; i++ {
		line := fmt.Sprintf("mbb-%s-%d\n", token, i)
		start := time.Now()
		if _, err := io.WriteString(stdin, line); err != nil {
			return out, fmt.Errorf("round trip %d on %s: write: %w", i+1, host, err)
		}
		got, err := reader.ReadString('\n')
		elapsed := time.Since(start)
		if err != nil {
			if cctx.Err() != nil {
				err = cctx.Err()
			}
			return out, fmt.Errorf("round trip %d on %s: read: %w", i+1, host, err)
		}
		if got != line {
			return out, fmt.Errorf("round trip %d on %s: echoed %q, want %q", i+1, host, strings.TrimSpace(got), strings.TrimSpace(line))
		}
		if i >= 0 {
			out = append(out, elapsed)
		}
	}
	_ = stdin.Close()
	_, _ = io.Copy(io.Discard, reader)
	started = false
	if err := cmd.Wait(); err != nil {
		return out, fmt.Errorf("ssh %s cat: %w%s", host, err, stderrTail(errFile.Name()))
	}
	if err := d.verifyMaster(ctx, host); err != nil {
		return out, err
	}
	return out, nil
}

var sftpSafePath = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// Upload implements SSHDriver.
func (d *OpenSSHDriver) Upload(ctx context.Context, host, localPath, remotePath string) (time.Duration, error) {
	return d.transfer(ctx, host, "put", localPath, remotePath)
}

// Download implements SSHDriver.
func (d *OpenSSHDriver) Download(ctx context.Context, host, remotePath, localPath string) (time.Duration, error) {
	return d.transfer(ctx, host, "get", localPath, remotePath)
}

// transfer runs one sftp batch command. sftp runs in the local file's directory
// and refers to it by base name, so no path quoting or glob escaping is needed.
func (d *OpenSSHDriver) transfer(ctx context.Context, host, op, localPath, remotePath string) (time.Duration, error) {
	localDir, localName := filepath.Dir(localPath), filepath.Base(localPath)
	if !sftpSafePath.MatchString(localName) || !sftpSafePath.MatchString(remotePath) {
		return 0, fmt.Errorf("sftp %s: unsupported characters in %q or %q", op, localName, remotePath)
	}
	var line string
	if op == "put" {
		line = fmt.Sprintf("%s %s %s\n", op, localName, remotePath)
	} else {
		line = fmt.Sprintf("%s %s %s\n", op, remotePath, localName)
	}
	batchPath := filepath.Join(d.dir, "sftp-batch")
	if err := os.WriteFile(batchPath, []byte(line), 0o600); err != nil {
		return 0, fmt.Errorf("write sftp batch file: %w", err)
	}
	wall, err := d.runTimed(ctx, transferDeadline, d.sftpPath, d.sftpArgs(host, batchPath), "sftp "+strings.TrimSpace(line), localDir)
	if err != nil {
		return wall, err
	}
	return wall, d.verifyMaster(ctx, host)
}

// command builds a child that runs in its own process group (see isolate).
// When ctx ends the whole group is asked to stop, so the ProxyCommand goes with
// the ssh that started it; the child itself is killed if it has not exited
// after WaitDelay.
func (d *OpenSSHDriver) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = d.env
	cmd.Dir = d.dir
	cmd.WaitDelay = 5 * time.Second
	isolate(cmd)
	cmd.Cancel = func() error { return stopGroup(cmd) }
	return cmd
}

// runTimed runs a command to completion with stderr captured to a file (not a
// pipe: the ProxyCommand child inherits ssh's stderr and could otherwise keep
// Wait blocked) and returns the process wall time.
func (d *OpenSSHDriver) runTimed(ctx context.Context, deadline time.Duration, name string, args []string, desc, dir string) (time.Duration, error) {
	cctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	errFile, err := os.CreateTemp(d.dir, "stderr-*")
	if err != nil {
		return 0, fmt.Errorf("create stderr log: %w", err)
	}
	defer os.Remove(errFile.Name())
	defer errFile.Close()

	cmd := d.command(cctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stderr = errFile

	start := time.Now()
	err = cmd.Run()
	wall := time.Since(start)
	if err != nil {
		if cctx.Err() != nil && ctx.Err() == nil {
			err = fmt.Errorf("timed out after %s: %w", deadline, err)
		} else if ctx.Err() != nil {
			err = fmt.Errorf("%w: %w", ctx.Err(), err)
		}
		return wall, fmt.Errorf("%s: %w%s", desc, err, stderrTail(errFile.Name()))
	}
	return wall, nil
}

// stderrTail returns ": <last lines of the file>" or "" when it is empty.
func stderrTail(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	const maxBytes = 800
	text := strings.TrimSpace(string(data))
	if text == "" {
		return ""
	}
	if len(text) > maxBytes {
		text = "..." + text[len(text)-maxBytes:]
	}
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return ": " + strings.Join(lines, " | ")
}

// Close implements SSHDriver.
func (d *OpenSSHDriver) Close() error {
	var err error
	d.closeOnce.Do(func() {
		err = d.CloseMaster(context.Background(), "")
		if rmErr := os.RemoveAll(d.dir); rmErr != nil && err == nil {
			err = fmt.Errorf("remove bench temp dir: %w", rmErr)
		}
	})
	return err
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random id: %w", err)
	}
	return hex.EncodeToString(b), nil
}
