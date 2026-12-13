package types

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// ProfileName identifies a supported modalbox machine profile.
type ProfileName string

const (
	ProfileDev  ProfileName = "dev"
	ProfileLite ProfileName = "lite"
	ProfileGPU  ProfileName = "gpu"
)

// Runtime identifies the Modal sandbox runtime.
type Runtime string

const (
	RuntimeVM     Runtime = "vm"
	RuntimeGVisor Runtime = "gvisor"
)

// BoxStatus represents the lifecycle state of a box.
type BoxStatus string

const (
	StatusRunning BoxStatus = "running"
	StatusPaused  BoxStatus = "paused"
	StatusStopped BoxStatus = "stopped"
)

// EventType represents an auditable lifecycle event for a box.
type EventType string

const (
	EventCreated EventType = "created"
	EventWoken   EventType = "woken"
	EventPaused  EventType = "paused"
	EventError   EventType = "error"
	EventRemoved EventType = "removed"
)

// Defaults and guardrails.
const (
	DefaultEncryptedPort = 3773
	DefaultSessionSecs   = 86400 // 24 hours
	DefaultDevIdleSecs   = 1800  // 30 minutes
	DefaultLiteIdleSecs  = 1800  // 30 minutes
	DefaultGPUIdleSecs   = 600   // 10 minutes
	MinGPUIdleSecs       = 300   // 5 minutes
	MaxGPUIdleSecs       = 600   // 10 minutes
	DefaultProxyAddr     = "127.0.0.1:4321"
	DefaultAppName       = "modalbox"
	DefaultSSHUser       = "dev"
	SSHHostPrefix        = "modalbox-"
)

// SupportedGPUs lists GPU families allowed for the gpu profile.
// Multi-GPU counts (e.g. "A100:2") and memory variants (e.g. "A100-80GB")
// are validated by matching their base family prefix.
var SupportedGPUs = []string{
	"T4",
	"L4",
	"A10G",
	"A100",
	"H100",
	"H200",
	"B200",
}

// Sentinel errors shared across packages.
var (
	ErrBoxNotFound    = errors.New("box not found")
	ErrBoxExists      = errors.New("box already exists")
	ErrInvalidProfile = errors.New("invalid profile")
	ErrInvalidConfig  = errors.New("invalid configuration")
	ErrAuthRequired   = errors.New("modal credentials not found")
	ErrSandboxPaused  = errors.New("sandbox is paused")
	ErrSandboxStopped = errors.New("sandbox is stopped")
)

// ExitError reports a non-zero exit code from a remote command execution.
type ExitError struct {
	Code int
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("remote process exited with code %d", e.Code)
}

// Profile defines defaults and constraints for a machine profile.
type Profile struct {
	Name          ProfileName `json:"name"`
	Runtime       Runtime     `json:"runtime"`
	DefaultIdle   int         `json:"default_idle_secs"`
	MinIdle       int         `json:"min_idle_secs,omitempty"`
	MaxIdle       int         `json:"max_idle_secs,omitempty"`
	RequiresGPU   bool        `json:"requires_gpu"`
	Persistent    bool        `json:"persistent"`
	CPUFloor      float64     `json:"cpu_floor,omitempty"`
	MemoryFloorMB int         `json:"memory_floor_mb,omitempty"`
	Description   string      `json:"description"`
}

// Box is the persisted state of a modalbox devbox stored in SQLite.
type Box struct {
	Name            string      `json:"name"`
	SandboxID       string      `json:"sandbox_id"`
	Profile         ProfileName `json:"profile"`
	Runtime         Runtime     `json:"runtime"`
	GPU             string      `json:"gpu"`
	IdleSecs        int         `json:"idle_secs"`
	SessionSecs     int         `json:"session_secs"`
	EncryptedPort   int         `json:"encrypted_port"`
	TunnelURL       string      `json:"tunnel_url"`
	AuthToken       string      `json:"auth_token"`
	Services        []string    `json:"services"`
	Secrets         []string    `json:"secrets,omitempty"`
	Status          BoxStatus   `json:"status"`
	SnapshotImageID string      `json:"snapshot_image_id,omitempty"`
	CreatedAt       time.Time   `json:"created_at"`
	LastActiveAt    time.Time   `json:"last_active_at"`
}

// SSHHost returns the OpenSSH host alias for this box (e.g. "modalbox-api").
func (b *Box) SSHHost() string {
	return SSHHostPrefix + b.Name
}

// IsPersistent reports whether this box is backed by a Modal Persistent Sandbox (sx-*).
func (b *Box) IsPersistent() bool {
	return strings.HasPrefix(b.SandboxID, "sx-")
}

// HasService reports whether the named optional service (e.g. "t3") is enabled.
func (b *Box) HasService(svc string) bool {
	for _, s := range b.Services {
		if strings.EqualFold(s, svc) {
			return true
		}
	}
	return false
}

// Event represents an entry in the SQLite events audit log.
type Event struct {
	ID        int64     `json:"id"`
	BoxName   string    `json:"box_name"`
	Event     EventType `json:"event"`
	Detail    string    `json:"detail"`
	CreatedAt time.Time `json:"created_at"`
}

// CreateOpts configures creation of a new modalbox sandbox.
type CreateOpts struct {
	Name             string      `json:"name"`
	Profile          ProfileName `json:"profile"`
	Runtime          Runtime     `json:"runtime,omitempty"`
	GPU              string      `json:"gpu,omitempty"`
	IdleSecs         int         `json:"idle_secs,omitempty"`
	SessionSecs      int         `json:"session_secs,omitempty"`
	EncryptedPort    int         `json:"encrypted_port,omitempty"`
	Services         []string    `json:"services,omitempty"`
	Secrets          []string    `json:"secrets,omitempty"`
	SSHPubKey        string      `json:"ssh_pub_key,omitempty"`
	AuthToken        string      `json:"auth_token,omitempty"`
	Image            string      `json:"image,omitempty"`
	AppName          string      `json:"app_name,omitempty"`
	InitScript       string      `json:"-"`
	DockerLazyScript string      `json:"-"`
}

// ExecOpts configures a remote command execution inside a sandbox.
type ExecOpts struct {
	Workdir string
	Env     map[string]string
	Timeout time.Duration
	PTY     bool
}

// ExecPipes exposes binary-safe stdio streams and completion waiting for an
// executed command inside a sandbox.
type ExecPipes struct {
	Stdin           io.WriteCloser
	Stdout          io.ReadCloser
	Stderr          io.ReadCloser
	WaitFunc        func() error
	WaitContextFunc func(ctx context.Context) (int, error)
}

// Wait blocks until the remote process exits and returns an error if it failed
// or exited with a non-zero status code.
func (p *ExecPipes) Wait() error {
	if p == nil {
		return nil
	}
	if p.WaitFunc != nil {
		return p.WaitFunc()
	}
	if p.WaitContextFunc != nil {
		code, err := p.WaitContextFunc(context.Background())
		if err != nil {
			return err
		}
		if code != 0 {
			return &ExitError{Code: code}
		}
	}
	return nil
}

// WaitContext blocks until the remote process exits or ctx is cancelled,
// returning the exit code and any transport error.
func (p *ExecPipes) WaitContext(ctx context.Context) (int, error) {
	if p == nil {
		return 0, nil
	}
	if p.WaitContextFunc != nil {
		return p.WaitContextFunc(ctx)
	}
	if p.WaitFunc != nil {
		if err := p.WaitFunc(); err != nil {
			var ee *ExitError
			if errors.As(err, &ee) {
				return ee.Code, nil
			}
			return -1, err
		}
	}
	return 0, nil
}

// Store defines local SQLite persistence for boxes and lifecycle events.
type Store interface {
	CreateBox(ctx context.Context, box *Box) error
	GetBox(ctx context.Context, name string) (*Box, error)
	ListBoxes(ctx context.Context) ([]*Box, error)
	UpdateBox(ctx context.Context, box *Box) error
	UpdateBoxStatus(ctx context.Context, name string, status BoxStatus, lastActive time.Time) error
	DeleteBox(ctx context.Context, name string) error
	LogEvent(ctx context.Context, boxName string, event EventType, detail string) error
	ListEvents(ctx context.Context, boxName string, limit int) ([]*Event, error)
	Close() error
}

// LifecycleClient encapsulates all Modal Sandbox API operations behind a clean
// domain interface. Implementations must serialize per-box wake/pause calls
// with an in-process mutex so concurrent SSH/HTTP requests do not duplicate
// resumes or snapshot-recreates.
//
// For profiles that support Modal Persistent Sandboxes (dev, lite), Pause and
// EnsureRunning use native ExperimentalPause / ExperimentalResume while keeping
// the same sx-* SandboxID and TunnelURL. For profiles where the Modal Go SDK
// does not yet support persistent sandboxes (gpu), implementations transparently
// fall back to SnapshotFilesystem + recreate from SnapshotImageID behind this
// same interface.
type LifecycleClient interface {
	Create(ctx context.Context, opts CreateOpts) (*Box, error)
	EnsureRunning(ctx context.Context, box *Box) (*Box, error)
	Pause(ctx context.Context, box *Box) (*Box, error)
	Terminate(ctx context.Context, box *Box) error
	ExecStream(ctx context.Context, box *Box, cmd []string, opts *ExecOpts) (*ExecPipes, error)
	RefreshStatus(ctx context.Context, box *Box) (BoxStatus, error)
	TunnelURL(ctx context.Context, box *Box) (string, error)
	CheckAuth(ctx context.Context) error
}

// HubClient delegates box lookup and lifecycle operations from a secondary Mac
// to an always-on modalbox serve hub over Tailscale or HTTP.
type HubClient interface {
	Health(ctx context.Context) error
	ListBoxes(ctx context.Context) ([]*Box, error)
	GetBox(ctx context.Context, name string) (*Box, error)
	WakeBox(ctx context.Context, name string) (*Box, error)
	PauseBox(ctx context.Context, name string) (*Box, error)
}

// HealthResponse is the JSON payload returned by GET /api/v1/health.
type HealthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
}

// APIError is the standard JSON error payload returned by the hub API.
type APIError struct {
	Error string `json:"error"`
}

var boxNameRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// NormalizeBoxName converts an SSH host or raw name (e.g. "modalbox-api", "api")
// into the canonical lowercase box name ("api").
func NormalizeBoxName(host string) string {
	name := strings.TrimSpace(strings.ToLower(host))
	name = strings.TrimPrefix(name, SSHHostPrefix)
	return name
}

// ValidateBoxName verifies that name is safe for DNS labels, SSH host aliases,
// and SQLite keys.
func ValidateBoxName(name string) error {
	if !boxNameRegexp.MatchString(name) {
		return fmt.Errorf("%w: box name %q must match ^[a-z0-9][a-z0-9-]{0,62}$", ErrInvalidConfig, name)
	}
	if strings.HasSuffix(name, "-") {
		return fmt.Errorf("%w: box name %q must not end with '-'", ErrInvalidConfig, name)
	}
	return nil
}
