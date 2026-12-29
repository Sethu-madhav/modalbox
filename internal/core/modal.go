package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	persistentDrainTimeoutSecs = 30
	readyFastCheckTimeout      = 5 * time.Second
	readyResumeTimeout         = 60 * time.Second
	readyStatusCheckTimeout    = 3 * time.Second
	tunnelsFetchTimeout        = 15 * time.Second
	bootstrapExecTimeout       = 60 * time.Second
	repoCloneTimeout           = 2 * time.Minute
	exitSnapshotTimeout        = 30 * time.Second
	modalboxInitPath           = "/usr/local/bin/modalbox-init"
)

// Compile-time checks that ModalClient implements types.LifecycleClient and
// optional lifecycle capabilities.
var (
	_ types.LifecycleClient   = (*ModalClient)(nil)
	_ types.BoxStatePersister = (*ModalClient)(nil)
)

type sandboxHandle interface {
	ID() string
	WaitUntilReady(ctx context.Context, timeout time.Duration) error
	// ExperimentalPause returns once the state is saved and the session has ended.
	ExperimentalPause(ctx context.Context) error
	ExperimentalResume(ctx context.Context) error
	Poll(ctx context.Context) (*int, error)
	// Status returns a modal.InvalidError for persistent sandboxes.
	Status(ctx context.Context) (*modal.SandboxStatus, error)
	Terminate(ctx context.Context, wait bool) (int, error)
	Tunnels(ctx context.Context, timeout time.Duration) (map[int]string, error)
	// SnapshotFilesystem takes an image that Modal deletes after ttl, or never
	// with modal.NoExpiryTTL.
	SnapshotFilesystem(ctx context.Context, ttl time.Duration) (string, error)
	ExperimentalGetExitSnapshot(ctx context.Context, timeout time.Duration) (string, error)
	Exec(ctx context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error)
}

type imageSpec struct {
	ImageID     string
	RegistryTag string
	// Layers are DockerfileCommands calls on top of RegistryTag, in order. Modal
	// builds and caches each call as its own layer.
	Layers [][]string
}

type sandboxCreateRequest struct {
	AppName string
	Image   imageSpec
	Secrets []string
	Volumes []types.VolumeMount
	Params  *modal.SandboxCreateParams
}

type sandboxBackend interface {
	CheckApp(ctx context.Context, appName string) error
	CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error)
	GetSandbox(ctx context.Context, sandboxID string) (sandboxHandle, error)
	Close()
}

type modalSDKBackend struct {
	client       *modal.Client
	environment  string
	clientParams modal.ClientParams
	execHandles  execHandles
}

func (b *modalSDKBackend) CheckApp(ctx context.Context, appName string) error {
	_, err := b.client.Apps.FromName(ctx, appName, &modal.AppFromNameParams{
		Environment:     b.environment,
		CreateIfMissing: true,
	})
	return err
}

func (b *modalSDKBackend) CreateSandbox(ctx context.Context, req sandboxCreateRequest) (sandboxHandle, error) {
	app, err := b.client.Apps.FromName(ctx, req.AppName, &modal.AppFromNameParams{
		Environment:     b.environment,
		CreateIfMissing: true,
	})
	if err != nil {
		return nil, fmt.Errorf("resolve modal app %q: %w", req.AppName, err)
	}

	var img *modal.Image
	switch {
	case req.Image.ImageID != "":
		img, err = b.client.Images.FromID(ctx, req.Image.ImageID, nil)
		if err != nil {
			return nil, fmt.Errorf("load modal image %q: %w", req.Image.ImageID, err)
		}
	default:
		baseTag := req.Image.RegistryTag
		if baseTag == "" {
			baseTag = defaultBaseRegistryImage
		}
		img = b.client.Images.FromRegistry(baseTag, nil)
		for _, layer := range req.Image.Layers {
			if len(layer) > 0 {
				img = img.DockerfileCommands(layer, nil)
			}
		}
	}

	params := *req.Params
	if len(req.Secrets) > 0 {
		secrets := make([]*modal.Secret, 0, len(req.Secrets))
		var secParams *modal.SecretFromNameParams
		if b.environment != "" {
			secParams = &modal.SecretFromNameParams{Environment: b.environment}
		}
		for _, name := range req.Secrets {
			sec, err := b.client.Secrets.FromName(ctx, name, secParams)
			if err != nil {
				return nil, fmt.Errorf("resolve modal secret %q: %w", name, err)
			}
			secrets = append(secrets, sec)
		}
		params.Secrets = secrets
	}
	if len(req.Volumes) > 0 {
		volumes := make(map[string]*modal.Volume, len(req.Volumes))
		for _, vm := range req.Volumes {
			vol, err := b.client.Volumes.FromName(ctx, vm.Name, &modal.VolumeFromNameParams{
				CreateIfMissing: true,
				Environment:     b.environment,
			})
			if err != nil {
				return nil, fmt.Errorf("resolve modal volume %q: %w", vm.Name, err)
			}
			volumes[vm.MountPath] = vol
		}
		params.Volumes = volumes
	}

	createCtx, created := withCreatedSandbox(ctx)
	sb, err := b.client.Sandboxes.Create(createCtx, app, img, &params)
	if err != nil {
		if id := created.get(); id != "" {
			return nil, b.discardCreated(ctx, id, err)
		}
		return nil, err
	}
	return &modalSDKSandbox{sb: sb, handles: &b.execHandles}, nil
}

// discardCreated terminates the sandbox that a failed create left behind, for
// which the SDK gave no handle.
func (b *modalSDKBackend) discardCreated(ctx context.Context, sandboxID string, cause error) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.SandboxCleanupTimeout)
	defer cancel()
	sb, err := b.GetSandbox(cctx, sandboxID)
	if isNotFoundError(err) {
		return cause
	}
	if err != nil {
		return fmt.Errorf("%w; %w", cause, types.LeftRunningError(sandboxID, err))
	}
	return discardSandbox(ctx, sb, cause)
}

func (b *modalSDKBackend) GetSandbox(ctx context.Context, sandboxID string) (sandboxHandle, error) {
	sb, err := b.client.Sandboxes.FromID(ctx, sandboxID, nil)
	if err != nil {
		return nil, err
	}
	return &modalSDKSandbox{sb: sb, handles: &b.execHandles}, nil
}

func (b *modalSDKBackend) Close() {
	if b.client != nil {
		b.client.Close()
	}
}

type modalSDKSandbox struct {
	sb      *modal.Sandbox
	handles *execHandles // for Exec only: anything else asks Modal with a new handle
}

func (s *modalSDKSandbox) ID() string {
	return s.sb.SandboxID
}

func (s *modalSDKSandbox) WaitUntilReady(ctx context.Context, timeout time.Duration) error {
	return s.sb.WaitUntilReady(ctx, timeout, nil)
}

func (s *modalSDKSandbox) ExperimentalPause(ctx context.Context) error {
	// Without Wait it returns when Modal has accepted the request, and an error
	// while saving the state would go unnoticed.
	return s.sb.ExperimentalPause(ctx, &modal.SandboxExperimentalPauseParams{Wait: true})
}

func (s *modalSDKSandbox) ExperimentalResume(ctx context.Context) error {
	return s.sb.ExperimentalResume(ctx, nil)
}

func (s *modalSDKSandbox) Poll(ctx context.Context) (*int, error) {
	return s.sb.Poll(ctx, nil)
}

func (s *modalSDKSandbox) Status(ctx context.Context) (*modal.SandboxStatus, error) {
	return s.sb.Status(ctx, nil)
}

func (s *modalSDKSandbox) Terminate(ctx context.Context, wait bool) (int, error) {
	s.handles.drop(s.sb.SandboxID)
	defer s.handles.drop(s.sb.SandboxID) // of a command that ended meanwhile
	return s.sb.Terminate(ctx, &modal.SandboxTerminateParams{Wait: wait})
}

func (s *modalSDKSandbox) Tunnels(ctx context.Context, timeout time.Duration) (map[int]string, error) {
	tunnels, err := s.sb.Tunnels(ctx, timeout, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[int]string, len(tunnels))
	for port, t := range tunnels {
		if t != nil {
			out[port] = t.URL()
		}
	}
	return out, nil
}

func (s *modalSDKSandbox) SnapshotFilesystem(ctx context.Context, ttl time.Duration) (string, error) {
	img, err := s.sb.SnapshotFilesystem(ctx, snapshotParams(ttl))
	if err != nil {
		return "", err
	}
	if img == nil || img.ImageID == "" {
		return "", fmt.Errorf("modal SnapshotFilesystem returned empty image ID")
	}
	return img.ImageID, nil
}

// snapshotParams sets both the lifetime and the time limit, whose defaults do
// not suit modalbox. The SDK turns the limit into a deadline for the RPC and its
// retries; an earlier deadline of the context still applies.
func snapshotParams(ttl time.Duration) *modal.SandboxSnapshotFilesystemParams {
	if ttl == 0 {
		// The SDK would silently turn zero into a hard 30-day cutoff.
		ttl = modal.NoExpiryTTL
	}
	return &modal.SandboxSnapshotFilesystemParams{TTL: ttl, Timeout: types.SnapshotTimeout}
}

func (s *modalSDKSandbox) ExperimentalGetExitSnapshot(ctx context.Context, timeout time.Duration) (string, error) {
	var params *modal.SandboxExperimentalGetExitSnapshotParams
	if timeout > 0 {
		d := timeout
		params = &modal.SandboxExperimentalGetExitSnapshotParams{Timeout: &d}
	}
	img, err := s.sb.ExperimentalGetExitSnapshot(ctx, params)
	if err != nil {
		return "", err
	}
	if img == nil || img.ImageID == "" {
		return "", fmt.Errorf("modal ExperimentalGetExitSnapshot returned empty image ID")
	}
	return img.ImageID, nil
}

// Exec starts cmd once. If that fails, the command may have started all the same,
// so it is not tried again with another handle.
func (s *modalSDKSandbox) Exec(ctx context.Context, cmd []string, params *modal.SandboxExecParams) (*types.ExecPipes, error) {
	sb := s.handles.take(s.sb.SandboxID)
	if sb == nil {
		sb = s.sb
	}
	cp, err := sb.Exec(ctx, cmd, params)
	if err != nil {
		return nil, err
	}
	// Once, because after that the handle may belong to the next command.
	putBack := sync.OnceFunc(func() { s.handles.put(sb) })
	return &types.ExecPipes{
		Stdin:  cp.Stdin,
		Stdout: cp.Stdout,
		Stderr: cp.Stderr,
		WaitContextFunc: func(wctx context.Context) (int, error) {
			code, err := cp.Wait(wctx, nil)
			// 128 and up: killed by a signal, perhaps because the sandbox is ending.
			if err == nil && code >= 0 && code < 128 {
				putBack()
			}
			return code, err
		},
	}, nil
}

// ModalOption customizes ModalClient construction.
type ModalOption func(*ModalClient)

// WithCredentials injects pre-resolved Modal credentials.
func WithCredentials(creds *Credentials) ModalOption {
	return func(c *ModalClient) {
		c.creds = creds
	}
}

// WithImageScripts sets the default init.sh and docker-lazy.sh contents baked
// into the universal Ubuntu devbox image when no custom image is supplied.
func WithImageScripts(initScript, dockerLazyScript string) ModalOption {
	return func(c *ModalClient) {
		c.initScript = initScript
		c.dockerLazyScript = dockerLazyScript
	}
}

// WithStore optionally wires a SQLite store so EnsureRunning and Pause persist
// updated box state (status, last_active_at, new GPU sandbox_id/tunnel_url,
// snapshot_image_id) when changed.
func WithStore(store types.Store) ModalOption {
	return func(c *ModalClient) {
		c.store = store
	}
}

// WithLockDir configures the directory used for cross-process per-box advisory
// file locks. When unset, ModalClient lazily defaults to
// filepath.Join(types.StateDir(), "locks").
func WithLockDir(dir string) ModalOption {
	return func(c *ModalClient) {
		c.lockDir = strings.TrimSpace(dir)
		if c.lockDir != "" {
			c.disableFileLock = false
		}
	}
}

// WithWaitNotice makes the client call notify, possibly from another goroutine,
// when an operation has been waiting for a while because the box is busy.
func WithWaitNotice(notify func(msg string)) ModalOption {
	return func(c *ModalClient) {
		c.onWait = notify
	}
}

// WithDisableFileLock disables cross-process advisory file locking and falls
// back to in-process per-box mutex serialization only.
func WithDisableFileLock() ModalOption {
	return func(c *ModalClient) {
		c.disableFileLock = true
		c.lockDir = ""
	}
}

func withBackend(backend sandboxBackend) ModalOption {
	return func(c *ModalClient) {
		c.backend = backend
	}
}

func withCredentialResolver(resolver *CredentialResolver) ModalOption {
	return func(c *ModalClient) {
		c.credResolver = resolver
	}
}

// errNameReused means that a box was removed, or never recorded, and its name
// belongs to another box.
var errNameReused = errors.New("the box name was taken by another box")

type cachedBoxTransition struct {
	prevSandboxID string
	box           *types.Box
}

// ModalClient manages Modal sandboxes behind the types.LifecycleClient interface.
// SDK dialing is deferred lazily until the first Modal API call or CheckAuth.
type ModalClient struct {
	cfg              *types.Config
	creds            *Credentials
	credResolver     *CredentialResolver
	initScript       string
	dockerLazyScript string
	store            types.Store
	lockDir          string
	disableFileLock  bool
	onWait           func(msg string)

	backendMu  sync.Mutex
	backend    sandboxBackend
	connecting map[patience]*connectAttempt // see connectBackend

	boxLocks    sync.Map // map[string]chan struct{}, which holds one value while locked
	recentBoxes sync.Map // map[string]cachedBoxTransition
}

// NewModalClient creates a ModalClient without eagerly dialing the Modal API.
func NewModalClient(cfg *types.Config, opts ...ModalOption) (*ModalClient, error) {
	cfgCopy := &types.Config{
		ProxyAddr: types.DefaultProxyAddr,
		AppName:   types.DefaultAppName,
	}
	if cfg != nil {
		*cfgCopy = *cfg
		if cfgCopy.AppName == "" {
			cfgCopy.AppName = types.DefaultAppName
		}
		if cfgCopy.ProxyAddr == "" {
			cfgCopy.ProxyAddr = types.DefaultProxyAddr
		}
	}

	c := &ModalClient{
		cfg:          cfgCopy,
		credResolver: DefaultCredentialResolver(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

// PersistsTo implements types.BoxStatePersister. EnsureRunning and Pause save the
// box or fail. The one exception is a wake that did not wait for a snapshot (see
// lockToWake), which leaves the new activity time to the caller.
func (c *ModalClient) PersistsTo(st types.Store) bool {
	return st != nil && c.store == st
}

// Close shuts down the underlying Modal SDK client if it was initialized.
func (c *ModalClient) Close() {
	c.backendMu.Lock()
	defer c.backendMu.Unlock()
	for p, a := range c.connecting {
		c.stopConnecting(p, a)
	}
	if c.backend != nil {
		c.backend.Close()
		c.backend = nil
	}
}

// ensureBackend returns the connection to Modal. While there is none, it waits as
// long as the SDK would, or until ctx ends. See connectBackend.
func (c *ModalClient) ensureBackend(ctx context.Context) (sandboxBackend, error) {
	return c.connectBackend(ctx, patient)
}

// clientParams resolves the credentials. It needs backendMu.
func (c *ModalClient) clientParams() (modal.ClientParams, error) {
	if c.creds == nil {
		resolver := c.credResolver
		if resolver == nil {
			resolver = DefaultCredentialResolver()
		}
		creds, err := resolver.Resolve(c.cfg)
		if err != nil {
			return modal.ClientParams{}, err
		}
		c.creds = creds
	}
	return modal.ClientParams{
		TokenID:     c.creds.TokenID,
		TokenSecret: c.creds.TokenSecret,
		Environment: c.creds.Environment,
	}, nil
}

// lockBox serializes work on a box in this process and across processes. The
// holder can be taking a long snapshot, so waiting ends when ctx does.
func (c *ModalClient) lockBox(ctx context.Context, key string) (func(), error) {
	defer c.announceWait(key)()
	return c.lockBoxQuietly(ctx, key)
}

func (c *ModalClient) lockBoxQuietly(ctx context.Context, key string) (func(), error) {
	if key == "" {
		key = "_default"
	}
	mu := c.boxMutex(key)
	select {
	case mu <- struct{}{}:
	default:
		select {
		case mu <- struct{}{}:
		case <-ctx.Done():
			return nil, fmt.Errorf("box %q is busy with another operation: %w", key, ctx.Err())
		}
	}

	var fileUnlock func()
	if lockDir := c.resolveLockDir(); lockDir != "" {
		fn, err := waitBoxFileLock(ctx, lockDir, key)
		if errors.Is(err, errLockHeld) {
			<-mu
			return nil, fmt.Errorf("box %q is busy in another modalbox process: %w", key, ctx.Err())
		}
		fileUnlock = fn // nil if files cannot be locked here
	}
	return unlockBox(mu, fileUnlock), nil
}

// boxMutex is the lock of a box in this process: a channel that holds one value
// while it is locked.
func (c *ModalClient) boxMutex(key string) chan struct{} {
	v, _ := c.boxLocks.LoadOrStore(key, make(chan struct{}, 1))
	return v.(chan struct{})
}

// unlockBox returns the idempotent release of a box lock. fileUnlock may be nil.
func unlockBox(mu chan struct{}, fileUnlock func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			if fileUnlock != nil {
				fileUnlock()
			}
			<-mu
		})
	}
}

func (c *ModalClient) resolveLockDir() string {
	if c.disableFileLock {
		return ""
	}
	if c.lockDir != "" {
		return c.lockDir
	}
	dir, _ := defaultLockDir()
	return dir
}

func defaultLockDir() (string, error) {
	stateDir, err := types.StateDir()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(stateDir) == "" {
		return "", errors.New("state directory is not known")
	}
	return filepath.Join(stateDir, "locks"), nil
}

func boxLockKey(box *types.Box) string {
	if box == nil {
		return ""
	}
	if box.Name != "" {
		return box.Name
	}
	return box.SandboxID
}

// CheckAuth verifies Modal credentials and connectivity against the configured
// Modal app. If Modal cannot be reached, it fails within seconds with
// types.ErrModalUnreachable.
func (c *ModalClient) CheckAuth(ctx context.Context) error {
	stop := timing.Start(ctx, "auth.init")
	backend, err := c.connectBackend(ctx, brief)
	stop()
	if err != nil {
		return err
	}
	appName := types.DefaultAppName
	if c.cfg != nil && c.cfg.AppName != "" {
		appName = c.cfg.AppName
	}
	stop = timing.Start(ctx, "auth.check_app")
	err = backend.CheckApp(ctx, appName)
	stop()
	if err != nil {
		return fmt.Errorf("modal authentication check failed: %w", err)
	}
	return nil
}

// Create provisions a new Modal sandbox according to the resolved profile.
// Persistent profiles (dev, lite) create sx-* persistent sandboxes and run the
// one-time bootstrap exec. GPU profiles create V1 gVisor sandboxes that use
// SnapshotFilesystem on pause.
func (c *ModalClient) Create(ctx context.Context, opts types.CreateOpts) (created *types.Box, err error) {
	if opts.AppName == "" && c.cfg != nil && c.cfg.AppName != "" {
		opts.AppName = c.cfg.AppName
	}
	if opts.Image == "" && c.cfg != nil && c.cfg.DefaultImage != "" {
		opts.Image = c.cfg.DefaultImage
	}
	if opts.InitScript == "" && c.initScript != "" {
		opts.InitScript = c.initScript
	}
	if opts.DockerLazyScript == "" && c.dockerLazyScript != "" {
		opts.DockerLazyScript = c.dockerLazyScript
	}

	resolved, profile, err := ResolveCreateOpts(opts)
	if err != nil {
		return nil, err
	}

	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil, err
	}

	done := c.markCreating(ctx, resolved.Name)
	defer func() {
		if err != nil {
			done()
		} else {
			time.AfterFunc(createRecordGrace, done)
		}
	}()

	imgSpec := buildImageSpec(resolved)
	c.noteImageUse(ctx, imgSpec.ImageID)
	modalRuntime := modalRuntimeFromType(resolved.Runtime)
	bootstrapEnv := buildBootstrapEnv(resolved.SSHPubKey, resolved.AuthToken, resolved.Services, resolved.EncryptedPort, resolved.Runtime, resolved.EnvVars)
	if resolved.NoServices && len(resolved.Services) == 0 {
		bootstrapEnv["MODALBOX_SERVICES"] = noServices
	}

	var sb sandboxHandle
	var refused refusedOptions
	if profile.Persistent {
		var limitsRejected bool
		sb, limitsRejected, err = c.createPersistentSandbox(ctx, backend, resolved, profile, imgSpec, modalRuntime, bootstrapEnv)
		if err != nil && shouldFallbackToV1(err, len(resolved.Volumes) > 0) {
			sb, refused, err = c.createV1Sandbox(ctx, backend, resolved, profile, imgSpec, modalRuntime, bootstrapEnv)
		}
		if err != nil {
			return nil, sourceImageError(err, imgSpec.ImageID)
		}
		if limitsRejected {
			c.noteSessionLimitsRejected(ctx, resolved)
			resolved.IdleSecs = sdkPersistentIdleSecs
			resolved.SessionSecs = sdkPersistentSessionSecs
		}
	} else {
		sb, refused, err = c.createV1Sandbox(ctx, backend, resolved, profile, imgSpec, modalRuntime, bootstrapEnv)
		if err != nil {
			return nil, sourceImageError(err, imgSpec.ImageID)
		}
	}

	var gpuGranted string
	if !strings.HasPrefix(sb.ID(), "sx-") && isGPUPreferenceList(resolved.GPU) {
		// Best effort: an unknown granted type only makes estimates an upper bound.
		gpuGranted, _ = probeGrantedGPU(ctx, sb, "create.gpu_probe")
	}

	ports := resolved.AllPorts()
	stopTunnels := timing.Start(ctx, "create.tunnels")
	tunnelURLs, err := fetchTunnelURLs(ctx, sb, ports, resolved.EncryptedPort)
	stopTunnels()
	if err != nil {
		return nil, discardSandbox(ctx, sb, fmt.Errorf("fetch tunnel url for box %q: %w", resolved.Name, err))
	}

	if resolved.RepoURL != "" && !resolved.SkipRepoClone {
		stopClone := timing.Start(ctx, "create.clone")
		err := cloneRepoExec(ctx, sb, resolved.RepoURL, resolved.EnvVars)
		stopClone()
		if err != nil {
			return nil, discardSandbox(ctx, sb, fmt.Errorf("clone repository for box %q: %w", resolved.Name, err))
		}
	}

	now := time.Now().UTC()
	box := &types.Box{
		Name:          resolved.Name,
		SandboxID:     sb.ID(),
		Profile:       resolved.Profile,
		Runtime:       resolved.Runtime,
		GPU:           resolved.GPU,
		IdleSecs:      resolved.IdleSecs,
		SessionSecs:   resolved.SessionSecs,
		EncryptedPort: resolved.EncryptedPort,
		ExtraPorts:    append([]int(nil), resolved.ExtraPorts...),
		TunnelURL:     tunnelURLs[resolved.EncryptedPort],
		TunnelURLs:    tunnelURLs,
		AuthToken:     resolved.AuthToken,
		Services:      resolved.Services,
		Secrets:       append([]string(nil), resolved.Secrets...),
		Volumes:       append([]types.VolumeMount(nil), resolved.Volumes...),
		RepoURL:       resolved.RepoURL,
		Status:        types.StatusRunning,
		CreatedAt:     now,
		LastActiveAt:  now,
		GPUGranted:    gpuGranted,
		Tags:          cloneStringMap(resolved.Tags),
		SourceImageID: imgSpec.ImageID,
	}
	c.recordRefused(ctx, box, refused)
	return box, nil
}

// discardSandbox terminates sb, which was just created and cannot be used
// because of cause, even if ctx is done. It returns cause, extended if sb may
// still be running.
func discardSandbox(ctx context.Context, sb sandboxHandle, cause error) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.SandboxCleanupTimeout)
	defer cancel()
	if _, err := sb.Terminate(cctx, false); err != nil && !isNotFoundError(err) {
		return fmt.Errorf("%w; %w", cause, types.LeftRunningError(sb.ID(), err))
	}
	return cause
}

type bootstrapError struct {
	err error
}

func (e *bootstrapError) Error() string { return e.err.Error() }
func (e *bootstrapError) Unwrap() error { return e.err }

// Session limits that Modal Go SDK v0.12.1 gives a persistent sandbox unless
// experimental options set others (persistentSandboxSessionTimeout and
// persistentSandboxSessionIdleTimeout in sandbox_impl_persistent.go). They are
// not exported and SandboxCreateParams.Timeout/IdleTimeout are rejected.
const (
	sdkPersistentSessionSecs = 60 * 60
	sdkPersistentIdleSecs    = 5 * 60
)

// noteSessionLimitsRejected records in the box's event log that it runs with
// the SDK's default session limits instead of the ones that were asked for.
func (c *ModalClient) noteSessionLimitsRejected(ctx context.Context, opts types.CreateOpts) {
	c.logWarning(ctx, opts.Name, fmt.Sprintf(
		"Modal rejected the session limit options; the box pauses after %ds idle and %ds per session instead of the requested %ds and %ds",
		sdkPersistentIdleSecs, sdkPersistentSessionSecs, opts.IdleSecs, opts.SessionSecs))
}

// createPersistentSandbox creates and bootstraps an sx- sandbox.
//
// opts.IdleSecs and opts.SessionSecs go into the sandbox definition through
// experimental options. If they are rejected, the create is retried without
// them and limitsRejected is true: the SDK's defaults (sdkPersistent*Secs) apply.
func (c *ModalClient) createPersistentSandbox(
	ctx context.Context,
	backend sandboxBackend,
	opts types.CreateOpts,
	profile types.Profile,
	imgSpec imageSpec,
	modalRuntime modal.SandboxRuntime,
	bootstrapEnv map[string]string,
) (sb sandboxHandle, limitsRejected bool, err error) {
	// The sandbox starts before the bootstrap, with the configuration in its image.
	// If that is of another box, the id in the command keeps modalbox-init from
	// starting services with it, which the other box's token would open.
	boxID := rand.Text()
	bootstrapEnv = cloneStringMap(bootstrapEnv)
	bootstrapEnv["MODALBOX_BOX_ID"] = boxID
	req := sandboxCreateRequest{
		AppName: opts.AppName,
		Image:   imgSpec,
		Secrets: append([]string(nil), opts.Secrets...),
		Volumes: append([]types.VolumeMount(nil), opts.Volumes...),
		Params: &modal.SandboxCreateParams{
			CPU:                    profile.CPUFloor,
			MemoryMiB:              profile.MemoryFloorMB,
			Runtime:                modalRuntime,
			EncryptedPorts:         opts.AllPorts(),
			Command:                []string{modalboxInitPath, "--box-id=" + boxID},
			ExperimentalPersistent: true,
			// Required to be zero/nil by Modal Go SDK v0.12.1 createSandboxPersistent:
			Timeout:     0,
			IdleTimeout: 0,
			Env:         nil,
			Name:        "",
			Tags:        nil,
			ExperimentalOptions: map[string]any{
				"drain_timeout_secs":                      persistentDrainTimeoutSecs,
				"resume_on_connect":                       true,
				"persistent_sandbox_session_idle_timeout": opts.IdleSecs,
				"persistent_sandbox_session_timeout":      opts.SessionSecs,
			},
		},
	}

	createStart := time.Now()
	sb, err = backend.CreateSandbox(ctx, req)
	if err != nil && isExperimentalOptionsInvalidError(err) {
		limitsRejected = true
		fallbackParams := *req.Params
		fallbackParams.ExperimentalOptions = map[string]any{
			"drain_timeout_secs": persistentDrainTimeoutSecs,
		}
		fallbackReq := req
		fallbackReq.Params = &fallbackParams
		sb, err = backend.CreateSandbox(ctx, fallbackReq)
	}
	if err != nil {
		timing.Since(ctx, "create.persistent_rejected", createStart)
		return nil, false, fmt.Errorf("create persistent sandbox for %q: %w", opts.Name, err)
	}
	timing.Since(ctx, "create.sandbox", createStart)

	stopBootstrap := timing.Start(ctx, "create.bootstrap")
	err = runBootstrapExec(ctx, sb, bootstrapEnv)
	stopBootstrap()
	if err != nil {
		return nil, false, discardSandbox(ctx, sb, &bootstrapError{err: fmt.Errorf("bootstrap persistent sandbox %s: %w", sb.ID(), err)})
	}

	return sb, limitsRejected, nil
}

func (c *ModalClient) createV1Sandbox(
	ctx context.Context,
	backend sandboxBackend,
	opts types.CreateOpts,
	profile types.Profile,
	imgSpec imageSpec,
	modalRuntime modal.SandboxRuntime,
	bootstrapEnv map[string]string,
) (sandboxHandle, refusedOptions, error) {
	gpu, gpus := gpuParams(opts.GPU)
	req := sandboxCreateRequest{
		AppName: opts.AppName,
		Image:   imgSpec,
		Secrets: append([]string(nil), opts.Secrets...),
		Volumes: append([]types.VolumeMount(nil), opts.Volumes...),
		Params: &modal.SandboxCreateParams{
			CPU:                    profile.CPUFloor,
			MemoryMiB:              profile.MemoryFloorMB,
			Runtime:                modalRuntime,
			GPU:                    gpu,
			GPUs:                   gpus,
			Tags:                   buildSandboxTags(opts.Name, opts.Profile, opts.GPU, opts.Tags, time.Now()),
			IdleTimeout:            time.Duration(opts.IdleSecs) * time.Second,
			Timeout:                time.Duration(opts.SessionSecs) * time.Second,
			EncryptedPorts:         opts.AllPorts(),
			Command:                []string{modalboxInitPath},
			Env:                    bootstrapEnv,
			ExperimentalPersistent: false,
			ExperimentalOptions: map[string]any{
				"enable_exit_snapshot": true,
			},
		},
	}

	stop := timing.Start(ctx, "create.sandbox")
	sb, refused, err := createV1SandboxWithFallback(ctx, backend, req)
	stop()
	if err != nil {
		return nil, refused, fmt.Errorf("create %s sandbox for %q: %w", opts.Profile, opts.Name, err)
	}
	return sb, refused, nil
}

// refusedOptions says what Modal rejected at create time and the sandbox
// therefore runs without.
type refusedOptions struct {
	tags         bool
	exitSnapshot bool
}

// recordRefused notes on box, and in its event log, what its new sandbox runs
// without. The caller persists the box.
func (c *ModalClient) recordRefused(ctx context.Context, box *types.Box, refused refusedOptions) {
	box.TagsRejected = refused.tags
	box.ExitSnapshotRejected = refused.exitSnapshot
	for _, w := range types.SandboxWarnings(box) {
		c.logWarning(ctx, box.Name, w)
	}
}

func (c *ModalClient) logWarning(ctx context.Context, boxName, detail string) {
	if c.store != nil && boxName != "" {
		_ = c.store.LogEvent(ctx, boxName, types.EventWarning, detail)
	}
}

// createV1SandboxWithFallback creates a V1/V2 sandbox, retrying without tags
// if Modal rejects them and without experimental options if Modal rejects
// those. Neither may block creating a box, but the caller has to pass on what
// was refused: without tags `modalbox reap` and `modalbox cost` miss the
// sandbox, and without enable_exit_snapshot its files are lost if it stops by
// itself.
func createV1SandboxWithFallback(ctx context.Context, backend sandboxBackend, req sandboxCreateRequest) (sandboxHandle, refusedOptions, error) {
	var refused refusedOptions
	params := *req.Params
	for {
		attemptReq := req
		attemptParams := params
		attemptReq.Params = &attemptParams
		attemptStart := time.Now()
		sb, err := backend.CreateSandbox(ctx, attemptReq)
		if err == nil {
			return sb, refused, nil
		}
		switch {
		case len(params.Tags) > 0 && isTagsRejectedError(err):
			timing.Since(ctx, "create.tags_rejected", attemptStart)
			params.Tags = nil
			refused.tags = true
		case params.ExperimentalOptions != nil && isExperimentalOptionsInvalidError(err):
			params.ExperimentalOptions = nil
			refused.exitSnapshot = true
		default:
			return nil, refused, err
		}
	}
}

func runBootstrapExec(ctx context.Context, sb sandboxHandle, env map[string]string) error {
	pipes, err := sb.Exec(ctx, []string{modalboxInitPath, "--bootstrap"}, &modal.SandboxExecParams{
		Stdout:  modal.Pipe,
		Stderr:  modal.Pipe,
		Env:     env,
		Timeout: bootstrapExecTimeout,
	})
	if err != nil {
		return err
	}

	var stderrOut string
	if pipes != nil && pipes.Stderr != nil {
		data, _ := io.ReadAll(io.LimitReader(pipes.Stderr, 8192))
		stderrOut = strings.TrimSpace(string(data))
		_ = pipes.Stderr.Close()
	}
	if pipes != nil && pipes.Stdout != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(pipes.Stdout, 8192))
		_ = pipes.Stdout.Close()
	}

	code, err := pipes.WaitContext(ctx)
	if err != nil {
		return err
	}
	if code != 0 {
		if stderrOut != "" {
			return fmt.Errorf("%w: %s", &types.ExitError{Code: code}, stderrOut)
		}
		return &types.ExitError{Code: code}
	}
	return nil
}

// WorkspaceDir is the dev user's workspace directory inside every box.
const WorkspaceDir = "/home/dev/workspace"

// RepoCloneDir returns the directory inside the box that `--repo repoURL` is
// cloned into at create time: WorkspaceDir/<repo name>, or WorkspaceDir itself
// when no safe directory name can be derived from the URL.
func RepoCloneDir(repoURL string) string {
	if name := repoDirName(repoURL); name != "" {
		return WorkspaceDir + "/" + name
	}
	return WorkspaceDir
}

func cloneRepoExec(ctx context.Context, sb sandboxHandle, repoURL string, envVars map[string]string) error {
	targetDir := RepoCloneDir(repoURL)

	const cloneScript = `set -euo pipefail
mkdir -p /home/dev/workspace
if id -u dev >/dev/null 2>&1; then
  chown dev:dev /home/dev/workspace
  if command -v sudo >/dev/null 2>&1; then
    exec sudo -E -u dev -H -- bash -c 'if [ -f /home/dev/.modalbox_env ]; then . /home/dev/.modalbox_env; fi; GIT_TERMINAL_PROMPT=0 exec git clone -- "$1" "$2"' _ "$1" "$2"
  fi
  MODALBOX_CLONE_URL="$1" MODALBOX_CLONE_DIR="$2" exec su -s /bin/bash dev -c 'if [ -f /home/dev/.modalbox_env ]; then . /home/dev/.modalbox_env; fi; GIT_TERMINAL_PROMPT=0 exec git clone -- "$MODALBOX_CLONE_URL" "$MODALBOX_CLONE_DIR"'
fi
GIT_TERMINAL_PROMPT=0 exec git clone -- "$1" "$2"`

	var execEnv map[string]string
	if len(envVars) > 0 {
		execEnv = make(map[string]string, len(envVars))
		for k, v := range envVars {
			execEnv[k] = v
		}
	}

	pipes, err := sb.Exec(ctx, []string{"bash", "-c", cloneScript, "_", repoURL, targetDir}, &modal.SandboxExecParams{
		Stdout:  modal.Pipe,
		Stderr:  modal.Pipe,
		Env:     execEnv,
		Timeout: repoCloneTimeout,
	})
	if err != nil {
		return err
	}

	var stderrOut string
	if pipes != nil && pipes.Stderr != nil {
		data, _ := io.ReadAll(io.LimitReader(pipes.Stderr, 8192))
		stderrOut = strings.TrimSpace(string(data))
		_ = pipes.Stderr.Close()
	}
	if pipes != nil && pipes.Stdout != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(pipes.Stdout, 8192))
		_ = pipes.Stdout.Close()
	}

	code, err := pipes.WaitContext(ctx)
	if err != nil {
		return err
	}
	if code != 0 {
		if stderrOut != "" {
			return fmt.Errorf("%w: %s", &types.ExitError{Code: code}, stderrOut)
		}
		return &types.ExitError{Code: code}
	}
	return nil
}

func repoDirName(repoURL string) string {
	trimmed := strings.TrimSpace(repoURL)
	if trimmed == "" {
		return ""
	}
	var rawPath string
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return ""
		}
		rawPath = parsed.Path
	} else if idx := strings.IndexByte(trimmed, ':'); idx >= 0 {
		rawPath = trimmed[idx+1:]
	} else {
		rawPath = trimmed
	}

	rawPath = strings.TrimRight(rawPath, "/")
	if rawPath == "" || rawPath == "/" {
		return ""
	}
	base := path.Base(rawPath)
	base = strings.TrimSuffix(base, ".git")
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == ".." || strings.HasPrefix(base, "-") {
		return ""
	}
	for _, r := range base {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-') {
			return ""
		}
	}
	return base
}

// EnsureRunning guarantees the box's sandbox is active and ready.
// Concurrent calls check a running box together. Everything that changes a box is
// done under its exclusive lock, so duplicate resumes or GPU snapshot recreates
// never occur.
//
// It fails with types.ErrExitSnapshotUnknown instead of waking a box from a
// snapshot that may not be its last state; see WakeFromOlderSnapshot.
func (c *ModalClient) EnsureRunning(ctx context.Context, box *types.Box) (*types.Box, error) {
	return c.WakeWith(ctx, box, WakeOpts{})
}

// WakeOpts changes how WakeWith wakes a box. The zero value is EnsureRunning.
type WakeOpts struct {
	// AcceptOlder is WakeFromOlderSnapshot.
	AcceptOlder bool
	// GPU, if set, replaces the GPU type or preference list of the box, for this
	// wake and, if it succeeds, for later ones.
	GPU string
}

// WakeWith is EnsureRunning with options. It fails if opts.GPU differs from
// what a running box was started with, because only a new sandbox can get
// another GPU.
func (c *ModalClient) WakeWith(ctx context.Context, box *types.Box, opts WakeOpts) (*types.Box, error) {
	if box == nil {
		return nil, fmt.Errorf("%w: box is nil", types.ErrInvalidConfig)
	}
	if opts.GPU != "" {
		if box.Profile != types.ProfileGPU {
			return nil, fmt.Errorf("%w: box %q has no GPU (profile %s), and a wake cannot add one; `modalbox up <name> --gpu ... --from %s` makes a GPU box with its files", types.ErrInvalidConfig, box.Name, box.Profile, box.Name)
		}
		gpus, err := NormalizeGPUList(opts.GPU)
		if err != nil {
			return nil, err
		}
		opts.GPU = strings.Join(gpus, ",")
	}
	woken, err := c.ensureRunning(ctx, box, opts)
	if err == nil && opts.GPU != "" && woken.GPU != opts.GPU {
		return nil, fmt.Errorf("%w: box %q is already running with --gpu %s; `modalbox pause %s` first, then wake it with --gpu %s", types.ErrInvalidConfig, woken.Name, woken.GPU, woken.Name, opts.GPU)
	}
	return woken, err
}

func (c *ModalClient) ensureRunning(ctx context.Context, box *types.Box, opts WakeOpts) (*types.Box, error) {
	if box.SandboxID == "" && box.SnapshotImageID == "" {
		return nil, fmt.Errorf("%w: box %q has no sandbox_id or snapshot_image_id", types.ErrInvalidConfig, box.Name)
	}

	running, unlock, err := c.lockToWake(ctx, box)
	if running != nil || err != nil {
		return running, err
	}
	defer unlock()

	// The box may have been removed while this waited for the lock. box must not
	// be used then: it would start a sandbox that no record points at.
	cur, err := c.refreshLatestBox(ctx, box)
	if err != nil {
		if errors.Is(err, types.ErrBoxNotFound) {
			return nil, fmt.Errorf("box %q was not woken, because it was removed: %w", box.Name, err)
		}
		return nil, err
	}

	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil, err
	}

	if cur.IsPersistent() {
		return c.ensurePersistentRunning(ctx, backend, cur)
	}
	return c.ensureGPURunning(ctx, backend, cur, opts)
}

func (c *ModalClient) ensurePersistentRunning(ctx context.Context, backend sandboxBackend, cur *types.Box) (*types.Box, error) {
	stop := timing.Start(ctx, "ensure.get_sandbox")
	sb, err := backend.GetSandbox(ctx, cur.SandboxID)
	stop()
	if err != nil {
		if isNotFoundError(err) {
			cur.Status = types.StatusStopped
			_ = c.persistBox(ctx, cur) // only the status, which the next look finds again
			return nil, fmt.Errorf("%w: %s", types.ErrSandboxStopped, cur.SandboxID)
		}
		return nil, fmt.Errorf("load persistent sandbox %s: %w", cur.SandboxID, err)
	}

	stop = timing.Start(ctx, "ensure.ready_check")
	readyErr := sb.WaitUntilReady(ctx, readyFastCheckTimeout)
	stop()
	if readyErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isNotFoundError(readyErr) {
			cur.Status = types.StatusStopped
			_ = c.persistBox(ctx, cur)
			return nil, fmt.Errorf("%w: %s", types.ErrSandboxStopped, cur.SandboxID)
		}
		if errors.Is(readyErr, context.Canceled) {
			return nil, readyErr
		}
		if !isSandboxPausedError(readyErr) && cur.Status != types.StatusPaused {
			return nil, fmt.Errorf("wait for sandbox %s: %w", cur.SandboxID, readyErr)
		}

		stop = timing.Start(ctx, "ensure.resume")
		err = sb.ExperimentalResume(ctx)
		stop()
		if err != nil {
			return nil, fmt.Errorf("resume sandbox %s: %w", cur.SandboxID, err)
		}
		stop = timing.Start(ctx, "ensure.wait_ready")
		err = sb.WaitUntilReady(ctx, readyResumeTimeout)
		stop()
		if err != nil {
			return nil, fmt.Errorf("wait for resumed sandbox %s: %w", cur.SandboxID, err)
		}
	}

	if needsTunnelRefresh(cur) {
		ports := cur.AllPorts()
		stop = timing.Start(ctx, "ensure.tunnels")
		urls, err := fetchTunnelURLs(ctx, sb, ports, cur.EncryptedPort)
		stop()
		if err != nil {
			return nil, fmt.Errorf("refresh tunnel url for %s: %w", cur.SandboxID, err)
		}
		cur.TunnelURLs = urls
		cur.TunnelURL = urls[cur.EncryptedPort]
	}

	cur.Status = types.StatusRunning
	cur.LastActiveAt = time.Now().UTC()
	if cur.Name != "" {
		c.recentBoxes.Store(cur.Name, cachedBoxTransition{
			prevSandboxID: cur.SandboxID,
			box:           cloneBox(cur),
		})
	}
	if err := c.saveRunning(ctx, cur); err != nil {
		return nil, foundRunningError(cur, err)
	}
	return cur, nil
}

// ensureGPURunning wakes a box that is paused as a filesystem snapshot. With
// acceptOlder it settles for an older snapshot when the last state of the box
// cannot be had.
func (c *ModalClient) ensureGPURunning(ctx context.Context, backend sandboxBackend, cur *types.Box, opts WakeOpts) (*types.Box, error) {
	acceptOlder := opts.AcceptOlder
	// olderImageID and olderInfo are the box's snapshot before an exit snapshot
	// replaced it.
	var olderImageID string
	var olderInfo *types.ImageInfo
	var exited sandboxHandle // cur's previous sandbox, if Modal still knows it
	var noLastState error    // why the box has to continue from an older snapshot
	if cur.SandboxID != "" {
		stop := timing.Start(ctx, "ensure.get_sandbox")
		sb, err := backend.GetSandbox(ctx, cur.SandboxID)
		stop()
		if err == nil {
			stop = timing.Start(ctx, "ensure.poll")
			exitCode, pollErr := sb.Poll(ctx)
			stop()
			if pollErr == nil && exitCode == nil {
				if needsTunnelRefresh(cur) {
					ports := cur.AllPorts()
					stop = timing.Start(ctx, "ensure.tunnels")
					urls, tErr := fetchTunnelURLs(ctx, sb, ports, cur.EncryptedPort)
					stop()
					if tErr != nil {
						return nil, fmt.Errorf("refresh tunnel url for %s: %w", cur.SandboxID, tErr)
					}
					cur.TunnelURLs = urls
					cur.TunnelURL = urls[cur.EncryptedPort]
				}
				cur.Status = types.StatusRunning
				cur.LastActiveAt = time.Now().UTC()
				if cur.Name != "" {
					c.recentBoxes.Store(cur.Name, cachedBoxTransition{
						prevSandboxID: cur.SandboxID,
						box:           cloneBox(cur),
					})
				}
				if err := c.saveRunning(ctx, cur); err != nil {
					return nil, foundRunningError(cur, err)
				}
				return cur, nil
			}
			if pollErr != nil && !isNotFoundError(pollErr) {
				return nil, fmt.Errorf("poll gpu sandbox %s: %w", cur.SandboxID, pollErr)
			}
			exited = sb
			// The existing GPU sandbox has exited (for example after hitting
			// its 5-10m auto-idle timeout). Prefer its automatic exit snapshot
			// when available so work survives idle stops. A box that `pause`
			// stopped also has an exit snapshot, but Modal deletes that one
			// after 30 days while the pause snapshot is kept, so it is not used.
			if !cur.SnapshotIsFinal() {
				stop = timing.Start(ctx, "ensure.exit_snapshot")
				exitID, exitErr := findExitSnapshot(ctx, sb, exitSnapshotTimeout)
				stop()
				switch {
				case exitErr == nil:
					if exitID != cur.SnapshotImageID {
						olderImageID, olderInfo = cur.SnapshotImageID, cur.SnapshotInfo
						c.setSnapshot(ctx, cur, exitImageInfo(exitID, cur))
						cur.Status = types.StatusPaused
						// Saved again after the create. If that fails, the sandbox
						// ID on record still leads to this image.
						_ = c.persistBox(ctx, cur)
					}
				case ctx.Err() != nil:
					return nil, ctx.Err()
				case errors.Is(exitErr, types.ErrExitSnapshotUnknown) && (!acceptOlder || cur.SnapshotImageID == ""):
					// A newer state may exist. Keep the sandbox ID, the only
					// way to ask for it again.
					cur.Status = types.StatusPaused
					_ = c.persistBox(ctx, cur)
					return nil, wakeUnknownError(cur, exitErr)
				default:
					noLastState = exitErr
				}
			}
		} else if !isNotFoundError(err) {
			return nil, fmt.Errorf("load gpu sandbox %s: %w", cur.SandboxID, err)
		} else if !cur.SnapshotIsFinal() {
			noLastState = fmt.Errorf("%w: Modal no longer knows the sandbox", errNoExitSnapshot)
		}
	}

	if cur.SnapshotImageID == "" {
		cur.Status = types.StatusStopped
		_ = c.persistBox(ctx, cur)
		return nil, fmt.Errorf("%w: gpu sandbox %s is stopped and has no snapshot image", types.ErrSandboxStopped, cur.SandboxID)
	}

	prevSandboxID := cur.SandboxID
	profile, profileErr := GetProfile(cur.Profile)
	idleSecs := cur.IdleSecs
	if idleSecs <= 0 {
		if profileErr == nil && profile.DefaultIdle > 0 {
			idleSecs = profile.DefaultIdle
		} else {
			idleSecs = types.DefaultGPUIdleSecs
		}
	}
	sessionSecs := cur.SessionSecs
	if sessionSecs <= 0 {
		sessionSecs = types.DefaultSessionSecs
	}
	appName := types.DefaultAppName
	if c.cfg != nil && c.cfg.AppName != "" {
		appName = c.cfg.AppName
	}
	rt := cur.Runtime
	if rt == "" {
		if profileErr == nil && profile.Runtime != "" {
			rt = profile.Runtime
		} else {
			rt = types.RuntimeGVisor
		}
	}

	ports := cur.AllPorts()
	env := buildBootstrapEnv("", cur.AuthToken, cur.Services, cur.EncryptedPort, rt, nil)
	// cur keeps its own GPU until the new sandbox exists: a wake that fails must
	// not change what the next one asks for.
	wantGPU := cur.GPU
	if opts.GPU != "" {
		wantGPU = opts.GPU
	}
	gpu, gpus := gpuParams(wantGPU)
	req := sandboxCreateRequest{
		AppName: appName,
		Image:   imageSpec{ImageID: cur.SnapshotImageID},
		Secrets: append([]string(nil), cur.Secrets...),
		Volumes: append([]types.VolumeMount(nil), cur.Volumes...),
		Params: &modal.SandboxCreateParams{
			CPU:                    profile.CPUFloor,
			MemoryMiB:              profile.MemoryFloorMB,
			Runtime:                modalRuntimeFromType(rt),
			GPU:                    gpu,
			GPUs:                   gpus,
			Tags:                   buildSandboxTags(cur.Name, cur.Profile, wantGPU, cur.Tags, time.Now()),
			IdleTimeout:            time.Duration(idleSecs) * time.Second,
			Timeout:                time.Duration(sessionSecs) * time.Second,
			EncryptedPorts:         ports,
			Command:                []string{modalboxInitPath},
			Env:                    env,
			ExperimentalPersistent: false,
			ExperimentalOptions: map[string]any{
				"enable_exit_snapshot": true,
			},
		},
	}

	c.noteImageUse(ctx, cur.SnapshotImageID)
	stop := timing.Start(ctx, "ensure.recreate")
	newSB, refused, err := createV1SandboxWithFallback(ctx, backend, req)
	if isImageGoneError(err, cur.SnapshotImageID) && exited != nil && cur.SnapshotIsFinal() {
		// The pause snapshot is gone, but Modal also took an exit snapshot
		// when pause terminated the sandbox, and may still have it.
		id, exitErr := findExitSnapshot(ctx, exited, exitSnapshotTimeout)
		if errors.Is(exitErr, types.ErrExitSnapshotUnknown) {
			stop()
			return nil, fmt.Errorf("box %q was not woken: its pause snapshot %s no longer exists on Modal, and whether Modal still has the exit snapshot of sandbox %s could not be determined: %w. Run `modalbox wake %s` again in a moment",
				cur.Name, cur.SnapshotImageID, cur.SandboxID, exitErr, cur.Name)
		}
		if exitErr == nil && id != cur.SnapshotImageID {
			req.Image.ImageID = id
			sb, retryRefused, retryErr := createV1SandboxWithFallback(ctx, backend, req)
			if !isImageGoneError(retryErr, id) {
				newSB, refused, err = sb, retryRefused, retryErr
			}
			if retryErr == nil {
				c.setSnapshot(ctx, cur, exitImageInfo(id, cur))
			}
		}
	}
	if acceptOlder && olderImageID != "" && isImageGoneError(err, cur.SnapshotImageID) {
		noLastState = fmt.Errorf("its exit snapshot %s no longer exists on Modal", cur.SnapshotImageID)
		cur.SnapshotImageID, cur.SnapshotInfo = olderImageID, olderInfo
		olderImageID, olderInfo = "", nil
		req.Image.ImageID = cur.SnapshotImageID
		c.noteImageUse(ctx, cur.SnapshotImageID)
		newSB, refused, err = createV1SandboxWithFallback(ctx, backend, req)
	}
	stop()
	if err != nil {
		goneImageID := cur.SnapshotImageID
		if !isImageGoneError(err, goneImageID) {
			return nil, fmt.Errorf("recreate gpu sandbox from snapshot %s: %w%s", goneImageID, err, capacityHint(err, cur.Name, wantGPU))
		}
		goneErr := wakeImageGoneError(cur, cur.SnapshotInfo, goneImageID, olderImageID, time.Now(), err)
		if olderImageID != "" {
			cur.SnapshotImageID, cur.SnapshotInfo = olderImageID, olderInfo
			if err := c.persistBox(ctx, cur); err != nil {
				return nil, fmt.Errorf("%w; saving %s as the snapshot of the box failed: %w", goneErr, olderImageID, err)
			}
		}
		return nil, goneErr
	}

	stop = timing.Start(ctx, "ensure.tunnels")
	tunnelURLs, err := fetchTunnelURLs(ctx, newSB, ports, cur.EncryptedPort)
	stop()
	if err != nil {
		return nil, discardSandbox(ctx, newSB, fmt.Errorf("fetch tunnel url for recreated gpu sandbox %s: %w", newSB.ID(), err))
	}

	cur.GPU, cur.GPUGranted = wantGPU, ""
	if isGPUPreferenceList(cur.GPU) {
		// The recreated sandbox may land on a different preference entry.
		cur.GPUGranted, _ = probeGrantedGPU(ctx, newSB, "ensure.gpu_probe")
	}

	cur.SandboxID = newSB.ID()
	cur.SourceImageID = cur.SnapshotImageID
	cur.TunnelURL = tunnelURLs[cur.EncryptedPort]
	cur.TunnelURLs = tunnelURLs
	cur.Status = types.StatusRunning
	cur.LastActiveAt = time.Now().UTC()
	c.recordRefused(ctx, cur, refused)
	if err := c.saveBox(ctx, cur, prevSandboxID); err != nil {
		if errors.Is(err, types.ErrBoxNotFound) {
			err = fmt.Errorf("box %q was removed while it was being woken, so its new sandbox %s was discarded: %w", cur.Name, newSB.ID(), err)
		}
		return nil, discardSandbox(ctx, newSB, err)
	}
	if cur.Name != "" {
		c.recentBoxes.Store(cur.Name, cachedBoxTransition{
			prevSandboxID: prevSandboxID,
			box:           cloneBox(cur),
		})
	}
	if noLastState != nil {
		cur.Warning = olderSnapshotWarning(cur, prevSandboxID, noLastState)
		c.logWarning(ctx, cur.Name, cur.Warning)
	}
	return cur, nil
}

// Pause transitions the box to $0 idle.
// Persistent boxes use native ExperimentalPause; GPU boxes snapshot their
// filesystem to SnapshotImageID and terminate the running GPU container.
func (c *ModalClient) Pause(ctx context.Context, box *types.Box) (*types.Box, error) {
	if box == nil || (box.SandboxID == "" && box.SnapshotImageID == "") {
		return nil, fmt.Errorf("%w: box and sandbox_id are required", types.ErrInvalidConfig)
	}

	unlock, err := c.lockBox(ctx, boxLockKey(box))
	if err != nil {
		return nil, err
	}
	defer unlock()

	cur, err := c.refreshLatestBox(ctx, box)
	if err != nil {
		return nil, err
	}

	if cur.IsPersistent() {
		backend, err := c.ensureBackend(ctx)
		if err != nil {
			return nil, fmt.Errorf("load sandbox %s: %w", cur.SandboxID, err)
		}
		stop := timing.Start(ctx, "pause.get_sandbox")
		sb, err := backend.GetSandbox(ctx, cur.SandboxID)
		stop()
		if err != nil {
			return nil, fmt.Errorf("load sandbox %s: %w", cur.SandboxID, err)
		}
		stop = timing.Start(ctx, "pause.rpc")
		err = sb.ExperimentalPause(ctx)
		stop()
		if err != nil && !isSandboxPausedError(err) {
			return nil, fmt.Errorf("pause persistent sandbox %s: %w", cur.SandboxID, err)
		}
		cur.LastActiveAt = time.Now().UTC()
		return c.savePaused(ctx, cur)
	}

	// Non-persistent GPU box: treat already-paused boxes with a snapshot as
	// idempotent, unless their last state was not found when they stopped.
	if cur.Status == types.StatusPaused && cur.SnapshotImageID != "" &&
		(cur.SandboxID == "" || cur.SnapshotInfo == nil || cur.SnapshotIsFinal()) {
		return c.savePaused(ctx, cur)
	}
	if cur.SandboxID == "" {
		if cur.SnapshotImageID == "" {
			return nil, fmt.Errorf("%w: box and sandbox_id are required", types.ErrInvalidConfig)
		}
		cur.LastActiveAt = time.Now().UTC()
		return c.savePaused(ctx, cur)
	}

	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil, fmt.Errorf("load sandbox %s: %w", cur.SandboxID, err)
	}

	stop := timing.Start(ctx, "pause.get_sandbox")
	sb, err := backend.GetSandbox(ctx, cur.SandboxID)
	stop()
	if err != nil {
		if isNotFoundError(err) && cur.SnapshotImageID != "" {
			return c.pauseExited(ctx, cur, nil)
		}
		return nil, fmt.Errorf("load sandbox %s: %w", cur.SandboxID, err)
	}

	stop = timing.Start(ctx, "pause.poll")
	exitCode, pollErr := sb.Poll(ctx)
	stop()
	if pollErr != nil {
		if isNotFoundError(pollErr) && cur.SnapshotImageID != "" {
			return c.pauseExited(ctx, cur, nil)
		}
		return nil, fmt.Errorf("poll gpu sandbox %s: %w", cur.SandboxID, pollErr)
	}
	if exitCode != nil {
		return c.pauseExited(ctx, cur, sb)
	}

	stop = timing.Start(ctx, "pause.snapshot")
	requestedAt := time.Now().UTC()
	snapshotID, err := sb.SnapshotFilesystem(ctx, modal.NoExpiryTTL)
	stop()
	if err != nil {
		return nil, fmt.Errorf("snapshot gpu sandbox %s: %w", cur.SandboxID, err)
	}

	// The image exists now, so finish even if the caller has given up: until the
	// sandbox ends it bills, and until the image is saved nothing leads to it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.SandboxCleanupTimeout)
	defer cancel()

	info := takenImageInfo(snapshotID, types.ImageKindPause, cur, requestedAt, modal.NoExpiryTTL)
	c.recordImage(ctx, info)
	stop = timing.Start(ctx, "pause.terminate")
	_, err = sb.Terminate(ctx, true)
	stop()
	if err != nil && !isNotFoundError(err) {
		return nil, c.pauseLeftRunning(ctx, cur, info, err)
	}

	cur.SnapshotImageID = snapshotID
	cur.SnapshotInfo = info
	cur.LastActiveAt = time.Now().UTC()
	return c.savePaused(ctx, cur)
}

// pauseLeftRunning saves the snapshot info of a box whose sandbox could not be
// terminated afterwards because of err, and returns the error for that.
func (c *ModalClient) pauseLeftRunning(ctx context.Context, box *types.Box, info *types.ImageInfo, err error) error {
	// The sandbox may go on and change its files. As a pause image, info would
	// count as their last state (see types.Box.SnapshotIsFinal), and the next
	// wake would lose those changes. The first record of an image wins, so the
	// one from before has to go.
	if images, ok := c.store.(types.SnapshotImageStore); ok {
		_ = images.ForgetSnapshotImage(ctx, info.ImageID)
	}
	saved := *info
	saved.Kind = types.ImageKindSaved
	c.setSnapshot(ctx, box, &saved)
	box.Status = types.StatusRunning
	c.rememberBox(box)
	unsaved := ""
	if saveErr := c.persistBox(ctx, box); saveErr != nil {
		unsaved = fmt.Sprintf(" (which could not be saved as the snapshot of the box: %v)", saveErr)
	}
	remedy := "stop it in the Modal dashboard"
	if box.Name != "" {
		remedy = fmt.Sprintf("run `modalbox pause %s` again, remove it with `modalbox rm %s`, or stop it in the Modal dashboard", box.Name, box.Name)
	}
	return fmt.Errorf("%w: sandbox %s of box %q could not be terminated after its snapshot %s was taken%s: %w; %s",
		types.ErrSandboxLeftRunning, box.SandboxID, box.Name, info.ImageID, unsaved, err, remedy)
}

// rememberBox keeps the state of box for later calls of this client that have
// no store to read it from.
func (c *ModalClient) rememberBox(box *types.Box) {
	if box.Name != "" {
		c.recentBoxes.Store(box.Name, cachedBoxTransition{prevSandboxID: box.SandboxID, box: cloneBox(box)})
	}
}

// Snapshot captures a reusable Modal filesystem snapshot image (im-...) for box
// without terminating a running sandbox. For non-persistent boxes that are already
// paused or stopped with an existing SnapshotImageID, it checks for a newer exit
// snapshot when available and otherwise returns the existing snapshot without waking.
//
// New images are kept until they are deleted. A returned exit snapshot is not:
// Modal deletes those after 30 days.
func (c *ModalClient) Snapshot(ctx context.Context, box *types.Box) (string, error) {
	return c.snapshot(ctx, box, modal.NoExpiryTTL)
}

// SnapshotWithTTL is Snapshot for an image that Modal deletes after ttl. The
// box does not adopt the image as its own snapshot, and a box that is not
// running is refused, because its snapshot already exists.
func (c *ModalClient) SnapshotWithTTL(ctx context.Context, box *types.Box, ttl time.Duration) (string, error) {
	if ttl < time.Second || ttl%time.Second != 0 {
		return "", fmt.Errorf("%w: snapshot lifetime %s must be a whole number of seconds, at least 1s", types.ErrInvalidConfig, ttl)
	}
	return c.snapshot(ctx, box, ttl)
}

func (c *ModalClient) snapshot(ctx context.Context, box *types.Box, ttl time.Duration) (string, error) {
	if box == nil || (box.SandboxID == "" && box.SnapshotImageID == "") {
		return "", fmt.Errorf("%w: box and sandbox_id or snapshot_image_id are required", types.ErrInvalidConfig)
	}

	unlock, err := c.lockBox(ctx, boxLockKey(box))
	if err != nil {
		return "", err
	}
	defer unlock()

	cur, err := c.refreshLatestBox(ctx, box)
	if err != nil {
		return "", err
	}

	if !cur.IsPersistent() && cur.SandboxID == "" {
		if cur.SnapshotImageID != "" {
			return reuseSnapshot(cur, ttl)
		}
		return "", fmt.Errorf("%w: box %q has no sandbox_id or snapshot_image_id", types.ErrInvalidConfig, cur.Name)
	}

	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return "", err
	}

	if !cur.IsPersistent() {
		return c.snapshotV1(ctx, backend, cur, ttl)
	}
	return c.snapshotPersistent(ctx, backend, cur, ttl)
}

// reuseSnapshot returns the existing snapshot of a box that is not running.
func reuseSnapshot(box *types.Box, ttl time.Duration) (string, error) {
	if ttl != modal.NoExpiryTTL {
		return "", fmt.Errorf("%w: box %q is not running, so its existing snapshot %s would be used, and the lifetime of an existing image cannot be changed; run `modalbox wake %s` first or leave out the lifetime",
			types.ErrInvalidConfig, box.Name, box.SnapshotImageID, box.Name)
	}
	return box.SnapshotImageID, nil
}

// reuseOlderSnapshot is reuseSnapshot for a box whose last state is not
// available for the reason in noLastState. The box is recorded as paused, from
// which types.BoxSnapshotWarning tells that its snapshot is older.
func (c *ModalClient) reuseOlderSnapshot(ctx context.Context, box *types.Box, ttl time.Duration, noLastState error) (string, error) {
	imageID, err := reuseSnapshot(box, ttl)
	if err != nil || box.SnapshotIsFinal() {
		return imageID, err
	}
	if _, err := c.savePaused(ctx, box); err != nil {
		return "", err
	}
	c.logWarning(ctx, box.Name, olderSnapshotWarning(box, box.SandboxID, noLastState))
	return imageID, nil
}

func (c *ModalClient) snapshotV1(ctx context.Context, backend sandboxBackend, cur *types.Box, ttl time.Duration) (string, error) {
	sb, err := backend.GetSandbox(ctx, cur.SandboxID)
	if err != nil {
		if isNotFoundError(err) {
			if cur.SnapshotImageID != "" {
				return c.reuseOlderSnapshot(ctx, cur, ttl, fmt.Errorf("%w: Modal no longer knows the sandbox", errNoExitSnapshot))
			}
			return "", fmt.Errorf("%w: sandbox %s not found and has no snapshot image", types.ErrSandboxStopped, cur.SandboxID)
		}
		return "", fmt.Errorf("load sandbox %s: %w", cur.SandboxID, err)
	}

	exitCode, pollErr := sb.Poll(ctx)
	if pollErr != nil {
		if isNotFoundError(pollErr) {
			if cur.SnapshotImageID != "" {
				return c.reuseOlderSnapshot(ctx, cur, ttl, fmt.Errorf("%w: Modal no longer knows the sandbox", errNoExitSnapshot))
			}
			return "", fmt.Errorf("%w: sandbox %s not found and has no snapshot image", types.ErrSandboxStopped, cur.SandboxID)
		}
		return "", fmt.Errorf("poll sandbox %s: %w", cur.SandboxID, pollErr)
	}

	if exitCode != nil {
		if cur.SnapshotIsFinal() {
			return reuseSnapshot(cur, ttl)
		}
		exitID, exitErr := findExitSnapshot(ctx, sb, exitSnapshotTimeout)
		switch {
		case exitErr == nil:
			if exitID != cur.SnapshotImageID {
				c.setSnapshot(ctx, cur, exitImageInfo(exitID, cur))
				if err := c.persistBox(ctx, cur); err != nil {
					return "", err
				}
				if cur.Name != "" {
					c.recentBoxes.Store(cur.Name, cachedBoxTransition{
						prevSandboxID: cur.SandboxID,
						box:           cloneBox(cur),
					})
				}
			}
			return reuseSnapshot(cur, ttl)
		case ctx.Err() != nil:
			return "", ctx.Err()
		case errors.Is(exitErr, types.ErrExitSnapshotUnknown):
			remedy := ""
			if cur.SnapshotImageID != "" {
				remedy = fmt.Sprintf("; to start from its older snapshot instead, pass --from %s", describeSnapshot(cur))
			}
			return "", fmt.Errorf("sandbox %s of box %q has stopped, and whether Modal saved its last state could not be determined: %w. Try again in a moment%s", cur.SandboxID, cur.Name, exitErr, remedy)
		case cur.SnapshotImageID != "":
			return c.reuseOlderSnapshot(ctx, cur, ttl, exitErr)
		}
		return "", fmt.Errorf("%w: sandbox %s has exited and has no snapshot image: %w", types.ErrSandboxStopped, cur.SandboxID, exitErr)
	}

	requestedAt := time.Now().UTC()
	done := c.markSnapshotting(ctx, boxLockKey(cur))
	imgID, err := sb.SnapshotFilesystem(ctx, ttl)
	done()
	if err != nil {
		return "", fmt.Errorf("snapshot sandbox %s: %w", cur.SandboxID, err)
	}
	imgID = strings.TrimSpace(imgID)
	if imgID == "" {
		return "", fmt.Errorf("snapshot sandbox %s returned empty image ID", cur.SandboxID)
	}

	info := takenImageInfo(imgID, types.ImageKindSaved, cur, requestedAt, ttl)
	return c.saveTaken(ctx, cur, info, ttl)
}

func (c *ModalClient) snapshotPersistent(ctx context.Context, backend sandboxBackend, cur *types.Box, ttl time.Duration) (string, error) {
	sb, err := backend.GetSandbox(ctx, cur.SandboxID)
	if err != nil {
		if isNotFoundError(err) {
			return "", fmt.Errorf("%w: persistent sandbox %s not found", types.ErrSandboxStopped, cur.SandboxID)
		}
		return "", fmt.Errorf("load persistent sandbox %s: %w", cur.SandboxID, err)
	}

	requestedAt := time.Now().UTC()
	done := c.markSnapshotting(ctx, boxLockKey(cur))
	imgID, err := sb.SnapshotFilesystem(ctx, ttl)
	done()
	if err != nil {
		if isSandboxPausedError(err) {
			boxHint := cur.Name
			if boxHint == "" {
				boxHint = cur.SandboxID
			}
			return "", fmt.Errorf("%w: persistent sandbox %s is paused; wake it first (`modalbox wake %s`) before taking a live snapshot", types.ErrSandboxPaused, cur.SandboxID, boxHint)
		}
		if isNotFoundError(err) {
			return "", fmt.Errorf("%w: persistent sandbox %s", types.ErrSandboxStopped, cur.SandboxID)
		}
		return "", fmt.Errorf("snapshot persistent sandbox %s: %w", cur.SandboxID, err)
	}
	imgID = strings.TrimSpace(imgID)
	if imgID == "" {
		return "", fmt.Errorf("snapshot persistent sandbox %s returned empty image ID", cur.SandboxID)
	}

	info := takenImageInfo(imgID, types.ImageKindSaved, cur, requestedAt, ttl)
	return c.saveTaken(ctx, cur, info, ttl)
}

// saveTaken records an image just taken of the running box, even if ctx was
// cancelled, and returns its ID. The box adopts an image without an expiry.
func (c *ModalClient) saveTaken(ctx context.Context, box *types.Box, info *types.ImageInfo, ttl time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.SandboxCleanupTimeout)
	defer cancel()
	if ttl != modal.NoExpiryTTL {
		c.recordImage(ctx, info)
		return info.ImageID, nil
	}
	c.setSnapshot(ctx, box, info)
	if err := c.persistBox(ctx, box); err != nil {
		return "", fmt.Errorf("snapshot %s of box %q was taken, but could not be saved: %w; `modalbox up <new-box> --from %s` starts a box from it", info.ImageID, box.Name, err, info.ImageID)
	}
	c.rememberBox(box)
	return info.ImageID, nil
}

// Terminate stops and permanently terminates the box's sandbox: the one box
// names, or a later one if the box was woken since box was read. A different box
// that has the same name by now is not touched.
func (c *ModalClient) Terminate(ctx context.Context, box *types.Box) error {
	return c.TerminateThen(ctx, box, func(_ *types.Box, err error) error { return err })
}

// TerminateThen implements types.BoxRemover.
func (c *ModalClient) TerminateThen(ctx context.Context, box *types.Box, then func(latest *types.Box, err error) error) error {
	if box == nil {
		return then(box, fmt.Errorf("%w: box is nil", types.ErrInvalidConfig))
	}
	if box.SandboxID == "" && box.Name == "" {
		return then(box, nil)
	}

	key := boxLockKey(box)
	if _, err := c.refreshLatestBox(ctx, box); errors.Is(err, errNameReused) && box.SandboxID != "" {
		key = box.SandboxID // the name's lock belongs to the other box
	}
	unlock, err := c.lockBox(ctx, key)
	if err != nil {
		return then(box, err)
	}
	defer unlock()

	cur, err := c.refreshLatestBox(ctx, box)
	switch {
	case err != nil:
		// The name belongs to another box, whose sandbox must be left alone, or
		// box has no record, or that could not be read.
		cur = cloneBox(box)
	case cur.Name != "":
		c.recentBoxes.Delete(cur.Name)
	}
	return then(cur, c.terminateSandboxOf(ctx, cur))
}

func (c *ModalClient) terminateSandboxOf(ctx context.Context, cur *types.Box) error {
	if cur.SandboxID == "" {
		return nil
	}

	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return fmt.Errorf("load sandbox %s: %w", cur.SandboxID, err)
	}

	stop := timing.Start(ctx, "terminate.get_sandbox")
	sb, err := backend.GetSandbox(ctx, cur.SandboxID)
	stop()
	if err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("load sandbox %s: %w", cur.SandboxID, err)
	}

	stop = timing.Start(ctx, "terminate.rpc")
	_, err = sb.Terminate(ctx, true)
	stop()
	if err != nil && !isNotFoundError(err) {
		return fmt.Errorf("terminate sandbox %s: %w", cur.SandboxID, err)
	}
	return nil
}

// ExecStream executes cmd inside the box's sandbox and returns binary-safe
// stdin/stdout/stderr pipes and completion wait hooks.
func (c *ModalClient) ExecStream(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
	if box == nil || box.SandboxID == "" {
		return nil, fmt.Errorf("%w: box and sandbox_id are required", types.ErrInvalidConfig)
	}
	if len(cmd) == 0 {
		return nil, fmt.Errorf("%w: command must not be empty", types.ErrInvalidConfig)
	}

	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil, err
	}

	sb, err := backend.GetSandbox(ctx, box.SandboxID)
	if err != nil {
		return nil, fmt.Errorf("load sandbox %s: %w", box.SandboxID, err)
	}

	params := &modal.SandboxExecParams{
		Stdout: modal.Pipe,
		Stderr: modal.Pipe,
	}
	if opts != nil {
		params.Workdir = opts.Workdir
		params.Env = opts.Env
		params.Timeout = opts.Timeout
		params.PTY = opts.PTY
	}

	return sb.Exec(ctx, cmd, params)
}

// RefreshStatus queries Modal to determine whether the box is running, paused, or stopped.
// When a snapshot-backed box turns out to have exited by itself, its exit
// snapshot is recorded in the store as the box's snapshot; box itself is not
// modified. If Modal cannot be reached, it fails within seconds with
// types.ErrModalUnreachable, and another box would fail as well.
func (c *ModalClient) RefreshStatus(ctx context.Context, box *types.Box) (types.BoxStatus, error) {
	if box == nil {
		return "", fmt.Errorf("%w: box is nil", types.ErrInvalidConfig)
	}
	if box.SandboxID == "" {
		if !box.IsPersistent() && box.SnapshotImageID != "" {
			return types.StatusPaused, nil
		}
		return types.StatusStopped, nil
	}

	backend, err := c.connectBackend(ctx, brief)
	if err != nil {
		return "", err
	}

	sb, err := backend.GetSandbox(ctx, box.SandboxID)
	if err != nil {
		if isNotFoundError(err) {
			if !box.IsPersistent() && box.SnapshotImageID != "" {
				return types.StatusPaused, nil
			}
			return types.StatusStopped, nil
		}
		return "", fmt.Errorf("load sandbox %s: %w", box.SandboxID, err)
	}

	exitCode, err := sb.Poll(ctx)
	if err != nil {
		if isNotFoundError(err) {
			if !box.IsPersistent() && box.SnapshotImageID != "" {
				return types.StatusPaused, nil
			}
			return types.StatusStopped, nil
		}
		return "", fmt.Errorf("poll sandbox %s: %w", box.SandboxID, err)
	}
	if exitCode != nil {
		if !box.IsPersistent() {
			err := c.adoptExitSnapshot(ctx, sb, box)
			// While an exit snapshot may exist, the box is not lost.
			if err == nil || box.SnapshotImageID != "" || errors.Is(err, types.ErrExitSnapshotUnknown) {
				return types.StatusPaused, nil
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
		}
		return types.StatusStopped, nil
	}

	if box.IsPersistent() {
		readyErr := sb.WaitUntilReady(ctx, readyStatusCheckTimeout)
		if readyErr == nil {
			return types.StatusRunning, nil
		}
		if isSandboxPausedError(readyErr) {
			return types.StatusPaused, nil
		}
		if isNotFoundError(readyErr) {
			return types.StatusStopped, nil
		}
		return "", fmt.Errorf("check readiness for sandbox %s: %w", box.SandboxID, readyErr)
	}

	return types.StatusRunning, nil
}

// refreshLatestBox returns the latest known state of box, which another request
// or process may have woken, paused or snapshotted since box was read. It fails
// with errNameReused if the name now belongs to a different box: acting on that
// one would hit the wrong sandbox, and saving box would overwrite its record. It
// also fails if the box was removed or its record cannot be read, because box
// itself may be out of date.
func (c *ModalClient) refreshLatestBox(ctx context.Context, box *types.Box) (*types.Box, error) {
	if c.store != nil && box.Name != "" {
		stored, err := c.storedBox(ctx, box)
		if err != nil {
			if errors.Is(err, types.ErrBoxNotFound) {
				c.recentBoxes.Delete(box.Name)
			}
			return nil, err
		}
		return stored, nil
	}
	cur := cloneBox(box)
	if cur.Name != "" {
		if v, ok := c.recentBoxes.Load(cur.Name); ok {
			tr := v.(cachedBoxTransition)
			if tr.box != nil && (tr.prevSandboxID == cur.SandboxID || tr.box.SandboxID == cur.SandboxID) {
				return cloneBox(tr.box), nil
			}
		}
	}
	return cur, nil
}

// storedBox returns box as it is on record, nil if this client keeps no records,
// or an error, which is errNameReused if the record is another box's.
func (c *ModalClient) storedBox(ctx context.Context, box *types.Box) (*types.Box, error) {
	if c.store == nil || box.Name == "" {
		return nil, nil
	}
	stored, err := c.store.GetBox(ctx, box.Name)
	if err != nil {
		return nil, fmt.Errorf("look up box %q: %w", box.Name, err)
	}
	if !stored.SameBox(box) {
		return nil, fmt.Errorf("%w: %q now belongs to sandbox %s, not %s; nothing was done", errNameReused, box.Name, stored.SandboxID, box.SandboxID)
	}
	return cloneBox(stored), nil
}

// maxSaveTries bounds the attempts of saveBox.
const maxSaveTries = 5

// saveBox writes box to the store. The caller holds the lock of the box and read
// it, with sandbox ID from, after it got the lock.
//
// Its result is therefore newer than anything saved since without the lock, by
// an older modalbox or a caller of Store.UpdateBox, and replaces that. If the
// record has another sandbox than from, the lock did not work (see
// resolveLockDir). saveBox then fails with types.ErrBoxConflict instead of
// dropping what may be the only trace of that sandbox.
func (c *ModalClient) saveBox(ctx context.Context, box *types.Box, from string) error {
	if c.store == nil || box == nil || box.Name == "" {
		return nil
	}
	for try := 1; ; try++ {
		err := c.store.UpdateBox(ctx, box)
		if errors.Is(err, types.ErrBoxNotFound) {
			c.recentBoxes.Delete(box.Name)
		}
		if !errors.Is(err, types.ErrBoxConflict) || try == maxSaveTries {
			return err
		}
		stored, getErr := c.store.GetBox(ctx, box.Name)
		if getErr != nil {
			return fmt.Errorf("%w; reading it again failed: %w", err, getErr)
		}
		if stored.SandboxID != from {
			return err
		}
		box.Revision = stored.Revision
	}
}

// saveRunning is saveBox for a box whose sandbox was found running.
func (c *ModalClient) saveRunning(ctx context.Context, box *types.Box) error {
	return c.saveBox(ctx, box, box.SandboxID)
}

// foundRunningError explains err from saveRunning for a sandbox that was not
// created just now. If the box was removed without its sandbox, nobody else
// knows that it runs.
func foundRunningError(box *types.Box, err error) error {
	if !errors.Is(err, types.ErrBoxNotFound) {
		return fmt.Errorf("box %q runs in sandbox %s, but that could not be saved: %w", box.Name, box.SandboxID, err)
	}
	return fmt.Errorf("%w: box %q was removed while it was being woken, but its sandbox %s runs; stop it in the Modal dashboard: %w", types.ErrSandboxLeftRunning, box.Name, box.SandboxID, err)
}

// persistBox is saveBox for a box that kept its sandbox and may have been removed
// meanwhile.
func (c *ModalClient) persistBox(ctx context.Context, box *types.Box) error {
	err := c.saveBox(ctx, box, box.SandboxID)
	if errors.Is(err, types.ErrBoxNotFound) {
		return nil
	}
	return err
}

// fetchTunnelURLs returns the tunnel URLs of ports, without asking Modal when
// there are none. primaryPort is 0 except for boxes from modalbox versions that
// ran an auth proxy on port 3773; its tunnel must exist.
func fetchTunnelURLs(ctx context.Context, sb sandboxHandle, ports []int, primaryPort int) (map[int]string, error) {
	if len(ports) == 0 {
		return nil, nil
	}

	tunnels, err := sb.Tunnels(ctx, tunnelsFetchTimeout)
	if err != nil {
		return nil, err
	}

	out := make(map[int]string, len(ports))
	if primaryPort > 0 {
		primaryURL := strings.TrimSpace(tunnels[primaryPort])
		if primaryURL == "" {
			return nil, fmt.Errorf("no tunnel found for encrypted port %d", primaryPort)
		}
		out[primaryPort] = primaryURL
	}
	for _, p := range ports {
		if p < 1 || p > 65535 || p == primaryPort {
			continue
		}
		if u := strings.TrimSpace(tunnels[p]); u != "" {
			out[p] = u
		}
	}
	if primaryPort <= 0 && len(out) == 0 {
		return nil, fmt.Errorf("no tunnels found for requested ports %v", ports)
	}
	return out, nil
}

func needsTunnelRefresh(box *types.Box) bool {
	if box == nil {
		return false
	}
	ports := box.AllPorts()
	if len(ports) == 0 {
		return false
	}
	if box.EncryptedPort > 0 && strings.TrimSpace(box.TunnelURL) == "" {
		return true
	}
	if len(box.TunnelURLs) < len(ports) {
		return true
	}
	for _, p := range ports {
		if strings.TrimSpace(box.TunnelURLs[p]) == "" {
			return true
		}
	}
	return false
}

// buildImageSpec picks the sandbox image for opts: a recipe build
// (opts.ImageBuild) when set, else opts.Image as a Modal image ID or registry
// tag, else the default modalbox image built on ubuntu:24.04.
func buildImageSpec(opts types.CreateOpts) imageSpec {
	if opts.ImageBuild.IsSet() {
		base, cmds := strings.TrimSpace(opts.ImageBuild.Base), opts.ImageBuild.Commands
		if base == "" {
			base = defaultBaseRegistryImage
		}
		return imageSpec{
			RegistryTag: base,
			Layers:      RecipeImageLayers(opts.InitScript, cmds),
		}
	}
	initScript, dockerLazyScript := opts.InitScript, opts.DockerLazyScript
	trimmed := strings.TrimSpace(opts.Image)
	switch {
	case strings.HasPrefix(trimmed, "im-"):
		return imageSpec{ImageID: trimmed}
	case trimmed != "":
		return imageSpec{RegistryTag: trimmed}
	default:
		return imageSpec{
			RegistryTag: defaultBaseRegistryImage,
			Layers:      DefaultImageLayers(opts.Profile, opts.Runtime, initScript, dockerLazyScript),
		}
	}
}

// noServices is a MODALBOX_SERVICES value that enables nothing. An empty value
// means the same to image/init.sh, but the init script is part of the image, and
// the one in boxes and snapshots made by older versions ignores an empty value.
const noServices = ","

// buildBootstrapEnv renders the environment modalbox-init reads. Without services
// MODALBOX_SERVICES is left out, which keeps what the filesystem has on record.
func buildBootstrapEnv(sshPubKey, authToken string, services []string, port int, rt types.Runtime, envVars map[string]string) map[string]string {
	env := map[string]string{
		"MODALBOX_AUTH_TOKEN": authToken,
		"MODALBOX_RUNTIME":    string(rt),
	}
	if port > 0 {
		env["MODALBOX_PORT"] = strconv.Itoa(port)
	}
	if len(services) > 0 {
		env["MODALBOX_SERVICES"] = strings.Join(services, ",")
	}
	if strings.TrimSpace(sshPubKey) != "" {
		env["MODALBOX_SSH_PUBKEY"] = strings.TrimSpace(sshPubKey)
	}
	if script := EncodeUserEnvScript(envVars); script != "" {
		env["MODALBOX_USER_ENV_B64"] = base64.StdEncoding.EncodeToString([]byte(script))
	}
	return env
}

func modalRuntimeFromType(rt types.Runtime) modal.SandboxRuntime {
	if rt == types.RuntimeVM {
		return modal.SandboxRuntimeVM
	}
	return modal.SandboxRuntimeGVisor
}

func cloneBox(b *types.Box) *types.Box {
	if b == nil {
		return nil
	}
	cp := *b
	if b.Services != nil {
		cp.Services = append([]string(nil), b.Services...)
	}
	if b.Secrets != nil {
		cp.Secrets = append([]string(nil), b.Secrets...)
	}
	if b.ExtraPorts != nil {
		cp.ExtraPorts = append([]int(nil), b.ExtraPorts...)
	}
	if b.Volumes != nil {
		cp.Volumes = append([]types.VolumeMount(nil), b.Volumes...)
	}
	if b.TunnelURLs != nil {
		cp.TunnelURLs = make(map[int]string, len(b.TunnelURLs))
		for k, v := range b.TunnelURLs {
			cp.TunnelURLs[k] = v
		}
	}
	cp.Tags = cloneStringMap(b.Tags)
	if b.SnapshotInfo != nil {
		info := *b.SnapshotInfo
		cp.SnapshotInfo = &info
	}
	return &cp
}

func isSandboxPausedError(err error) bool {
	if err == nil {
		return false
	}
	var val modal.SandboxPaused
	if errors.As(err, &val) {
		return true
	}
	var ptr *modal.SandboxPaused
	return errors.As(err, &ptr)
}

// isNotFoundError reports whether the sandbox, image or other object is gone.
// The SDK says so of a terminated persistent sandbox with an error of its own.
func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var val modal.NotFoundError
	var terminated modal.SandboxTerminatedError
	if errors.As(err, &val) || errors.As(err, &terminated) {
		return true
	}
	var ptr *modal.NotFoundError
	return errors.As(err, &ptr)
}

func isInvalidError(err error) bool {
	if err == nil {
		return false
	}
	var val modal.InvalidError
	if errors.As(err, &val) {
		return true
	}
	var ptr *modal.InvalidError
	return errors.As(err, &ptr)
}

func isPermissionDeniedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "permissiondenied") || strings.Contains(msg, "permission denied")
}

func isPersistentVolumesUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	return isInvalidError(err) || isPermissionDeniedError(err)
}

func shouldFallbackToV1(err error, hasVolumes bool) bool {
	if err == nil {
		return false
	}
	var bootErr *bootstrapError
	if errors.As(err, &bootErr) {
		return false
	}
	if isPersistentSandboxUnsupportedError(err) {
		return true
	}
	return hasVolumes && isPersistentVolumesUnsupportedError(err)
}

func isPersistentSandboxUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "persistent sandbox") &&
		(strings.Contains(msg, "not available") ||
			strings.Contains(msg, "not enabled") ||
			strings.Contains(msg, "not supported") ||
			strings.Contains(msg, "permissiondenied") ||
			strings.Contains(msg, "permission denied") ||
			strings.Contains(msg, "unimplemented")) {
		return true
	}
	return false
}

var tagsWordRegexp = regexp.MustCompile(`\btags?\b`)

// isTagsRejectedError reports whether Modal refused a create because of its
// tags (for example a tag name or value it does not accept).
func isTagsRejectedError(err error) bool {
	if err == nil || !isInvalidError(err) {
		return false
	}
	return tagsWordRegexp.MatchString(strings.ToLower(err.Error()))
}

func isExperimentalOptionsInvalidError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	isPermissionDenied := isPermissionDeniedError(err)
	if !isInvalidError(err) && !isPermissionDenied {
		return false
	}
	return strings.Contains(msg, "experimental") ||
		strings.Contains(msg, "option") ||
		strings.Contains(msg, "resume_on_connect") ||
		strings.Contains(msg, "persistent_sandbox_session") ||
		strings.Contains(msg, "enable_exit_snapshot") ||
		strings.Contains(msg, "exit_snapshot") ||
		(isPermissionDenied && strings.Contains(msg, "snapshot"))
}
