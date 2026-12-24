package core

import (
	"bytes"
	"context"
	"encoding/base64"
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

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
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
	status              *modal.SandboxStatus // nil: derived from terminated
	statusErr           error
	execCalls           []fakeExecCall
	execHandler         func(ctx context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error)
	pauseCalls          atomic.Int32
	resumeCalls         atomic.Int32
	termCalls           atomic.Int32
	snapCalls           atomic.Int32
	statusCalls         atomic.Int32
	exitSnapCalls       atomic.Int32
	tunnelsCalls        atomic.Int32
	lastExitSnapTimeout time.Duration
	lastSnapTTL         time.Duration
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

func (f *fakeSandbox) ExperimentalPause(context.Context) error {
	f.pauseCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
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
	// Matches Modal SDK v0.12.1: Poll returns (nil, nil) for both running and paused persistent sandboxes.
	return nil, nil
}

func (f *fakeSandbox) Status(context.Context) (*modal.SandboxStatus, error) {
	f.statusCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.statusErr != nil:
		return nil, f.statusErr
	case f.persistent: // as in SDK v0.12.1
		return nil, modal.InvalidError{Exception: "Status isn't supported for persistent Sandboxes yet."}
	case f.status != nil:
		cp := *f.status
		return &cp, nil
	case f.terminated:
		code := f.exitCode
		return &modal.SandboxStatus{State: modal.SandboxStateTerminated, StateName: "terminated", ExitCode: &code,
			TerminationReason: modal.SandboxTerminationReasonUserTerminated, TerminationReasonName: "user_terminated"}, nil
	}
	return &modal.SandboxStatus{State: modal.SandboxStateReady, StateName: "ready", IsRunning: true}, nil
}

func (f *fakeSandbox) Terminate(_ context.Context, _ bool) (int, error) {
	f.termCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated = true
	return f.exitCode, nil
}

func (f *fakeSandbox) Tunnels(_ context.Context, _ time.Duration) (map[int]string, error) {
	f.tunnelsCalls.Add(1)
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

func (f *fakeSandbox) SnapshotFilesystem(_ context.Context, ttl time.Duration) (string, error) {
	f.snapCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSnapTTL = ttl
	if f.snapshotErr != nil {
		return "", f.snapshotErr
	}
	if f.persistent && f.paused {
		return "", modal.SandboxPaused{Exception: "The current Sandbox session has stopped or is shutting down. Call ExperimentalResume and retry."}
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
	nextTunnels     map[int]string
	nextExecHandler func(ctx context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error)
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
	if req.Volumes != nil {
		reqCopy.Volumes = append([]types.VolumeMount(nil), req.Volumes...)
	}
	if req.Params != nil {
		pCopy := *req.Params
		if req.Params.EncryptedPorts != nil {
			pCopy.EncryptedPorts = append([]int(nil), req.Params.EncryptedPorts...)
		}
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
	ports := req.Params.EncryptedPorts

	tunnelsErr := b.nextTunnelsErr
	b.nextTunnelsErr = nil

	var tunnels map[int]string
	if b.nextTunnels != nil {
		tunnels = make(map[int]string, len(b.nextTunnels))
		for k, v := range b.nextTunnels {
			tunnels[k] = v
		}
		b.nextTunnels = nil
	} else {
		tunnels = make(map[int]string, len(ports))
		for i, p := range ports {
			if i == 0 {
				tunnels[p] = fmt.Sprintf("https://%s.modal.host", id)
			} else {
				tunnels[p] = fmt.Sprintf("https://%s-p%d.modal.host", id, p)
			}
		}
	}

	execHandler := b.nextExecHandler
	b.nextExecHandler = nil

	sb := &fakeSandbox{
		id:          id,
		persistent:  req.Params.ExperimentalPersistent,
		tunnels:     tunnels,
		tunnelsErr:  tunnelsErr,
		execHandler: execHandler,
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
		Name:          "api",
		Profile:       types.ProfileDev,
		EncryptedPort: 3773,
		Services:      []string{"t3"},
		Secrets:       []string{"anthropic-key"},
		SSHPubKey:     "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA test@mac",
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
		t.Fatalf("persistent create violated v0.12.1 constraints: %+v", first.Params)
	}
	if first.Params.CPU != 0.5 || first.Params.MemoryMiB != 512 {
		t.Fatalf("dev floors mismatch: cpu=%v mem=%d", first.Params.CPU, first.Params.MemoryMiB)
	}
	if first.Params.ExperimentalOptions["drain_timeout_secs"] != 30 ||
		first.Params.ExperimentalOptions["resume_on_connect"] != true ||
		first.Params.ExperimentalOptions["persistent_sandbox_session_idle_timeout"] != 1800 ||
		first.Params.ExperimentalOptions["persistent_sandbox_session_timeout"] != 86400 {
		t.Fatalf("unexpected initial ExperimentalOptions: %+v", first.Params.ExperimentalOptions)
	}
	if first.Image.RegistryTag != "ubuntu:24.04" || len(first.Image.Layers) != 3 {
		t.Fatalf("expected default ubuntu:24.04 dev VM 3-layer spec, got %+v", first.Image)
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
	if pausedBox.Status != types.StatusPaused || sb.pauseCalls.Load() != 1 {
		t.Fatalf("Pause mismatch: status=%s calls=%d", pausedBox.Status, sb.pauseCalls.Load())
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
	if fb.createReqs[1].Image.RegistryTag != "ghcr.io/org/dev:latest" || len(fb.createReqs[1].Image.Layers) != 0 {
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
		Name:       "gpu-orphan",
		Profile:    types.ProfileGPU,
		GPU:        "L4",
		ExtraPorts: []int{3000},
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
		tunnels:    map[int]string{3773: "https://sx-deadline.modal.host"},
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
		EncryptedPort: 3773,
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
		EncryptedPort:   3773,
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
			tunnels:    map[int]string{3773: "https://sx-def.modal.host"},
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
			EncryptedPort: 3773,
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
			tunnels:    map[int]string{3773: "https://sx-nolock.modal.host"},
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
			EncryptedPort: 3773,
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
			tunnels:    map[int]string{3773: "https://sx-fb.modal.host"},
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
			EncryptedPort: 3773,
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

func TestDefaultImageLayersHardening(t *testing.T) {
	layers := DefaultImageLayers(types.ProfileDev, types.RuntimeVM, "", "")
	var all []string
	for _, layer := range layers {
		all = append(all, layer...)
	}
	joined := strings.Join(all, "\n")

	wantGoPinned := `https://go.dev/dl/` + defaultGoVersion + `.linux-${ARCH}.tar.gz`
	if !strings.Contains(joined, wantGoPinned) {
		t.Fatalf("DefaultImageLayers missing pinned Go install %q", wantGoPinned)
	}
	if strings.Contains(joined, "go.dev/VERSION") {
		t.Fatalf("DefaultImageLayers must not fetch unpinned floating Go version")
	}
	if !strings.Contains(joined, "/var/lock/modalbox") ||
		!strings.Contains(joined, "chown dev:docker /var/lock/modalbox") ||
		!strings.Contains(joined, "chmod 0775 /var/lock/modalbox") {
		t.Fatalf("DefaultImageLayers missing /var/lock/modalbox dev:docker 0775 setup")
	}
	wantEnvHook := "[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env"
	if !strings.Contains(joined, wantEnvHook) || !strings.Contains(joined, "/etc/profile.d/modalbox.sh") || !strings.Contains(joined, "/home/dev/.bashrc") {
		t.Fatalf("DefaultImageLayers missing .modalbox_env shell profile/bashrc sourcing")
	}
	if strings.Contains(joined, "ssh-keygen -A") {
		t.Fatalf("DefaultImageLayers must not bake shared SSH host keys with ssh-keygen -A")
	}
	if !strings.Contains(joined, "/usr/sbin/sshd -t -h /tmp/modalbox-sshd-test") {
		t.Fatalf("DefaultImageLayers missing temp-key sshd config validation")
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
		EncryptedPort:   3773,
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

func TestModalClientVolumesMultiPortsEnvAndRepoOnCreate(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	client, err := NewModalClient(&types.Config{AppName: "modalbox"}, WithStore(st), WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	vols := []types.VolumeMount{
		{Name: "hf-cache", MountPath: "/home/dev/.cache/huggingface/"},
		{Name: "datasets", MountPath: "/mnt/datasets"},
	}
	wantVols := []types.VolumeMount{
		{Name: "hf-cache", MountPath: "/home/dev/.cache/huggingface"},
		{Name: "datasets", MountPath: "/mnt/datasets"},
	}

	// 1. Persistent sandbox (dev) with volumes, primary+extra ports, .env vars, and repo URL.
	devBox, err := client.Create(ctx, types.CreateOpts{
		Name:          "fullstack",
		Profile:       types.ProfileDev,
		EncryptedPort: 3773,
		ExtraPorts:    []int{8000, 3000, 3773},
		Volumes:       vols,
		RepoURL:       "https://github.com/acme/webapp.git",
		EnvVars: map[string]string{
			"Z_VAR":  "last",
			"A_VAR":  "it's ok",
			"API_OK": "1",
		},
		SSHPubKey: "ssh-ed25519 AAAAC3Nza test@mac",
	})
	if err != nil {
		t.Fatalf("Create(dev) error = %v", err)
	}
	if err := st.CreateBox(ctx, devBox); err != nil {
		t.Fatalf("store.CreateBox error = %v", err)
	}

	if !reflect.DeepEqual(devBox.Volumes, wantVols) {
		t.Fatalf("devBox.Volumes = %+v, want %+v", devBox.Volumes, wantVols)
	}
	if !reflect.DeepEqual(devBox.ExtraPorts, []int{3000, 8000}) {
		t.Fatalf("devBox.ExtraPorts = %v, want [3000 8000]", devBox.ExtraPorts)
	}
	if devBox.RepoURL != "https://github.com/acme/webapp.git" {
		t.Fatalf("devBox.RepoURL = %q", devBox.RepoURL)
	}
	if devBox.TunnelURL != "https://sx-001.modal.host" {
		t.Fatalf("devBox.TunnelURL = %q", devBox.TunnelURL)
	}
	wantDevTunnels := map[int]string{
		3773: "https://sx-001.modal.host",
		3000: "https://sx-001-p3000.modal.host",
		8000: "https://sx-001-p8000.modal.host",
	}
	if !reflect.DeepEqual(devBox.TunnelURLs, wantDevTunnels) {
		t.Fatalf("devBox.TunnelURLs = %+v, want %+v", devBox.TunnelURLs, wantDevTunnels)
	}

	devReq := fb.createReqs[0]
	if !reflect.DeepEqual(devReq.Volumes, wantVols) {
		t.Fatalf("persistent create req Volumes = %+v, want %+v", devReq.Volumes, wantVols)
	}
	if !reflect.DeepEqual(devReq.Params.EncryptedPorts, []int{3773, 3000, 8000}) {
		t.Fatalf("persistent create req EncryptedPorts = %v, want [3773 3000 8000]", devReq.Params.EncryptedPorts)
	}

	devSB := fb.sandboxes[devBox.SandboxID]
	if len(devSB.execCalls) != 2 {
		t.Fatalf("expected 2 exec calls (bootstrap + git clone), got %d", len(devSB.execCalls))
	}

	// Verify bootstrap exec received MODALBOX_USER_ENV_B64 with sorted shell-escaped exports.
	b64 := devSB.execCalls[0].params.Env["MODALBOX_USER_ENV_B64"]
	if b64 == "" {
		t.Fatalf("bootstrap env missing MODALBOX_USER_ENV_B64: %+v", devSB.execCalls[0].params.Env)
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 decode MODALBOX_USER_ENV_B64: %v", err)
	}
	wantDecoded := "export API_OK='1'\nexport A_VAR='it'\\''s ok'\nexport Z_VAR='last'\n"
	if string(decoded) != wantDecoded {
		t.Fatalf("decoded MODALBOX_USER_ENV_B64 = %q, want %q", string(decoded), wantDecoded)
	}

	// Verify git clone exec ran as dev with `--` before URL into /home/dev/workspace/webapp.
	cloneCall := devSB.execCalls[1]
	if len(cloneCall.cmd) != 6 || cloneCall.cmd[0] != "bash" || cloneCall.cmd[1] != "-c" {
		t.Fatalf("unexpected clone cmd shape: %v", cloneCall.cmd)
	}
	if !strings.Contains(cloneCall.cmd[2], "git clone -- ") || !strings.Contains(cloneCall.cmd[2], "dev") {
		t.Fatalf("clone script missing safe `git clone --` or dev user handling: %s", cloneCall.cmd[2])
	}
	if cloneCall.cmd[4] != "https://github.com/acme/webapp.git" || cloneCall.cmd[5] != "/home/dev/workspace/webapp" {
		t.Fatalf("clone args = (%q, %q), want (repoURL, /home/dev/workspace/webapp)", cloneCall.cmd[4], cloneCall.cmd[5])
	}

	// 2. GPU (V1) sandbox: volumes, multi-ports, env, repo on Create AND preserved on V1 recreate!
	gpuBox, err := client.Create(ctx, types.CreateOpts{
		Name:       "trainer",
		Profile:    types.ProfileGPU,
		GPU:        "L4",
		ExtraPorts: []int{8888, 6006},
		Volumes:    vols,
		RepoURL:    "git@github.com:acme/ml-models.git",
		EnvVars:    map[string]string{"WANDB_MODE": "offline"},
	})
	if err != nil {
		t.Fatalf("Create(gpu) error = %v", err)
	}
	if err := st.CreateBox(ctx, gpuBox); err != nil {
		t.Fatalf("store.CreateBox(gpu) error = %v", err)
	}

	gpuReq := fb.createReqs[1]
	if !reflect.DeepEqual(gpuReq.Volumes, wantVols) {
		t.Fatalf("gpu create req Volumes = %+v, want %+v", gpuReq.Volumes, wantVols)
	}
	if !reflect.DeepEqual(gpuReq.Params.EncryptedPorts, []int{6006, 8888}) {
		t.Fatalf("gpu create req EncryptedPorts = %v, want [6006 8888]", gpuReq.Params.EncryptedPorts)
	}
	if gpuBox.TunnelURL != "" {
		t.Fatalf("gpuBox.TunnelURL = %q, want empty when EncryptedPort=0", gpuBox.TunnelURL)
	}
	if gpuReq.Params.Env["MODALBOX_USER_ENV_B64"] == "" {
		t.Fatalf("gpu V1 create req missing MODALBOX_USER_ENV_B64")
	}
	gpuSB := fb.sandboxes[gpuBox.SandboxID]
	if len(gpuSB.execCalls) != 1 || gpuSB.execCalls[0].cmd[4] != "git@github.com:acme/ml-models.git" || gpuSB.execCalls[0].cmd[5] != "/home/dev/workspace/ml-models" {
		t.Fatalf("gpu clone exec call mismatch: %+v", gpuSB.execCalls)
	}

	// Pause and wake GPU box -> verify recreate re-attaches Volumes & ExtraPorts and refreshes TunnelURLs!
	pausedGPU, err := client.Pause(ctx, gpuBox)
	if err != nil {
		t.Fatalf("Pause(gpu) error = %v", err)
	}
	wokenGPU, err := client.EnsureRunning(ctx, pausedGPU)
	if err != nil {
		t.Fatalf("EnsureRunning(gpu) error = %v", err)
	}

	recreateReq := fb.createReqs[2]
	if !reflect.DeepEqual(recreateReq.Volumes, wantVols) {
		t.Fatalf("recreate req Volumes = %+v, want %+v", recreateReq.Volumes, wantVols)
	}
	if !reflect.DeepEqual(recreateReq.Params.EncryptedPorts, []int{6006, 8888}) {
		t.Fatalf("recreate req EncryptedPorts = %v, want [6006 8888]", recreateReq.Params.EncryptedPorts)
	}
	wantWokenTunnels := map[int]string{
		6006: fmt.Sprintf("https://%s.modal.host", wokenGPU.SandboxID),
		8888: fmt.Sprintf("https://%s-p8888.modal.host", wokenGPU.SandboxID),
	}
	if !reflect.DeepEqual(wokenGPU.TunnelURLs, wantWokenTunnels) || wokenGPU.TunnelURL != "" {
		t.Fatalf("wokenGPU tunnels = (%q, %+v), want (\"\", %+v)", wokenGPU.TunnelURL, wokenGPU.TunnelURLs, wantWokenTunnels)
	}
	if !reflect.DeepEqual(wokenGPU.Volumes, wantVols) || !reflect.DeepEqual(wokenGPU.ExtraPorts, []int{6006, 8888}) {
		t.Fatalf("wokenGPU metadata lost: vols=%+v ports=%v", wokenGPU.Volumes, wokenGPU.ExtraPorts)
	}
}

func TestModalClientPersistentVolumesFallbackToV1(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "InvalidError on persistent volumes falls back to V1",
			err:  modal.InvalidError{Exception: "Volumes are not supported on persistent Sandboxes yet."},
		},
		{
			name: "PermissionDenied on persistent volumes falls back to V1",
			err:  errors.New("rpc error: code = PermissionDenied desc = volume mounts unavailable for persistent sandboxes"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := newFakeBackend()
			fb.createErrs = []error{tc.err}

			client, err := NewModalClient(&types.Config{}, WithDisableFileLock(), withBackend(fb))
			if err != nil {
				t.Fatalf("NewModalClient error = %v", err)
			}

			box, err := client.Create(ctx, types.CreateOpts{
				Name:    "vol-fallback",
				Profile: types.ProfileDev,
				Volumes: []types.VolumeMount{{Name: "cache", MountPath: "/mnt/cache"}},
			})
			if err != nil {
				t.Fatalf("Create with persistent volume fallback error = %v", err)
			}
			if box.IsPersistent() {
				t.Fatalf("expected V1 sb-* fallback sandbox, got %s", box.SandboxID)
			}
			if len(fb.createReqs) != 2 {
				t.Fatalf("createReqs = %d, want 2", len(fb.createReqs))
			}
			if !fb.createReqs[0].Params.ExperimentalPersistent || fb.createReqs[1].Params.ExperimentalPersistent {
				t.Fatalf("expected persistent attempt followed by V1 fallback")
			}
			if len(fb.createReqs[1].Volumes) != 1 || fb.createReqs[1].Volumes[0].Name != "cache" {
				t.Fatalf("V1 fallback missing volumes: %+v", fb.createReqs[1].Volumes)
			}
			if len(box.Volumes) != 1 || box.Volumes[0].MountPath != "/mnt/cache" {
				t.Fatalf("returned box missing volumes: %+v", box.Volumes)
			}
		})
	}

	t.Run("bootstrap exec failure on persistent sandbox does NOT fall back to V1", func(t *testing.T) {
		fb := newFakeBackend()
		fb.nextExecHandler = func(_ context.Context, _ []string, _ *modal.SandboxExecParams) (*types.ExecPipes, error) {
			return nil, modal.InvalidError{Exception: "exec rejected"}
		}
		client, err := NewModalClient(&types.Config{}, WithDisableFileLock(), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}
		_, err = client.Create(ctx, types.CreateOpts{
			Name:    "boot-fail",
			Profile: types.ProfileDev,
			Volumes: []types.VolumeMount{{Name: "cache", MountPath: "/mnt/cache"}},
		})
		if err == nil {
			t.Fatalf("expected bootstrap error, got nil")
		}
		if len(fb.createReqs) != 1 {
			t.Fatalf("createReqs = %d, want 1 (must not fall back to V1 after bootstrap failure)", len(fb.createReqs))
		}
		if fb.sandboxes["sx-001"].termCalls.Load() != 1 {
			t.Fatalf("failed persistent sandbox was not terminated")
		}
	})
}

func TestModalClientMultiPortTunnelRefreshOnEnsureRunning(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	fb.sandboxes["sx-multi"] = &fakeSandbox{
		id:         "sx-multi",
		persistent: true,
		tunnels: map[int]string{
			3773: "https://sx-multi.modal.host",
			3000: "https://sx-multi-p3000.modal.host",
			8000: "https://sx-multi-p8000.modal.host",
		},
	}

	client, err := NewModalClient(&types.Config{}, WithStore(st), WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	// Box is running with primary TunnelURL populated, but missing extra port 8000 in TunnelURLs.
	box := &types.Box{
		Name:          "multi-web",
		SandboxID:     "sx-multi",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		EncryptedPort: 3773,
		ExtraPorts:    []int{3000, 8000},
		TunnelURL:     "https://sx-multi.modal.host",
		TunnelURLs:    map[int]string{3773: "https://sx-multi.modal.host", 3000: "https://sx-multi-p3000.modal.host"},
		Status:        types.StatusRunning,
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("CreateBox error = %v", err)
	}

	refreshed, err := client.EnsureRunning(ctx, cloneBox(box))
	if err != nil {
		t.Fatalf("EnsureRunning error = %v", err)
	}
	if refreshed.TunnelURLs[8000] != "https://sx-multi-p8000.modal.host" || refreshed.TunnelURL != "https://sx-multi.modal.host" {
		t.Fatalf("EnsureRunning did not refresh missing port 8000: %+v", refreshed.TunnelURLs)
	}

	// Primary port missing tunnel URL on Create must fail and terminate orphan.
	fb.nextTunnels = map[int]string{
		3000: "https://only-extra.modal.host",
	}
	_, err = client.Create(ctx, types.CreateOpts{
		Name:          "missing-primary",
		Profile:       types.ProfileLite,
		EncryptedPort: 3773,
		ExtraPorts:    []int{3000},
	})
	if err == nil || !strings.Contains(err.Error(), "3773") {
		t.Fatalf("expected error for missing primary port 3773 tunnel, got %v", err)
	}
	orphan := fb.sandboxes["sx-001"]
	if orphan == nil || orphan.termCalls.Load() != 1 {
		t.Fatalf("orphan sandbox was not terminated on missing primary tunnel")
	}
}

func TestModalClientNoPortsAndExtraPortsOnly(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	client, err := NewModalClient(&types.Config{}, WithStore(st), WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}
	defer client.Close()

	// 1. Box with NO ports (persistent dev): empty EncryptedPorts, no Tunnels RPC, no MODALBOX_PORT.
	plainDev, err := client.Create(ctx, types.CreateOpts{
		Name:    "plain-dev",
		Profile: types.ProfileDev,
	})
	if err != nil {
		t.Fatalf("Create(plain-dev) error = %v", err)
	}
	if err := st.CreateBox(ctx, plainDev); err != nil {
		t.Fatalf("store.CreateBox(plain-dev) error = %v", err)
	}
	if len(fb.createReqs[0].Params.EncryptedPorts) != 0 {
		t.Fatalf("plain-dev EncryptedPorts = %v, want empty", fb.createReqs[0].Params.EncryptedPorts)
	}
	if plainDev.EncryptedPort != 0 || plainDev.TunnelURL != "" || len(plainDev.TunnelURLs) != 0 {
		t.Fatalf("plain-dev unexpected port/tunnel state: port=%d url=%q urls=%+v", plainDev.EncryptedPort, plainDev.TunnelURL, plainDev.TunnelURLs)
	}
	devSB := fb.sandboxes[plainDev.SandboxID]
	if devSB.tunnelsCalls.Load() != 0 {
		t.Fatalf("plain-dev called sb.Tunnels %d times on create, want 0", devSB.tunnelsCalls.Load())
	}
	if _, hasPort := devSB.execCalls[0].params.Env["MODALBOX_PORT"]; hasPort {
		t.Fatalf("plain-dev bootstrap env must omit MODALBOX_PORT, got %+v", devSB.execCalls[0].params.Env)
	}

	// Pause and wake plain-dev: still must NOT call sb.Tunnels.
	pausedDev, err := client.Pause(ctx, plainDev)
	if err != nil {
		t.Fatalf("Pause(plain-dev) error = %v", err)
	}
	if _, err := client.EnsureRunning(ctx, pausedDev); err != nil {
		t.Fatalf("EnsureRunning(plain-dev) error = %v", err)
	}
	if devSB.tunnelsCalls.Load() != 0 {
		t.Fatalf("plain-dev called sb.Tunnels %d times after wake, want 0", devSB.tunnelsCalls.Load())
	}

	// 2. Box with NO ports (GPU snapshot-backed): create, pause, wake without panic or Tunnels RPC.
	plainGPU, err := client.Create(ctx, types.CreateOpts{
		Name:    "plain-gpu",
		Profile: types.ProfileGPU,
		GPU:     "L4",
	})
	if err != nil {
		t.Fatalf("Create(plain-gpu) error = %v", err)
	}
	if err := st.CreateBox(ctx, plainGPU); err != nil {
		t.Fatalf("store.CreateBox(plain-gpu) error = %v", err)
	}
	if len(fb.createReqs[1].Params.EncryptedPorts) != 0 {
		t.Fatalf("plain-gpu EncryptedPorts = %v, want empty", fb.createReqs[1].Params.EncryptedPorts)
	}
	if fb.sandboxes[plainGPU.SandboxID].tunnelsCalls.Load() != 0 {
		t.Fatalf("plain-gpu called sb.Tunnels on create, want 0")
	}
	pausedGPU, err := client.Pause(ctx, plainGPU)
	if err != nil {
		t.Fatalf("Pause(plain-gpu) error = %v", err)
	}
	wokenGPU, err := client.EnsureRunning(ctx, pausedGPU)
	if err != nil {
		t.Fatalf("EnsureRunning(plain-gpu) error = %v", err)
	}
	if len(fb.createReqs[2].Params.EncryptedPorts) != 0 {
		t.Fatalf("woken plain-gpu EncryptedPorts = %v, want empty", fb.createReqs[2].Params.EncryptedPorts)
	}
	if fb.sandboxes[wokenGPU.SandboxID].tunnelsCalls.Load() != 0 {
		t.Fatalf("woken plain-gpu called sb.Tunnels, want 0")
	}
	if wokenGPU.TunnelURL != "" || len(wokenGPU.TunnelURLs) != 0 {
		t.Fatalf("woken plain-gpu unexpected tunnels: url=%q urls=%+v", wokenGPU.TunnelURL, wokenGPU.TunnelURLs)
	}

	// 3. Box with ExtraPorts only: requests [3000, 8000], populates TunnelURLs, keeps TunnelURL empty.
	previewBox, err := client.Create(ctx, types.CreateOpts{
		Name:       "preview-only",
		Profile:    types.ProfileLite,
		ExtraPorts: []int{8000, 3000},
	})
	if err != nil {
		t.Fatalf("Create(preview-only) error = %v", err)
	}
	if err := st.CreateBox(ctx, previewBox); err != nil {
		t.Fatalf("store.CreateBox(preview-only) error = %v", err)
	}
	if !reflect.DeepEqual(fb.createReqs[3].Params.EncryptedPorts, []int{3000, 8000}) {
		t.Fatalf("preview-only EncryptedPorts = %v, want [3000 8000]", fb.createReqs[3].Params.EncryptedPorts)
	}
	if previewBox.EncryptedPort != 0 || previewBox.TunnelURL != "" {
		t.Fatalf("preview-only port=%d TunnelURL=%q, want 0 and empty", previewBox.EncryptedPort, previewBox.TunnelURL)
	}
	if previewBox.TunnelURLs[3000] == "" || previewBox.TunnelURLs[8000] == "" || len(previewBox.TunnelURLs) != 2 {
		t.Fatalf("preview-only TunnelURLs = %+v, want entries for 3000 and 8000", previewBox.TunnelURLs)
	}
	previewSB := fb.sandboxes[previewBox.SandboxID]
	if previewSB.tunnelsCalls.Load() != 1 {
		t.Fatalf("preview-only tunnelsCalls = %d, want 1", previewSB.tunnelsCalls.Load())
	}

	// Missing all requested ExtraPorts tunnels must fail and discard orphan sandbox.
	fb.nextTunnels = map[int]string{}
	if _, err := client.Create(ctx, types.CreateOpts{
		Name:       "preview-empty-tunnels",
		Profile:    types.ProfileLite,
		ExtraPorts: []int{3000},
	}); err == nil {
		t.Fatalf("expected error when no tunnels are returned for requested extra ports")
	}
	if orphan := fb.sandboxes[fmt.Sprintf("sx-%03d", fb.createSeq)]; orphan == nil || !orphan.terminated {
		t.Fatalf("the sandbox without tunnels was not removed: %+v", orphan)
	}
}

func TestModalClientSnapshotLifecycleAndConcurrency(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	fb := newFakeBackend()
	client, err := NewModalClient(&types.Config{}, WithStore(st), WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	t.Run("running persistent sandbox snapshots live without terminating", func(t *testing.T) {
		box, err := client.Create(ctx, types.CreateOpts{Name: "snap-dev", Profile: types.ProfileDev})
		if err != nil {
			t.Fatalf("Create error = %v", err)
		}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatalf("CreateBox error = %v", err)
		}

		imgID, err := client.Snapshot(ctx, box)
		if err != nil {
			t.Fatalf("Snapshot(running persistent) error = %v", err)
		}
		if !strings.HasPrefix(imgID, "im-") {
			t.Fatalf("Snapshot image ID = %q, want im-*", imgID)
		}
		sb := fb.sandboxes[box.SandboxID]
		if sb.termCalls.Load() != 0 || sb.pauseCalls.Load() != 0 || sb.snapCalls.Load() != 1 {
			t.Fatalf("unexpected side effects on live persistent snapshot: term=%d pause=%d snap=%d",
				sb.termCalls.Load(), sb.pauseCalls.Load(), sb.snapCalls.Load())
		}
		stored, err := st.GetBox(ctx, "snap-dev")
		if err != nil || stored.SnapshotImageID != imgID || stored.Status != types.StatusRunning {
			t.Fatalf("stored box after live snapshot = (%+v, %v)", stored, err)
		}

		// Pause persistent box -> Snapshot returns clear ErrSandboxPaused suggesting wake.
		paused, err := client.Pause(ctx, stored)
		if err != nil {
			t.Fatalf("Pause error = %v", err)
		}
		if _, err := client.Snapshot(ctx, paused); !errors.Is(err, types.ErrSandboxPaused) {
			t.Fatalf("Snapshot(paused persistent) error = %v, want %v", err, types.ErrSandboxPaused)
		}
	})

	t.Run("running GPU sandbox snapshots live without terminating", func(t *testing.T) {
		box, err := client.Create(ctx, types.CreateOpts{Name: "snap-gpu-live", Profile: types.ProfileGPU, GPU: "T4"})
		if err != nil {
			t.Fatalf("Create error = %v", err)
		}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatalf("CreateBox error = %v", err)
		}

		imgID, err := client.Snapshot(ctx, box)
		if err != nil {
			t.Fatalf("Snapshot(running gpu) error = %v", err)
		}
		sb := fb.sandboxes[box.SandboxID]
		if sb.termCalls.Load() != 0 || sb.snapCalls.Load() != 1 {
			t.Fatalf("running GPU snapshot must not terminate: term=%d snap=%d", sb.termCalls.Load(), sb.snapCalls.Load())
		}
		stored, err := st.GetBox(ctx, "snap-gpu-live")
		if err != nil || stored.SnapshotImageID != imgID || stored.Status != types.StatusRunning {
			t.Fatalf("stored GPU box mismatch: (%+v, %v)", stored, err)
		}
	})

	t.Run("paused GPU sandbox returns existing snapshot without waking and recovers newer exit snapshot", func(t *testing.T) {
		box, err := client.Create(ctx, types.CreateOpts{Name: "snap-gpu-paused", Profile: types.ProfileGPU, GPU: "T4"})
		if err != nil {
			t.Fatalf("Create error = %v", err)
		}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatalf("CreateBox error = %v", err)
		}
		paused, err := client.Pause(ctx, box)
		if err != nil {
			t.Fatalf("Pause error = %v", err)
		}
		reqsBefore := len(fb.createReqs)

		// No exit snapshot -> returns existing SnapshotImageID cleanly without waking.
		imgID, err := client.Snapshot(ctx, paused)
		if err != nil {
			t.Fatalf("Snapshot(paused gpu) error = %v", err)
		}
		if imgID != paused.SnapshotImageID {
			t.Fatalf("Snapshot(paused gpu) = %q, want %q", imgID, paused.SnapshotImageID)
		}
		if len(fb.createReqs) != reqsBefore {
			t.Fatalf("Snapshot unexpectedly woke paused GPU box (createReqs %d -> %d)", reqsBefore, len(fb.createReqs))
		}

		// Modal also has an exit snapshot of a sandbox that pause terminated, but
		// it expires after 30 days, so the pause snapshot is still used.
		fb.sandboxes[paused.SandboxID].exitSnapshotID = "im-exit-newer-99"
		if again, err := client.Snapshot(ctx, paused); err != nil || again != paused.SnapshotImageID {
			t.Fatalf("Snapshot(paused gpu with exit snapshot) = (%q, %v), want pause snapshot %q", again, err, paused.SnapshotImageID)
		}

		// A sandbox that exited by itself after its last recorded snapshot ->
		// recovers and persists the newer exit snapshot without waking.
		paused.SnapshotImageID = "im-from-earlier-cycle"
		if err := st.UpdateBox(ctx, paused); err != nil {
			t.Fatalf("UpdateBox error = %v", err)
		}
		imgID2, err := client.Snapshot(ctx, paused)
		if err != nil {
			t.Fatalf("Snapshot(paused gpu with newer exit snap) error = %v", err)
		}
		if imgID2 != "im-exit-newer-99" {
			t.Fatalf("Snapshot = %q, want im-exit-newer-99", imgID2)
		}
		stored, err := st.GetBox(ctx, "snap-gpu-paused")
		if err != nil || stored.SnapshotImageID != "im-exit-newer-99" {
			t.Fatalf("store not updated with newer exit snapshot: (%+v, %v)", stored, err)
		}

		// GC'd sandbox (NotFound) with existing snapshot returns existing snapshot without waking.
		delete(fb.sandboxes, paused.SandboxID)
		imgID3, err := client.Snapshot(ctx, stored)
		if err != nil || imgID3 != "im-exit-newer-99" {
			t.Fatalf("Snapshot(NotFound with snapshot) = (%q, %v), want im-exit-newer-99", imgID3, err)
		}
		if len(fb.createReqs) != reqsBefore {
			t.Fatalf("Snapshot woke box when sandbox was NotFound")
		}
	})

	t.Run("stopped GPU sandbox with no snapshot returns ErrSandboxStopped", func(t *testing.T) {
		fb.sandboxes["sb-nosnap"] = &fakeSandbox{id: "sb-nosnap", terminated: true, exitCode: 0}
		box := &types.Box{Name: "nosnap", SandboxID: "sb-nosnap", Profile: types.ProfileGPU, Status: types.StatusStopped}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Snapshot(ctx, box); !errors.Is(err, types.ErrSandboxStopped) {
			t.Fatalf("Snapshot(stopped no snapshot) error = %v, want %v", err, types.ErrSandboxStopped)
		}
	})

	t.Run("concurrent Snapshot calls are race-safe", func(t *testing.T) {
		box, err := client.Create(ctx, types.CreateOpts{Name: "snap-race", Profile: types.ProfileLite})
		if err != nil {
			t.Fatalf("Create error = %v", err)
		}
		if err := st.CreateBox(ctx, box); err != nil {
			t.Fatalf("CreateBox error = %v", err)
		}

		const n = 8
		var wg sync.WaitGroup
		ids := make([]string, n)
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ids[idx], errs[idx] = client.Snapshot(ctx, cloneBox(box))
			}(i)
		}
		wg.Wait()
		for i := 0; i < n; i++ {
			if errs[i] != nil || !strings.HasPrefix(ids[i], "im-") {
				t.Fatalf("concurrent Snapshot[%d] = (%q, %v)", i, ids[i], errs[i])
			}
		}
	})
}

func TestModalClientRepoCloneFailureTerminatesOrphan(t *testing.T) {
	ctx := context.Background()

	t.Run("persistent sandbox clone failure terminates orphan and surfaces stderr", func(t *testing.T) {
		fb := newFakeBackend()
		callCount := 0
		fb.nextExecHandler = func(_ context.Context, cmd []string, _ *modal.SandboxExecParams) (*types.ExecPipes, error) {
			callCount++
			if callCount == 1 {
				// Bootstrap exec succeeds.
				return &types.ExecPipes{
					Stdin:  nopWriteCloser{},
					Stdout: io.NopCloser(strings.NewReader("")),
					Stderr: io.NopCloser(strings.NewReader("")),
					WaitContextFunc: func(context.Context) (int, error) {
						return 0, nil
					},
				}, nil
			}
			// Repo clone fails with exit 128.
			return &types.ExecPipes{
				Stdin:  nopWriteCloser{},
				Stdout: io.NopCloser(strings.NewReader("")),
				Stderr: io.NopCloser(strings.NewReader("fatal: repository not found")),
				WaitContextFunc: func(context.Context) (int, error) {
					return 128, nil
				},
			}, nil
		}

		client, err := NewModalClient(&types.Config{}, WithDisableFileLock(), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}
		_, err = client.Create(ctx, types.CreateOpts{
			Name:    "clone-fail",
			Profile: types.ProfileDev,
			RepoURL: "https://github.com/acme/private-missing.git",
		})
		if err == nil || !strings.Contains(err.Error(), "repository not found") {
			t.Fatalf("Create(clone fail) error = %v, want stderr message", err)
		}
		sb := fb.sandboxes["sx-001"]
		if sb == nil || sb.termCalls.Load() != 1 || !sb.terminated {
			t.Fatalf("orphan sandbox was not terminated on repo clone failure: %+v", sb)
		}
	})

	t.Run("V1 GPU sandbox clone failure terminates orphan cleanly", func(t *testing.T) {
		fb := newFakeBackend()
		fb.nextExecHandler = func(_ context.Context, _ []string, _ *modal.SandboxExecParams) (*types.ExecPipes, error) {
			return &types.ExecPipes{
				Stdin:  nopWriteCloser{},
				Stdout: io.NopCloser(strings.NewReader("")),
				Stderr: io.NopCloser(strings.NewReader("fatal: authentication failed")),
				WaitContextFunc: func(context.Context) (int, error) {
					return 128, nil
				},
			}, nil
		}

		client, err := NewModalClient(&types.Config{}, WithDisableFileLock(), withBackend(fb))
		if err != nil {
			t.Fatalf("NewModalClient error = %v", err)
		}
		_, err = client.Create(ctx, types.CreateOpts{
			Name:    "gpu-clone-fail",
			Profile: types.ProfileGPU,
			GPU:     "T4",
			RepoURL: "https://github.com/acme/private.git",
		})
		if err == nil || !strings.Contains(err.Error(), "authentication failed") {
			t.Fatalf("Create(gpu clone fail) error = %v, want stderr message", err)
		}
		sb := fb.sandboxes["sb-001"]
		if sb == nil || sb.termCalls.Load() != 1 || !sb.terminated {
			t.Fatalf("orphan GPU sandbox was not terminated on repo clone failure: %+v", sb)
		}
		if _, hasUserEnv := fb.createReqs[0].Params.Env["MODALBOX_USER_ENV_B64"]; hasUserEnv {
			t.Fatalf("MODALBOX_USER_ENV_B64 should be omitted when EnvVars is empty")
		}
	})

	t.Run("repoDirName extracts clean directory names and falls back safely", func(t *testing.T) {
		tests := []struct {
			url  string
			want string
		}{
			{"https://github.com/org/my-repo.git", "my-repo"},
			{"https://github.com/org/my-repo/", "my-repo"},
			{"https://github.com/org/my-repo.git?ref=main", "my-repo"},
			{"git@github.com:org/sub_repo.git", "sub_repo"},
			{"ssh://git@github.com/org/app.v2.git", "app.v2"},
			{"https://github.com", ""},
			{"https://github.com/", ""},
			{"https://github.com/org/-bad", ""},
			{"https://github.com/org/..", ""},
		}
		for _, tc := range tests {
			if got := repoDirName(tc.url); got != tc.want {
				t.Errorf("repoDirName(%q) = %q, want %q", tc.url, got, tc.want)
			}
		}
	})
}

func TestCloneBoxDeepCopiesSlicesAndMaps(t *testing.T) {
	orig := &types.Box{
		Name:       "deep",
		Services:   []string{"t3"},
		Secrets:    []string{"sec1"},
		ExtraPorts: []int{3000, 8000},
		Volumes:    []types.VolumeMount{{Name: "v1", MountPath: "/data"}},
		TunnelURLs: map[int]string{3773: "https://a", 3000: "https://b"},
	}
	cp := cloneBox(orig)
	cp.Services[0] = "changed"
	cp.Secrets[0] = "changed"
	cp.ExtraPorts[0] = 9999
	cp.Volumes[0].Name = "changed"
	cp.TunnelURLs[3000] = "https://mutated"

	if orig.Services[0] != "t3" || orig.Secrets[0] != "sec1" || orig.ExtraPorts[0] != 3000 ||
		orig.Volumes[0].Name != "v1" || orig.TunnelURLs[3000] != "https://b" {
		t.Fatalf("cloneBox shared mutable state with original: %+v", orig)
	}
}

func phaseNames(phases []timing.Phase) []string {
	names := make([]string, 0, len(phases))
	for _, p := range phases {
		names = append(names, p.Name)
	}
	return names
}

func TestModalClientRecordsPhaseTimings(t *testing.T) {
	ctx := context.Background()

	mustCreate := func(t *testing.T, client *ModalClient, opts types.CreateOpts) *types.Box {
		t.Helper()
		box, err := client.Create(ctx, opts)
		if err != nil {
			t.Fatalf("Create(%s) setup error = %v", opts.Profile, err)
		}
		return box
	}

	tests := []struct {
		name string
		// setup runs without a recorder and returns the input for run.
		setup func(t *testing.T, client *ModalClient, fb *fakeBackend) *types.Box
		run   func(ctx context.Context, client *ModalClient, box *types.Box) error
		want  []string
	}{
		{
			name: "CheckAuth",
			run: func(ctx context.Context, client *ModalClient, _ *types.Box) error {
				return client.CheckAuth(ctx)
			},
			want: []string{"auth.init", "auth.check_app"},
		},
		{
			name: "persistent Create",
			run: func(ctx context.Context, client *ModalClient, _ *types.Box) error {
				_, err := client.Create(ctx, types.CreateOpts{Name: "p", Profile: types.ProfileDev})
				return err
			},
			want: []string{"create.sandbox", "create.bootstrap", "create.tunnels"},
		},
		{
			name: "persistent Create with repo clone",
			run: func(ctx context.Context, client *ModalClient, _ *types.Box) error {
				_, err := client.Create(ctx, types.CreateOpts{Name: "p", Profile: types.ProfileDev, RepoURL: "https://github.com/acme/app.git"})
				return err
			},
			want: []string{"create.sandbox", "create.bootstrap", "create.tunnels", "create.clone"},
		},
		{
			name: "persistent Create falls back to V1",
			setup: func(_ *testing.T, _ *ModalClient, fb *fakeBackend) *types.Box {
				fb.createErrs = []error{
					errors.New("rpc error: code = PermissionDenied desc = Persistent Sandboxes are not available for this workspace yet."),
				}
				return nil
			},
			run: func(ctx context.Context, client *ModalClient, _ *types.Box) error {
				_, err := client.Create(ctx, types.CreateOpts{Name: "p", Profile: types.ProfileLite})
				return err
			},
			want: []string{"create.persistent_rejected", "create.sandbox", "create.tunnels"},
		},
		{
			name: "GPU Create",
			run: func(ctx context.Context, client *ModalClient, _ *types.Box) error {
				_, err := client.Create(ctx, types.CreateOpts{Name: "g", Profile: types.ProfileGPU, GPU: "T4"})
				return err
			},
			want: []string{"create.sandbox", "create.tunnels"},
		},
		{
			name: "EnsureRunning on paused persistent box",
			setup: func(t *testing.T, client *ModalClient, _ *fakeBackend) *types.Box {
				box := mustCreate(t, client, types.CreateOpts{Name: "p", Profile: types.ProfileDev})
				paused, err := client.Pause(ctx, box)
				if err != nil {
					t.Fatalf("Pause setup error = %v", err)
				}
				return paused
			},
			run: func(ctx context.Context, client *ModalClient, box *types.Box) error {
				_, err := client.EnsureRunning(ctx, box)
				return err
			},
			want: []string{"ensure.get_sandbox", "ensure.ready_check", "ensure.resume", "ensure.wait_ready"},
		},
		{
			name: "EnsureRunning on paused GPU box recreates from snapshot",
			setup: func(t *testing.T, client *ModalClient, _ *fakeBackend) *types.Box {
				box := mustCreate(t, client, types.CreateOpts{Name: "g", Profile: types.ProfileGPU, GPU: "T4"})
				paused, err := client.Pause(ctx, box)
				if err != nil {
					t.Fatalf("Pause setup error = %v", err)
				}
				return paused
			},
			run: func(ctx context.Context, client *ModalClient, box *types.Box) error {
				_, err := client.EnsureRunning(ctx, box)
				return err
			},
			want: []string{"ensure.get_sandbox", "ensure.poll", "ensure.recreate", "ensure.tunnels"},
		},
		{
			name: "Pause persistent box",
			setup: func(t *testing.T, client *ModalClient, _ *fakeBackend) *types.Box {
				return mustCreate(t, client, types.CreateOpts{Name: "p", Profile: types.ProfileDev})
			},
			run: func(ctx context.Context, client *ModalClient, box *types.Box) error {
				_, err := client.Pause(ctx, box)
				return err
			},
			want: []string{"pause.get_sandbox", "pause.rpc"},
		},
		{
			name: "Pause running non-persistent box",
			setup: func(t *testing.T, client *ModalClient, _ *fakeBackend) *types.Box {
				return mustCreate(t, client, types.CreateOpts{Name: "g", Profile: types.ProfileGPU, GPU: "T4"})
			},
			run: func(ctx context.Context, client *ModalClient, box *types.Box) error {
				_, err := client.Pause(ctx, box)
				return err
			},
			want: []string{"pause.get_sandbox", "pause.poll", "pause.snapshot", "pause.terminate"},
		},
		{
			name: "Pause exited non-persistent box uses exit snapshot",
			setup: func(t *testing.T, client *ModalClient, fb *fakeBackend) *types.Box {
				box := mustCreate(t, client, types.CreateOpts{Name: "g", Profile: types.ProfileGPU, GPU: "T4"})
				sb := fb.sandboxes[box.SandboxID]
				sb.mu.Lock()
				sb.terminated = true
				sb.exitSnapshotID = "im-exit"
				sb.mu.Unlock()
				return box
			},
			run: func(ctx context.Context, client *ModalClient, box *types.Box) error {
				_, err := client.Pause(ctx, box)
				return err
			},
			want: []string{"pause.get_sandbox", "pause.poll", "pause.exit_snapshot"},
		},
		{
			name: "Terminate",
			setup: func(t *testing.T, client *ModalClient, _ *fakeBackend) *types.Box {
				return mustCreate(t, client, types.CreateOpts{Name: "p", Profile: types.ProfileDev})
			},
			run: func(ctx context.Context, client *ModalClient, box *types.Box) error {
				return client.Terminate(ctx, box)
			},
			want: []string{"terminate.get_sandbox", "terminate.rpc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fb := newFakeBackend()
			client, err := NewModalClient(&types.Config{}, WithDisableFileLock(), withBackend(fb))
			if err != nil {
				t.Fatalf("NewModalClient error = %v", err)
			}
			defer client.Close()

			var box *types.Box
			if tt.setup != nil {
				box = tt.setup(t, client, fb)
			}

			rec := timing.NewRecorder()
			if err := tt.run(timing.WithRecorder(ctx, rec), client, box); err != nil {
				t.Fatalf("run error = %v", err)
			}
			phases := rec.Phases()
			if got := phaseNames(phases); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("phases = %v, want %v", got, tt.want)
			}
			for _, p := range phases {
				if p.MS < 0 {
					t.Errorf("phase %s has negative duration %v", p.Name, p.MS)
				}
			}
		})
	}
}

func TestModalClientWithoutRecorderStillWorks(t *testing.T) {
	ctx := context.Background()
	if timing.FromContext(ctx) != nil {
		t.Fatal("background context unexpectedly carries a recorder")
	}
	fb := newFakeBackend()
	client, err := NewModalClient(&types.Config{}, WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}
	defer client.Close()

	box, err := client.Create(ctx, types.CreateOpts{Name: "plain", Profile: types.ProfileDev})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	paused, err := client.Pause(ctx, box)
	if err != nil {
		t.Fatalf("Pause error = %v", err)
	}
	woken, err := client.EnsureRunning(ctx, paused)
	if err != nil || woken.Status != types.StatusRunning {
		t.Fatalf("EnsureRunning = (%+v, %v), want running", woken, err)
	}
	if err := client.Terminate(ctx, woken); err != nil {
		t.Fatalf("Terminate error = %v", err)
	}
}
