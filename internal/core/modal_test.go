package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"modalbox/internal/store"
	"modalbox/internal/types"
)

type fakeExecCall struct {
	cmd    []string
	params *modal.SandboxExecParams
}

type fakeSandbox struct {
	mu sync.Mutex

	id             string
	persistent     bool
	paused         bool
	terminated     bool
	exitCode       int
	tunnels        map[int]string
	tunnelsErr     error
	snapshotID     string
	exitSnapshotID string

	resumeDelay         time.Duration
	waitReadyDelay      time.Duration
	waitReadyErr        error
	snapshotErr         error
	exitSnapshotErr     error
	execCalls           []fakeExecCall
	execHandler         func(ctx context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error)
	pauseCalls          atomic.Int32
	resumeCalls         atomic.Int32
	termCalls           atomic.Int32
	snapCalls           atomic.Int32
	exitSnapCalls       atomic.Int32
	lastDrainDur        time.Duration
	lastExitSnapTimeout time.Duration
}

func (f *fakeSandbox) ID() string { return f.id }

func (f *fakeSandbox) WaitUntilReady(ctx context.Context, _ time.Duration) error {
	f.mu.Lock()
	delay := f.waitReadyDelay
	customErr := f.waitReadyErr
	f.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if customErr != nil {
		return customErr
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.terminated {
		return modal.NotFoundError{Exception: "sandbox terminated"}
	}
	if f.paused {
		return modal.SandboxPaused{Exception: "sandbox is paused"}
	}
	return nil
}

func (f *fakeSandbox) ExperimentalPause(_ context.Context, drainTimeout time.Duration) error {
	f.pauseCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDrainDur = drainTimeout
	f.paused = true
	return nil
}

func (f *fakeSandbox) ExperimentalResume(ctx context.Context) error {
	f.resumeCalls.Add(1)
	if f.resumeDelay > 0 {
		select {
		case <-time.After(f.resumeDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = false
	return nil
}

func (f *fakeSandbox) Poll(_ context.Context) (*int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.terminated {
		code := f.exitCode
		return &code, nil
	}
	// Matches Modal SDK v0.12.0: Poll returns (nil, nil) for both running and paused persistent sandboxes.
	return nil, nil
}

func (f *fakeSandbox) Terminate(_ context.Context, _ bool) (int, error) {
	f.termCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated = true
	return f.exitCode, nil
}

func (f *fakeSandbox) Tunnels(_ context.Context, _ time.Duration) (map[int]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tunnelsErr != nil {
		return nil, f.tunnelsErr
	}
	cp := make(map[int]string, len(f.tunnels))
	for k, v := range f.tunnels {
		cp[k] = v
	}
	return cp, nil
}

func (f *fakeSandbox) SnapshotFilesystem(_ context.Context) (string, error) {
	f.snapCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapshotErr != nil {
		return "", f.snapshotErr
	}
	if f.snapshotID == "" {
		f.snapshotID = "im-snap-" + f.id
	}
	return f.snapshotID, nil
}

func (f *fakeSandbox) ExperimentalGetExitSnapshot(ctx context.Context, timeout time.Duration) (string, error) {
	f.exitSnapCalls.Add(1)
	f.mu.Lock()
	f.lastExitSnapTimeout = timeout
	err := f.exitSnapshotErr
	snapID := f.exitSnapshotID
	f.mu.Unlock()

	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if snapID == "" {
		return "", modal.NotFoundError{Exception: "no exit snapshot available"}
	}
	return snapID, nil
}

func (f *fakeSandbox) Exec(ctx context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error) {
	var pCopy modal.SandboxExecParams
	if params != nil {
		pCopy = *params
		if params.Env != nil {
			pCopy.Env = make(map[string]string, len(params.Env))
			for k, v := range params.Env {
				pCopy.Env[k] = v
			}
		}
	}
	f.mu.Lock()
	f.execCalls = append(f.execCalls, fakeExecCall{
		cmd:    append([]string(nil), cmd...),
		params: &pCopy,
	})
	handler := f.execHandler
	f.mu.Unlock()

	if handler != nil {
		return handler(ctx, cmd, params)
	}
	return &types.ExecPipes{
		Stdin:  nopWriteCloser{},
		Stdout: io.NopCloser(strings.NewReader("")),
		Stderr: io.NopCloser(strings.NewReader("")),
		WaitContextFunc: func(context.Context) (int, error) {
			return 0, nil
		},
	}, nil
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

type fakeBackend struct {
	mu sync.Mutex

	sandboxes       map[string]*fakeSandbox
	createReqs      []sandboxCreateRequest
	createErrs      []error
	createSeq       int
	createDelay     time.Duration
	failFirstExpOpt bool
	failExpOptMsg   string
	nextTunnelsErr  error
	checkAppErr     error
	closed          bool
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		sandboxes: make(map[string]*fakeSandbox),
	}
}

func (b *fakeBackend) CheckApp(_ context.Context, _ string) error {
	return b.checkAppErr
}

func (b *fakeBackend) CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error) {
	if b.createDelay > 0 {
		select {
		case <-time.After(b.createDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	// Snapshot request deeply enough for test assertions.
	reqCopy := req
	if req.Secrets != nil {
		reqCopy.Secrets = append([]string(nil), req.Secrets...)
	}
	if req.Params != nil {
		pCopy := *req.Params
		if req.Params.ExperimentalOptions != nil {
			pCopy.ExperimentalOptions = make(map[string]any, len(req.Params.ExperimentalOptions))
			for k, v := range req.Params.ExperimentalOptions {
				pCopy.ExperimentalOptions[k] = v
			}
		}
		if req.Params.Env != nil {
			pCopy.Env = make(map[string]string, len(req.Params.Env))
			for k, v := range req.Params.Env {
				pCopy.Env[k] = v
			}
		}
		reqCopy.Params = &pCopy
	}
	b.createReqs = append(b.createReqs, reqCopy)

	if len(b.createErrs) > 0 {
		err := b.createErrs[0]
		b.createErrs = b.createErrs[1:]
		if err != nil {
			return nil, err
		}
	}

	if b.failFirstExpOpt {
		b.failFirstExpOpt = false
		msg := b.failExpOptMsg
		if msg == "" {
			msg = "unknown experimental option: resume_on_connect"
		}
		return nil, modal.InvalidError{Exception: msg}
	}

	b.createSeq++
	prefix := "sb-"
	if req.Params.ExperimentalPersistent {
		prefix = "sx-"
	}
	id := fmt.Sprintf("%s%03d", prefix, b.createSeq)
	port := types.DefaultEncryptedPort
	if len(req.Params.EncryptedPorts) > 0 {
		port = req.Params.EncryptedPorts[0]
	}

	tunnelsErr := b.nextTunnelsErr
	b.nextTunnelsErr = nil

	sb := &fakeSandbox{
		id:         id,
		persistent: req.Params.ExperimentalPersistent,
		tunnels: map[int]string{
			port: fmt.Sprintf("https://%s.modal.host", id),
		},
		tunnelsErr: tunnelsErr,
	}
	b.sandboxes[id] = sb
	return sb, nil
}

func (b *fakeBackend) GetSandbox(_ context.Context, sandboxID string) (sandboxHandle, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sb, ok := b.sandboxes[sandboxID]
	if !ok {
		return nil, modal.NotFoundError{Exception: "sandbox not found: " + sandboxID}
	}
	return sb, nil
}

func (b *fakeBackend) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
}

func TestNewModalClientLazyDialOffline(t *testing.T) {
	emptyResolver := &CredentialResolver{
		Getenv:         func(string) string { return "" },
		KeychainLookup: func(string, string) (string, error) { return "", errors.New("unavailable") },
		ReadFile:       func(string) ([]byte, error) { return nil, errors.New("not found") },
		UserHomeDir:    func() (string, error) { return t.TempDir(), nil },
	}

	// Construction succeeds even when no credentials exist (for offline commands like ls/doctor).
	client, err := NewModalClient(&types.Config{}, WithLockDir(t.TempDir()), withCredentialResolver(emptyResolver))
	if err != nil {
		t.Fatalf("NewModalClient offline error = %v", err)
	}
	defer client.Close()

	// CheckAuth triggers lazy credential resolution and reports ErrAuthRequired.
	if err := client.CheckAuth(context.Background()); !errors.Is(err, types.ErrAuthRequired) {
		t.Fatalf("CheckAuth error = %v, want %v", err, types.ErrAuthRequired)
	}
}

func TestModalClientPersistentLifecycleAndFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	fb.failFirstExpOpt = true // Verify automatic retry fallback on unknown experimental option.

	client, err := NewModalClient(
		&types.Config{AppName: "custom-app"},
		WithCredentials(&Credentials{TokenID: "ak-test", TokenSecret: "as-test", Source: "env"}),
		WithImageScripts("#!/bin/sh\necho init\n", "#!/bin/sh\necho docker\n"),
		WithStore(st),
		WithLockDir(t.TempDir()),
		withBackend(fb),
	)
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}
	defer client.Close()

	if err := client.CheckAuth(ctx); err != nil {
		t.Fatalf("CheckAuth error = %v", err)
	}

	box, err := client.Create(ctx, types.CreateOpts{
		Name:      "api",
		Profile:   types.ProfileDev,
		Services:  []string{"t3"},
		Secrets:   []string{"anthropic-key"},
		SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA test@mac",
	})
	if err != nil {
		t.Fatalf("Create(dev) error = %v", err)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("store.CreateBox error = %v", err)
	}

	// Verify fallback retried once (2 CreateSandbox calls).
	if len(fb.createReqs) != 2 {
		t.Fatalf("createReqs count = %d, want 2 (initial + fallback)", len(fb.createReqs))
	}
	first := fb.createReqs[0]
	if !first.Params.ExperimentalPersistent || first.Params.Runtime != modal.SandboxRuntimeVM {
		t.Fatalf("first create params wrong: %+v", first.Params)
	}
	if first.Params.Timeout != 0 || first.Params.IdleTimeout != 0 || first.Params.Env != nil || first.Params.Name != "" || first.Params.Tags != nil {
		t.Fatalf("persistent create violated v0.12.0 constraints: %+v", first.Params)
	}
	if first.Params.CPU != 0.5 || first.Params.MemoryMiB != 512 {
		t.Fatalf("dev floors mismatch: cpu=%v mem=%d", first.Params.CPU, first.Params.MemoryMiB)
	}
	if first.Params.ExperimentalOptions["drain_timeout_secs"] != 30 ||
		first.Params.ExperimentalOptions["resume_on_connect"] != true ||
		first.Params.ExperimentalOptions["persistent_sandbox_session_idle_timeout"] != "1800" ||
		first.Params.ExperimentalOptions["persistent_sandbox_session_timeout"] != "86400" {
		t.Fatalf("unexpected initial ExperimentalOptions: %+v", first.Params.ExperimentalOptions)
	}
	if first.Image.RegistryTag != "ubuntu:24.04" || len(first.Image.DockerfileCommands) == 0 {
		t.Fatalf("expected default ubuntu:24.04 DockerfileCommands, got %+v", first.Image)
	}

	second := fb.createReqs[1]
	if len(second.Params.ExperimentalOptions) != 1 || second.Params.ExperimentalOptions["drain_timeout_secs"] != 30 {
		t.Fatalf("fallback ExperimentalOptions = %+v, want only drain_timeout_secs:30", second.Params.ExperimentalOptions)
	}
	if len(second.Secrets) != 1 || second.Secrets[0] != "anthropic-key" {
		t.Fatalf("secrets = %v, want [anthropic-key]", second.Secrets)
	}
	if !reflect.DeepEqual(box.Secrets, []string{"anthropic-key"}) {
		t.Fatalf("box.Secrets = %v, want [anthropic-key]", box.Secrets)
	}

	// Verify bootstrap exec ran immediately on persistent sandbox.
	sb := fb.sandboxes[box.SandboxID]
	if len(sb.execCalls) != 1 {
		t.Fatalf("bootstrap execCalls = %d, want 1", len(sb.execCalls))
	}
	boot := sb.execCalls[0]
	if len(boot.cmd) != 2 || boot.cmd[0] != "/usr/local/bin/modalbox-init" || boot.cmd[1] != "--bootstrap" {
		t.Fatalf("bootstrap cmd = %v", boot.cmd)
	}
	if boot.params.Env["MODALBOX_SSH_PUBKEY"] == "" ||
		boot.params.Env["MODALBOX_AUTH_TOKEN"] != box.AuthToken ||
		boot.params.Env["MODALBOX_SERVICES"] != "t3" ||
		boot.params.Env["MODALBOX_PORT"] != "3773" ||
		boot.params.Env["MODALBOX_RUNTIME"] != string(types.RuntimeVM) {
		t.Fatalf("bootstrap env mismatch: %+v", boot.params.Env)
	}

	// Verify RefreshStatus when running.
	status, err := client.RefreshStatus(ctx, box)
	if err != nil || status != types.StatusRunning {
		t.Fatalf("RefreshStatus(running) = (%q, %v), want running", status, err)
	}

	// Fast path EnsureRunning does NOT call ExperimentalResume.
	wokenFast, err := client.EnsureRunning(ctx, box)
	if err != nil {
		t.Fatalf("EnsureRunning fast path error = %v", err)
	}
	if sb.resumeCalls.Load() != 0 || wokenFast.Status != types.StatusRunning {
		t.Fatalf("fast path resumeCalls=%d status=%s", sb.resumeCalls.Load(), wokenFast.Status)
	}

	// Pause persistent box.
	pausedBox, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause error = %v", err)
	}
	if pausedBox.Status != types.StatusPaused || sb.pauseCalls.Load() != 1 || sb.lastDrainDur != 30*time.Second {
		t.Fatalf("Pause mismatch: status=%s calls=%d drain=%v", pausedBox.Status, sb.pauseCalls.Load(), sb.lastDrainDur)
	}
	storedPaused, err := st.GetBox(ctx, "api")
	if err != nil || storedPaused.Status != types.StatusPaused {
		t.Fatalf("store status after Pause = (%+v, %v), want paused", storedPaused, err)
	}

	// RefreshStatus detects paused persistent sandbox even when Poll returns (nil, nil).
	status, err = client.RefreshStatus(ctx, pausedBox)
	if err != nil || status != types.StatusPaused {
		t.Fatalf("RefreshStatus(paused) = (%q, %v), want paused", status, err)
	}

	// Concurrent EnsureRunning deduplication: 10 goroutines wake the paused box simultaneously.
	sb.resumeDelay = 25 * time.Millisecond
	pausedBox.TunnelURL = "" // Also verify tunnel URL is refreshed on wake.
	_ = st.UpdateBox(ctx, pausedBox)

	const callers = 10
	var wg sync.WaitGroup
	results := make([]*types.Box, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = client.EnsureRunning(ctx, cloneBox(pausedBox))
		}(i)
	}
	wg.Wait()

	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent EnsureRunning[%d] error = %v", i, errs[i])
		}
		if results[i].Status != types.StatusRunning || results[i].TunnelURL != "https://sx-001.modal.host" {
			t.Fatalf("concurrent EnsureRunning[%d] = %+v", i, results[i])
		}
	}
	if got := sb.resumeCalls.Load(); got != 1 {
		t.Fatalf("ExperimentalResume calls under %d concurrent wakes = %d, want 1", callers, got)
	}

	// ExecStream pipes stdio and returns exit codes cleanly.
	sb.execHandler = func(_ context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error) {
		var stdinBuf bytes.Buffer
		return &types.ExecPipes{
			Stdin:  &bufferWriteCloser{buf: &stdinBuf},
			Stdout: io.NopCloser(strings.NewReader("hello-stdout")),
			Stderr: io.NopCloser(strings.NewReader("hello-stderr")),
			WaitContextFunc: func(context.Context) (int, error) {
				if cmd[0] == "fail" {
					return 42, nil
				}
				return 0, nil
			},
		}, nil
	}

	pipes, err := client.ExecStream(ctx, results[0], []string{"/usr/sbin/sshd", "-i"}, &types.ExecOpts{
		Workdir: "/home/dev",
		Env:     map[string]string{"FOO": "bar"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ExecStream error = %v", err)
	}
	outBytes, _ := io.ReadAll(pipes.Stdout)
	errBytes, _ := io.ReadAll(pipes.Stderr)
	if string(outBytes) != "hello-stdout" || string(errBytes) != "hello-stderr" {
		t.Fatalf("ExecStream outputs = (%q, %q)", string(outBytes), string(errBytes))
	}
	if err := pipes.Wait(); err != nil {
		t.Fatalf("pipes.Wait() error = %v", err)
	}

	failPipes, err := client.ExecStream(ctx, results[0], []string{"fail"}, nil)
	if err != nil {
		t.Fatalf("ExecStream(fail) error = %v", err)
	}
	var exitErr *types.ExitError
	if err := failPipes.Wait(); !errors.As(err, &exitErr) || exitErr.Code != 42 {
		t.Fatalf("failPipes.Wait() = %v, want ExitError(42)", err)
	}

	// TunnelURL lookup.
	tURL, err := client.TunnelURL(ctx, results[0])
	if err != nil || tURL != "https://sx-001.modal.host" {
		t.Fatalf("TunnelURL = (%q, %v)", tURL, err)
	}

	// Terminate & verify RefreshStatus returns stopped.
	if err := client.Terminate(ctx, results[0]); err != nil {
		t.Fatalf("Terminate error = %v", err)
	}
	status, err = client.RefreshStatus(ctx, results[0])
	if err != nil || status != types.StatusStopped {
		t.Fatalf("RefreshStatus(terminated) = (%q, %v), want stopped", status, err)
	}
}

func TestModalClientImageConstructionVariants(t *testing.T) {
	ctx := context.Background()
	fb := newFakeBackend()
	client, err := NewModalClient(&types.Config{}, WithLockDir(t.TempDir()), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	if _, err := client.Create(ctx, types.CreateOpts{Name: "from-id", Profile: types.ProfileLite, Image: "im-abc123"}); err != nil {
		t.Fatalf("Create(im-abc123) error = %v", err)
	}
	if _, err := client.Create(ctx, types.CreateOpts{Name: "from-reg", Profile: types.ProfileLite, Image: "ghcr.io/org/dev:latest"}); err != nil {
		t.Fatalf("Create(registry) error = %v", err)
	}

	if len(fb.createReqs) != 2 {
		t.Fatalf("createReqs = %d, want 2", len(fb.createReqs))
	}
	if fb.createReqs[0].Image.ImageID != "im-abc123" || fb.createReqs[0].Params.Runtime != modal.SandboxRuntimeGVisor {
		t.Fatalf("image from ID req = %+v", fb.createReqs[0])
	}
	if fb.createReqs[1].Image.RegistryTag != "ghcr.io/org/dev:latest" || len(fb.createReqs[1].Image.DockerfileCommands) != 0 {
		t.Fatalf("image from registry req = %+v", fb.createReqs[1])
	}
}

func TestModalClientGPUV1FallbackLifecycleAndConcurrency(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	client, err := NewModalClient(
		&types.Config{AppName: "modalbox"},
		WithStore(st),
		WithLockDir(t.TempDir()),
		withBackend(fb),
	)
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	// Create GPU box.
	box, err := client.Create(ctx, types.CreateOpts{
		Name:      "train",
		Profile:   types.ProfileGPU,
		GPU:       "a100-80gb:2",
		IdleSecs:  450,
		Services:  []string{"t3"},
		Secrets:   []string{"hf-token"},
		SSHPubKey: "ssh-ed25519 AAAAC3Nza test@gpu",
	})
	if err != nil {
		t.Fatalf("Create(gpu) error = %v", err)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("store.CreateBox error = %v", err)
	}

	if box.IsPersistent() {
		t.Fatalf("expected non-persistent sb-* sandbox ID for GPU, got %s", box.SandboxID)
	}
	if !reflect.DeepEqual(box.Secrets, []string{"hf-token"}) {
		t.Fatalf("box.Secrets = %v, want [hf-token]", box.Secrets)
	}
	createReq := fb.createReqs[0]
	if createReq.Params.ExperimentalPersistent || createReq.Params.Runtime != modal.SandboxRuntimeGVisor ||
		createReq.Params.GPU != "A100-80GB:2" || createReq.Params.IdleTimeout != 450*time.Second ||
		createReq.Params.Timeout != types.DefaultSessionSecs*time.Second ||
		createReq.Params.Env["MODALBOX_SSH_PUBKEY"] == "" ||
		createReq.Params.Env["MODALBOX_AUTH_TOKEN"] != box.AuthToken ||
		createReq.Params.Env["MODALBOX_RUNTIME"] != string(types.RuntimeGVisor) ||
		createReq.Params.ExperimentalOptions["enable_exit_snapshot"] != true {
		t.Fatalf("unexpected GPU create params: %+v", createReq.Params)
	}
	firstSB := fb.sandboxes[box.SandboxID]
	if len(firstSB.execCalls) != 0 {
		t.Fatalf("GPU V1 sandbox should pass env directly without bootstrap exec, got %d exec calls", len(firstSB.execCalls))
	}

	// Snapshot failure during Pause must NOT terminate the running GPU sandbox.
	firstSB.snapshotErr = errors.New("temporary snapshot error")
	if _, err := client.Pause(ctx, box); err == nil {
		t.Fatalf("expected Pause error when SnapshotFilesystem fails")
	}
	if firstSB.termCalls.Load() != 0 {
		t.Fatalf("Terminate must not be called when SnapshotFilesystem fails")
	}
	firstSB.snapshotErr = nil

	// Successful Pause snapshots filesystem and terminates the container.
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause(gpu) error = %v", err)
	}
	if paused.Status != types.StatusPaused || paused.SnapshotImageID == "" || firstSB.snapCalls.Load() != 2 || firstSB.termCalls.Load() != 1 {
		t.Fatalf("GPU Pause mismatch: %+v snapCalls=%d termCalls=%d", paused, firstSB.snapCalls.Load(), firstSB.termCalls.Load())
	}

	// RefreshStatus reports paused because SnapshotImageID is set.
	stVal, err := client.RefreshStatus(ctx, paused)
	if err != nil || stVal != types.StatusPaused {
		t.Fatalf("RefreshStatus(paused GPU) = (%q, %v), want paused", stVal, err)
	}

	// RefreshStatus reports stopped when SnapshotImageID is empty.
	noSnap := cloneBox(paused)
	noSnap.SnapshotImageID = ""
	stVal, err = client.RefreshStatus(ctx, noSnap)
	if err != nil || stVal != types.StatusStopped {
		t.Fatalf("RefreshStatus(stopped GPU without snapshot) = (%q, %v), want stopped", stVal, err)
	}

	// Concurrent EnsureRunning recreates GPU sandbox from SnapshotImageID EXACTLY ONCE.
	fb.createDelay = 25 * time.Millisecond
	const callers = 10
	var wg sync.WaitGroup
	woken := make([]*types.Box, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			woken[idx], errs[idx] = client.EnsureRunning(ctx, cloneBox(paused))
		}(i)
	}
	wg.Wait()

	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent GPU EnsureRunning[%d] error = %v", i, errs[i])
		}
		if woken[i].SandboxID == paused.SandboxID {
			t.Fatalf("caller %d did not receive recreated SandboxID", i)
		}
		if woken[i].SandboxID != woken[0].SandboxID || woken[i].TunnelURL != woken[0].TunnelURL || woken[i].Status != types.StatusRunning {
			t.Fatalf("caller %d got inconsistent box %+v vs caller 0 %+v", i, woken[i], woken[0])
		}
	}

	if len(fb.createReqs) != 2 {
		t.Fatalf("total CreateSandbox calls = %d, want 2 (1 initial + 1 snapshot recreate)", len(fb.createReqs))
	}
	recreateReq := fb.createReqs[1]
	if recreateReq.Image.ImageID != paused.SnapshotImageID || recreateReq.Params.GPU != "A100-80GB:2" ||
		recreateReq.Params.Runtime != modal.SandboxRuntimeGVisor ||
		!reflect.DeepEqual(recreateReq.Secrets, []string{"hf-token"}) ||
		recreateReq.Params.Env["MODALBOX_RUNTIME"] != string(types.RuntimeGVisor) ||
		recreateReq.Params.ExperimentalOptions["enable_exit_snapshot"] != true {
		t.Fatalf("recreate request mismatch: image=%+v secrets=%v params=%+v", recreateReq.Image, recreateReq.Secrets, recreateReq.Params)
	}

	// Verify SQLite store persisted the recreated SandboxID and TunnelURL.
	stored, err := st.GetBox(ctx, "train")
	if err != nil {
		t.Fatalf("store.GetBox(train) error = %v", err)
	}
	if stored.SandboxID != woken[0].SandboxID || stored.TunnelURL != woken[0].TunnelURL || stored.Status != types.StatusRunning {
		t.Fatalf("stored box not updated after GPU recreate: %+v", stored)
	}
}

type bufferWriteCloser struct {
	buf *bytes.Buffer
}

func (b *bufferWriteCloser) Write(p []byte) (int, error) { return b.buf.Write(p) }
func (b *bufferWriteCloser) Close() error                { return nil }

func TestModalClientGPUExitSnapshotFallbackAndAutoIdleRecovery(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	fb.failFirstExpOpt = true
	fb.failExpOptMsg = "unsupported option: enable_exit_snapshot"

	client, err := NewModalClient(
		&types.Config{AppName: "modalbox"},
		WithStore(st),
		WithLockDir(t.TempDir()),
		withBackend(fb),
	)
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	// Create GPU box: first attempt sends enable_exit_snapshot, second retries without ExperimentalOptions.
	box, err := client.Create(ctx, types.CreateOpts{
		Name:     "gpu-idle",
		Profile:  types.ProfileGPU,
		GPU:      "T4",
		Secrets:  []string{"hf-token", "wandb"},
		Services: []string{"t3"},
	})
	if err != nil {
		t.Fatalf("Create(gpu) with enable_exit_snapshot fallback error = %v", err)
	}
	if len(fb.createReqs) != 2 {
		t.Fatalf("createReqs = %d, want 2 (initial + fallback)", len(fb.createReqs))
	}
	if fb.createReqs[0].Params.ExperimentalOptions["enable_exit_snapshot"] != true {
		t.Fatalf("first GPU create missing enable_exit_snapshot: %+v", fb.createReqs[0].Params.ExperimentalOptions)
	}
	if fb.createReqs[1].Params.ExperimentalOptions != nil {
		t.Fatalf("fallback GPU create should omit ExperimentalOptions, got %+v", fb.createReqs[1].Params.ExperimentalOptions)
	}

	// Persist with an older snapshot ID, then simulate Modal auto-idle termination with a newer exit snapshot.
	box.SnapshotImageID = "im-older-snap"
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("store.CreateBox error = %v", err)
	}

	sb1 := fb.sandboxes[box.SandboxID]
	sb1.terminated = true
	sb1.exitCode = 0
	sb1.exitSnapshotID = "im-exit-auto-1"

	// Also verify enable_exit_snapshot fallback retry works during ensureGPURunning recreation.
	fb.failFirstExpOpt = true
	fb.failExpOptMsg = "invalid enable_exit_snapshot"

	woken, err := client.EnsureRunning(ctx, cloneBox(box))
	if err != nil {
		t.Fatalf("EnsureRunning after auto-idle error = %v", err)
	}
	if sb1.exitSnapCalls.Load() != 1 || sb1.lastExitSnapTimeout != exitSnapshotTimeout {
		t.Fatalf("ExperimentalGetExitSnapshot calls=%d timeout=%v, want 1 / %v", sb1.exitSnapCalls.Load(), sb1.lastExitSnapTimeout, exitSnapshotTimeout)
	}
	if woken.SnapshotImageID != "im-exit-auto-1" {
		t.Fatalf("woken.SnapshotImageID = %q, want im-exit-auto-1", woken.SnapshotImageID)
	}
	if woken.SandboxID == box.SandboxID || woken.Status != types.StatusRunning {
		t.Fatalf("unexpected woken GPU box: %+v", woken)
	}

	// Verify recreate used the newer exit snapshot, re-attached Secrets, set MODALBOX_RUNTIME, and retried without ExperimentalOptions.
	if len(fb.createReqs) != 4 {
		t.Fatalf("createReqs = %d, want 4 (2 create + 2 recreate with fallback)", len(fb.createReqs))
	}
	recreateInitial := fb.createReqs[2]
	recreateFallback := fb.createReqs[3]
	if recreateInitial.Image.ImageID != "im-exit-auto-1" ||
		recreateInitial.Params.ExperimentalOptions["enable_exit_snapshot"] != true ||
		!reflect.DeepEqual(recreateInitial.Secrets, []string{"hf-token", "wandb"}) ||
		recreateInitial.Params.Env["MODALBOX_RUNTIME"] != string(types.RuntimeGVisor) {
		t.Fatalf("recreate initial req mismatch: img=%+v secrets=%v env=%+v exp=%+v",
			recreateInitial.Image, recreateInitial.Secrets, recreateInitial.Params.Env, recreateInitial.Params.ExperimentalOptions)
	}
	if recreateFallback.Image.ImageID != "im-exit-auto-1" ||
		recreateFallback.Params.ExperimentalOptions != nil ||
		!reflect.DeepEqual(recreateFallback.Secrets, []string{"hf-token", "wandb"}) ||
		recreateFallback.Params.Env["MODALBOX_RUNTIME"] != string(types.RuntimeGVisor) {
		t.Fatalf("recreate fallback req mismatch: img=%+v secrets=%v env=%+v exp=%+v",
			recreateFallback.Image, recreateFallback.Secrets, recreateFallback.Params.Env, recreateFallback.Params.ExperimentalOptions)
	}

	// Now simulate another exit where ExperimentalGetExitSnapshot fails: must fall back gracefully to cur.SnapshotImageID.
	sb2 := fb.sandboxes[woken.SandboxID]
	sb2.terminated = true
	sb2.exitCode = 0
	sb2.exitSnapshotErr = modal.InvalidError{Exception: "exit snapshot unavailable"}

	woken2, err := client.EnsureRunning(ctx, cloneBox(woken))
	if err != nil {
		t.Fatalf("EnsureRunning fallback to previous snapshot error = %v", err)
	}
	if woken2.SandboxID == woken.SandboxID || woken2.SnapshotImageID != "im-exit-auto-1" {
		t.Fatalf("unexpected woken2 box: %+v", woken2)
	}
	if fb.createReqs[4].Image.ImageID != "im-exit-auto-1" {
		t.Fatalf("fallback recreate image = %q, want im-exit-auto-1", fb.createReqs[4].Image.ImageID)
	}
}

func TestModalClientGPURecreateOrphanCleanupOnTunnelFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	client, err := NewModalClient(
		&types.Config{AppName: "modalbox"},
		WithStore(st),
		WithLockDir(t.TempDir()),
		withBackend(fb),
	)
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	box, err := client.Create(ctx, types.CreateOpts{
		Name:    "gpu-orphan",
		Profile: types.ProfileGPU,
		GPU:     "L4",
	})
	if err != nil {
		t.Fatalf("Create(gpu) error = %v", err)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("store.CreateBox error = %v", err)
	}

	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause(gpu) error = %v", err)
	}

	// Force Tunnels() to fail on the recreated GPU sandbox.
	fb.nextTunnelsErr = errors.New("tunnel provisioning timeout")
	if _, err := client.EnsureRunning(ctx, cloneBox(paused)); err == nil {
		t.Fatalf("expected EnsureRunning error when Tunnels fails")
	}

	// Verify the newly created sandbox (sb-002) was terminated to avoid leaking a billing GPU container.
	orphanSB, ok := fb.sandboxes["sb-002"]
	if !ok {
		t.Fatalf("expected recreated sandbox sb-002 to have been created before tunnel failure")
	}
	if orphanSB.termCalls.Load() != 1 || !orphanSB.terminated {
		t.Fatalf("orphan GPU sandbox sb-002 was not cleaned up: termCalls=%d terminated=%v", orphanSB.termCalls.Load(), orphanSB.terminated)
	}

	// Store should still reflect the paused box state (sb-001).
	stored, err := st.GetBox(ctx, "gpu-orphan")
	if err != nil {
		t.Fatalf("store.GetBox error = %v", err)
	}
	if stored.SandboxID != paused.SandboxID || stored.Status != types.StatusPaused {
		t.Fatalf("store unexpectedly modified on tunnel failure: %+v", stored)
	}
}

func TestModalClientIdempotentGPUPause(t *testing.T) {
	ctx := context.Background()

	t.Run("already paused with snapshot is idempotent", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("store.Open error = %v", err)
		}
		defer st.Close()

		fb := newFakeBackend()
		client, err := NewModalClient(&types.Config{}, WithStore(st), WithLockDir(t.TempDir()), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}

		// Notice sb-gone is NOT even present in fb.sandboxes.
		pausedBox := &types.Box{
			Name:            "gpu-already-paused",
			SandboxID:       "sb-gone",
			Profile:         types.ProfileGPU,
			Runtime:         types.RuntimeGVisor,
			GPU:             "T4",
			Status:          types.StatusPaused,
			SnapshotImageID: "im-existing-snap",
		}
		if err := st.CreateBox(ctx, pausedBox); err != nil {
			t.Fatalf("store.CreateBox error = %v", err)
		}

		res, err := client.Pause(ctx, cloneBox(pausedBox))
		if err != nil {
			t.Fatalf("idempotent Pause error = %v", err)
		}
		if res.Status != types.StatusPaused || res.SnapshotImageID != "im-existing-snap" {
			t.Fatalf("unexpected Pause result: %+v", res)
		}
	})

	t.Run("missing sandbox on Modal with existing snapshot succeeds idempotently", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("store.Open error = %v", err)
		}
		defer st.Close()

		fb := newFakeBackend()
		client, err := NewModalClient(&types.Config{}, WithStore(st), WithLockDir(t.TempDir()), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}

		// Stale StatusRunning in store, sandbox GC'd on Modal, but SnapshotImageID exists.
		box := &types.Box{
			Name:            "gpu-gc",
			SandboxID:       "sb-notfound",
			Profile:         types.ProfileGPU,
			Runtime:         types.RuntimeGVisor,
			GPU:             "T4",
			Status:          types.StatusRunning,
			SnapshotImageID: "im-prior-snap",
		}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatalf("store.CreateBox error = %v", err)
		}

		res, err := client.Pause(ctx, cloneBox(box))
		if err != nil {
			t.Fatalf("Pause(NotFound with snapshot) error = %v", err)
		}
		if res.Status != types.StatusPaused || res.SnapshotImageID != "im-prior-snap" {
			t.Fatalf("unexpected Pause result: %+v", res)
		}
		stored, err := st.GetBox(ctx, "gpu-gc")
		if err != nil || stored.Status != types.StatusPaused {
			t.Fatalf("store not updated to paused: (%+v, %v)", stored, err)
		}
	})

	t.Run("exited GPU sandbox recovers exit snapshot on Pause", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("store.Open error = %v", err)
		}
		defer st.Close()

		fb := newFakeBackend()
		fb.sandboxes["sb-exited"] = &fakeSandbox{
			id:             "sb-exited",
			terminated:     true,
			exitCode:       0,
			exitSnapshotID: "im-exit-on-pause",
		}
		client, err := NewModalClient(&types.Config{}, WithStore(st), WithLockDir(t.TempDir()), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}

		box := &types.Box{
			Name:      "gpu-exited",
			SandboxID: "sb-exited",
			Profile:   types.ProfileGPU,
			Runtime:   types.RuntimeGVisor,
			GPU:       "T4",
			Status:    types.StatusRunning,
		}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatalf("store.CreateBox error = %v", err)
		}

		res, err := client.Pause(ctx, cloneBox(box))
		if err != nil {
			t.Fatalf("Pause(exited with exit snapshot) error = %v", err)
		}
		if res.Status != types.StatusPaused || res.SnapshotImageID != "im-exit-on-pause" {
			t.Fatalf("unexpected Pause result: %+v", res)
		}
		sb := fb.sandboxes["sb-exited"]
		if sb.snapCalls.Load() != 0 || sb.termCalls.Load() != 0 || sb.exitSnapCalls.Load() != 1 {
			t.Fatalf("expected only exit snapshot lookup, got snap=%d term=%d exitSnap=%d",
				sb.snapCalls.Load(), sb.termCalls.Load(), sb.exitSnapCalls.Load())
		}
		stored, err := st.GetBox(ctx, "gpu-exited")
		if err != nil || stored.Status != types.StatusPaused || stored.SnapshotImageID != "im-exit-on-pause" {
			t.Fatalf("store not updated with exit snapshot: (%+v, %v)", stored, err)
		}
	})

	t.Run("exited GPU sandbox with no snapshot returns ErrSandboxStopped", func(t *testing.T) {
		fb := newFakeBackend()
		fb.sandboxes["sb-dead"] = &fakeSandbox{
			id:         "sb-dead",
			terminated: true,
			exitCode:   1,
		}
		client, err := NewModalClient(&types.Config{}, WithLockDir(t.TempDir()), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}

		box := &types.Box{
			Name:      "gpu-dead",
			SandboxID: "sb-dead",
			Profile:   types.ProfileGPU,
			Runtime:   types.RuntimeGVisor,
			GPU:       "T4",
			Status:    types.StatusRunning,
		}
		if _, err := client.Pause(ctx, box); !errors.Is(err, types.ErrSandboxStopped) {
			t.Fatalf("Pause(exited without snapshot) error = %v, want %v", err, types.ErrSandboxStopped)
		}
	})
}

func TestModalClientTerminateResolvesLatestGPUBoxFromStore(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	client, err := NewModalClient(
		&types.Config{AppName: "modalbox"},
		WithStore(st),
		WithLockDir(t.TempDir()),
		withBackend(fb),
	)
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	box, err := client.Create(ctx, types.CreateOpts{
		Name:    "gpu-stale-term",
		Profile: types.ProfileGPU,
		GPU:     "T4",
	})
	if err != nil {
		t.Fatalf("Create(gpu) error = %v", err)
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("store.CreateBox error = %v", err)
	}
	staleBox := cloneBox(box) // Holds original sb-001.

	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause error = %v", err)
	}
	woken, err := client.EnsureRunning(ctx, paused)
	if err != nil {
		t.Fatalf("EnsureRunning error = %v", err)
	}
	if woken.SandboxID == staleBox.SandboxID {
		t.Fatalf("expected recreated SandboxID, still %s", woken.SandboxID)
	}

	// Terminate using the STALE box struct pointing at sb-001; must terminate latest sb-002!
	if err := client.Terminate(ctx, staleBox); err != nil {
		t.Fatalf("Terminate(staleBox) error = %v", err)
	}

	latestSB := fb.sandboxes[woken.SandboxID]
	if latestSB.termCalls.Load() != 1 || !latestSB.terminated {
		t.Fatalf("latest GPU sandbox %s was NOT terminated via stale Box: termCalls=%d terminated=%v",
			woken.SandboxID, latestSB.termCalls.Load(), latestSB.terminated)
	}
}

func TestModalClientEnsurePersistentRespectsDeadlineExceeded(t *testing.T) {
	fb := newFakeBackend()
	sb := &fakeSandbox{
		id:         "sx-deadline",
		persistent: true,
		paused:     true,
		tunnels:    map[int]string{types.DefaultEncryptedPort: "https://sx-deadline.modal.host"},
	}
	fb.sandboxes[sb.id] = sb

	client, err := NewModalClient(&types.Config{}, WithLockDir(t.TempDir()), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	box := &types.Box{
		Name:          "dev-deadline",
		SandboxID:     sb.id,
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		EncryptedPort: types.DefaultEncryptedPort,
		TunnelURL:     "https://sx-deadline.modal.host",
		Status:        types.StatusPaused,
	}

	t.Run("already expired deadline does not call ExperimentalResume", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		_, err := client.EnsureRunning(ctx, cloneBox(box))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("EnsureRunning(expired ctx) error = %v, want %v", err, context.DeadlineExceeded)
		}
		if got := sb.resumeCalls.Load(); got != 0 {
			t.Fatalf("ExperimentalResume calls = %d, want 0", got)
		}
	})

	t.Run("deadline expiring during WaitUntilReady does not call ExperimentalResume", func(t *testing.T) {
		sb.mu.Lock()
		sb.waitReadyDelay = 80 * time.Millisecond
		sb.mu.Unlock()
		defer func() {
			sb.mu.Lock()
			sb.waitReadyDelay = 0
			sb.mu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()

		_, err := client.EnsureRunning(ctx, cloneBox(box))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("EnsureRunning(timeout during WaitUntilReady) error = %v, want %v", err, context.DeadlineExceeded)
		}
		if got := sb.resumeCalls.Load(); got != 0 {
			t.Fatalf("ExperimentalResume calls = %d, want 0", got)
		}
	})
}

func TestModalClientCrossProcessFlockSerialization(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	lockDir := filepath.Join(tmpDir, "locks")
	dbPath := filepath.Join(tmpDir, "state.db")

	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(1) error = %v", err)
	}
	defer st1.Close()

	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(2) error = %v", err)
	}
	defer st2.Close()

	fb := newFakeBackend()
	fb.createDelay = 40 * time.Millisecond
	fb.sandboxes["sb-old"] = &fakeSandbox{
		id:         "sb-old",
		terminated: true,
		exitCode:   0,
	}

	paused := &types.Box{
		Name:            "gpu-shared",
		SandboxID:       "sb-old",
		Profile:         types.ProfileGPU,
		Runtime:         types.RuntimeGVisor,
		GPU:             "A100",
		IdleSecs:        types.DefaultGPUIdleSecs,
		SessionSecs:     types.DefaultSessionSecs,
		EncryptedPort:   types.DefaultEncryptedPort,
		AuthToken:       "tok-shared",
		Services:        []string{"t3"},
		Secrets:         []string{"hf-token"},
		Status:          types.StatusPaused,
		SnapshotImageID: "im-snap-shared",
	}
	if err := st1.CreateBox(ctx, paused); err != nil {
		t.Fatalf("st1.CreateBox error = %v", err)
	}

	// Two completely independent ModalClient instances (separate in-process mutexes,
	// separate SQLiteStore handles) sharing only the filesystem lockDir and state.db.
	client1, err := NewModalClient(&types.Config{AppName: "modalbox"}, WithStore(st1), WithLockDir(lockDir), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient(1) error = %v", err)
	}
	client2, err := NewModalClient(&types.Config{AppName: "modalbox"}, WithStore(st2), WithLockDir(lockDir), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient(2) error = %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var res1, res2 *types.Box
	var err1, err2 error

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		res1, err1 = client1.EnsureRunning(ctx, cloneBox(paused))
	}()
	go func() {
		defer wg.Done()
		<-start
		res2, err2 = client2.EnsureRunning(ctx, cloneBox(paused))
	}()
	close(start)
	wg.Wait()

	if err1 != nil || err2 != nil {
		t.Fatalf("racing clients failed: err1=%v err2=%v", err1, err2)
	}
	if res1.SandboxID == "sb-old" || res1.SandboxID != res2.SandboxID || res1.TunnelURL != res2.TunnelURL ||
		res1.Status != types.StatusRunning || res2.Status != types.StatusRunning {
		t.Fatalf("racing clients diverged:\nres1=%+v\nres2=%+v", res1, res2)
	}
	if len(fb.createReqs) != 1 {
		t.Fatalf("CreateSandbox calls across two independent ModalClients = %d, want 1", len(fb.createReqs))
	}

	lockPath := filepath.Join(lockDir, "gpu-shared.lock")
	info, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("expected lock file %s to exist: %v", lockPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("lock file permissions = %04o, want 0600", perm)
	}
}

func TestModalClientLockDirDefaultsAndFallbacks(t *testing.T) {
	ctx := context.Background()

	t.Run("lazy default uses MODALBOX_DIR/locks", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("MODALBOX_DIR", stateDir)

		fb := newFakeBackend()
		fb.sandboxes["sx-def"] = &fakeSandbox{
			id:         "sx-def",
			persistent: true,
			tunnels:    map[int]string{types.DefaultEncryptedPort: "https://sx-def.modal.host"},
		}
		client, err := NewModalClient(&types.Config{}, withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}
		box := &types.Box{
			Name:          "lazy-lock",
			SandboxID:     "sx-def",
			Profile:       types.ProfileDev,
			Runtime:       types.RuntimeVM,
			EncryptedPort: types.DefaultEncryptedPort,
			TunnelURL:     "https://sx-def.modal.host",
			Status:        types.StatusRunning,
		}
		if _, err := client.EnsureRunning(ctx, box); err != nil {
			t.Fatalf("EnsureRunning error = %v", err)
		}
		lockPath := filepath.Join(stateDir, "locks", "lazy-lock.lock")
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("expected lazy default lock file %s: %v", lockPath, err)
		}
	})

	t.Run("WithDisableFileLock skips file lock creation", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("MODALBOX_DIR", stateDir)

		fb := newFakeBackend()
		fb.sandboxes["sx-nolock"] = &fakeSandbox{
			id:         "sx-nolock",
			persistent: true,
			tunnels:    map[int]string{types.DefaultEncryptedPort: "https://sx-nolock.modal.host"},
		}
		client, err := NewModalClient(&types.Config{}, WithDisableFileLock(), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}
		box := &types.Box{
			Name:          "no-file-lock",
			SandboxID:     "sx-nolock",
			Profile:       types.ProfileDev,
			Runtime:       types.RuntimeVM,
			EncryptedPort: types.DefaultEncryptedPort,
			TunnelURL:     "https://sx-nolock.modal.host",
			Status:        types.StatusRunning,
		}
		if _, err := client.EnsureRunning(ctx, box); err != nil {
			t.Fatalf("EnsureRunning error = %v", err)
		}
		if _, err := os.Stat(filepath.Join(stateDir, "locks")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected locks dir not to be created when disabled, stat err = %v", err)
		}
	})

	t.Run("uncreatable lock dir falls back gracefully to in-process mutex", func(t *testing.T) {
		blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("WriteFile error = %v", err)
		}

		fb := newFakeBackend()
		fb.sandboxes["sx-fb"] = &fakeSandbox{
			id:         "sx-fb",
			persistent: true,
			tunnels:    map[int]string{types.DefaultEncryptedPort: "https://sx-fb.modal.host"},
		}
		client, err := NewModalClient(&types.Config{}, WithLockDir(filepath.Join(blockerFile, "locks")), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}
		box := &types.Box{
			Name:          "fallback-box",
			SandboxID:     "sx-fb",
			Profile:       types.ProfileDev,
			Runtime:       types.RuntimeVM,
			EncryptedPort: types.DefaultEncryptedPort,
			TunnelURL:     "https://sx-fb.modal.host",
			Status:        types.StatusRunning,
		}
		if _, err := client.EnsureRunning(ctx, box); err != nil {
			t.Fatalf("EnsureRunning should gracefully fall back when lockDir fails, got error = %v", err)
		}
	})

	t.Run("safeLockFilename prevents traversal and collisions", func(t *testing.T) {
		f1 := safeLockFilename("../etc/passwd")
		f2 := safeLockFilename(".._etc_passwd")
		if strings.Contains(f1, "/") || strings.Contains(f1, "..") {
			t.Fatalf("unsafe lock filename: %q", f1)
		}
		if f1 == f2 {
			t.Fatalf("expected distinct lock filenames for distinct raw keys, both = %q", f1)
		}
		if got := safeLockFilename("api-box"); got != "api-box.lock" {
			t.Fatalf("safeLockFilename(api-box) = %q, want api-box.lock", got)
		}
	})
}

func TestDefaultImageCommandsHardening(t *testing.T) {
	cmds := DefaultImageCommands("", "")
	joined := strings.Join(cmds, "\n")

	wantGoFallback := `GO_VER="$(curl -fsSL 'https://go.dev/VERSION?m=text' | head -n1 || true)" && [ -n "${GO_VER}" ] || GO_VER="go1.24.2"`
	if !strings.Contains(joined, wantGoFallback) {
		t.Fatalf("DefaultImageCommands missing /bin/sh-safe GO_VER fallback %q", wantGoFallback)
	}
	if !strings.Contains(joined, "/var/lock/modalbox") ||
		!strings.Contains(joined, "chown dev:docker /var/lock/modalbox") ||
		!strings.Contains(joined, "chmod 0775 /var/lock/modalbox") {
		t.Fatalf("DefaultImageCommands missing /var/lock/modalbox dev:docker 0775 setup")
	}
}

type failingUpdateStore struct {
	types.Store
	updateErr error
}

func (s *failingUpdateStore) UpdateBox(context.Context, *types.Box) error {
	return s.updateErr
}

func TestGPUEnsureRunningTerminatesOrphanOnPersistBoxFailure(t *testing.T) {
	ctx := context.Background()
	memStore, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer memStore.Close()

	fb := newFakeBackend()
	fb.sandboxes["sb-old"] = &fakeSandbox{
		id:         "sb-old",
		terminated: true,
		exitCode:   0,
	}

	paused := &types.Box{
		Name:            "gpu-persist-fail",
		SandboxID:       "sb-old",
		Profile:         types.ProfileGPU,
		Runtime:         types.RuntimeGVisor,
		GPU:             "A10G",
		IdleSecs:        types.DefaultGPUIdleSecs,
		SessionSecs:     types.DefaultSessionSecs,
		EncryptedPort:   types.DefaultEncryptedPort,
		AuthToken:       "tok-persist",
		Status:          types.StatusPaused,
		SnapshotImageID: "im-snap-old",
	}
	if err := memStore.CreateBox(ctx, paused); err != nil {
		t.Fatalf("CreateBox error = %v", err)
	}

	wantErr := errors.New("disk full")
	badStore := &failingUpdateStore{Store: memStore, updateErr: wantErr}

	client, err := NewModalClient(&types.Config{AppName: "modalbox"}, WithStore(badStore), WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	_, err = client.EnsureRunning(ctx, cloneBox(paused))
	if !errors.Is(err, wantErr) {
		t.Fatalf("EnsureRunning error = %v, want %v", err, wantErr)
	}

	// Verify the newly recreated GPU sandbox was terminated so it does not leak & bill.
	fb.mu.Lock()
	newSB, ok := fb.sandboxes["sb-001"]
	fb.mu.Unlock()
	if !ok {
		t.Fatal("expected recreated sandbox sb-001 to exist in fake backend")
	}
	if got := newSB.termCalls.Load(); got != 1 {
		t.Fatalf("recreated sandbox Terminate calls = %d, want 1", got)
	}

	// Verify the unpersisted transition was NOT cached in recentBoxes.
	if _, cached := client.recentBoxes.Load(paused.Name); cached {
		t.Fatal("expected failed persistBox transition NOT to be cached in recentBoxes")
	}
}

func TestCreatePersistentPermissionDeniedFallsBackToV1SnapshotLifecycle(t *testing.T) {
	ctx := context.Background()
	memStore, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer memStore.Close()

	fb := newFakeBackend()
	fb.createErrs = []error{
		errors.New("rpc error: code = PermissionDenied desc = Persistent Sandboxes are not available for this workspace yet."),
	}

	client, err := NewModalClient(&types.Config{AppName: "modalbox"}, WithStore(memStore), WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	box, err := client.Create(ctx, types.CreateOpts{
		Name:      "lite-fallback",
		Profile:   types.ProfileLite,
		SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest",
	})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	if box.IsPersistent() {
		t.Fatalf("expected non-persistent sb-* fallback ID, got %q", box.SandboxID)
	}

	fb.mu.Lock()
	if len(fb.createReqs) != 2 {
		fb.mu.Unlock()
		t.Fatalf("create requests = %d, want 2 (persistent attempt + V1 fallback)", len(fb.createReqs))
	}
	fallbackReq := fb.createReqs[1]
	fb.mu.Unlock()

	if fallbackReq.Params.ExperimentalPersistent {
		t.Error("fallback V1 request must set ExperimentalPersistent=false")
	}
	if fallbackReq.Params.CPU != 0.25 || fallbackReq.Params.MemoryMiB != 256 {
		t.Errorf("fallback V1 CPU/Memory = %v/%d, want 0.25/256", fallbackReq.Params.CPU, fallbackReq.Params.MemoryMiB)
	}
	if fallbackReq.Params.IdleTimeout != time.Duration(types.DefaultLiteIdleSecs)*time.Second {
		t.Errorf("fallback V1 IdleTimeout = %v, want %ds", fallbackReq.Params.IdleTimeout, types.DefaultLiteIdleSecs)
	}
	if fallbackReq.Params.Env["MODALBOX_SSH_PUBKEY"] == "" || fallbackReq.Params.Env["MODALBOX_RUNTIME"] != "gvisor" {
		t.Errorf("fallback V1 Env missing SSH key or runtime: %+v", fallbackReq.Params.Env)
	}
	if fallbackReq.Params.ExperimentalOptions["enable_exit_snapshot"] != true {
		t.Errorf("fallback V1 ExperimentalOptions = %+v, want enable_exit_snapshot=true", fallbackReq.Params.ExperimentalOptions)
	}

	if err := memStore.CreateBox(ctx, box); err != nil {
		t.Fatalf("CreateBox error = %v", err)
	}

	// Pause should snapshot + terminate cleanly.
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause error = %v", err)
	}
	if paused.Status != types.StatusPaused || paused.SnapshotImageID == "" {
		t.Fatalf("paused box = %+v, want paused with SnapshotImageID", paused)
	}

	// EnsureRunning should recreate from snapshot preserving lite profile resources & idle timeout.
	woken, err := client.EnsureRunning(ctx, paused)
	if err != nil {
		t.Fatalf("EnsureRunning error = %v", err)
	}
	if woken.SandboxID == box.SandboxID || woken.Status != types.StatusRunning {
		t.Fatalf("woken box = %+v, want new running sandbox ID", woken)
	}

	fb.mu.Lock()
	recreateReq := fb.createReqs[len(fb.createReqs)-1]
	fb.mu.Unlock()
	if recreateReq.Image.ImageID != paused.SnapshotImageID {
		t.Errorf("recreate image = %q, want %q", recreateReq.Image.ImageID, paused.SnapshotImageID)
	}
	if recreateReq.Params.CPU != 0.25 || recreateReq.Params.MemoryMiB != 256 {
		t.Errorf("recreate CPU/Memory = %v/%d, want 0.25/256", recreateReq.Params.CPU, recreateReq.Params.MemoryMiB)
	}
	if recreateReq.Params.IdleTimeout != time.Duration(types.DefaultLiteIdleSecs)*time.Second {
		t.Errorf("recreate IdleTimeout = %v, want %ds", recreateReq.Params.IdleTimeout, types.DefaultLiteIdleSecs)
	}
}

func TestIsExperimentalOptionsInvalidErrorHandlesPermissionDenied(t *testing.T) {
	err := errors.New("rpc error: code = PermissionDenied desc = enable_exit_snapshot is not available for this workspace")
	if !isExperimentalOptionsInvalidError(err) {
		t.Fatalf("expected PermissionDenied on enable_exit_snapshot to trigger fallback retry")
	}
	if !isPersistentSandboxUnsupportedError(errors.New("rpc error: code = PermissionDenied desc = Persistent Sandboxes are not available for this workspace yet.")) {
		t.Fatalf("expected PermissionDenied on Persistent Sandboxes to trigger V1 fallback")
	}
}
