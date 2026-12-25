package types

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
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
	EventCreated  EventType = "created"
	EventWoken    EventType = "woken"
	EventPaused   EventType = "paused"
	EventSnapshot EventType = "snapshot"
	EventError    EventType = "error"
	EventWarning  EventType = "warning"
	EventRemoved  EventType = "removed"
)

// Defaults and guardrails.
const (
	DefaultSessionSecs  = 86400 // 24 hours
	DefaultDevIdleSecs  = 1800  // 30 minutes
	DefaultLiteIdleSecs = 1800  // 30 minutes
	DefaultGPUIdleSecs  = 600   // 10 minutes
	MinGPUIdleSecs      = 300   // 5 minutes
	MaxGPUIdleSecs      = 600   // 10 minutes
	DefaultProxyAddr    = "127.0.0.1:4321"
	DefaultAppName      = "modalbox"
	DefaultSSHUser      = "dev"
	SSHHostPrefix       = "modalbox-"
)

// CPU and memory each profile reserves. Boxes may burst above these floors.
const (
	DevCPUFloor      = 0.5 // physical cores
	DevMemoryFloorMB = 512 // MiB

	LiteCPUFloor      = 0.25
	LiteMemoryFloorMB = 256
)

// ProfileFloor returns the CPU cores and memory (MiB) that modalbox requests
// from Modal for profile. The gpu profile requests neither, leaving Modal's
// own defaults in place. Unknown profiles are treated as dev, the default.
func ProfileFloor(profile ProfileName) (cpuCores float64, memoryMiB int) {
	switch profile {
	case ProfileGPU:
		return 0, 0
	case ProfileLite:
		return LiteCPUFloor, LiteMemoryFloorMB
	default:
		return DevCPUFloor, DevMemoryFloorMB
	}
}

// Sentinel errors shared across packages.
var (
	ErrBoxNotFound      = errors.New("box not found")
	ErrBoxExists        = errors.New("box already exists")
	ErrBoxConflict      = errors.New("box was modified concurrently")
	ErrSnapshotNotFound = errors.New("snapshot not found")
	ErrSnapshotExists   = errors.New("snapshot already exists")
	ErrSnapshotExpired  = errors.New("snapshot expired or was deleted")
	ErrInvalidProfile   = errors.New("invalid profile")
	ErrInvalidConfig    = errors.New("invalid configuration")
	ErrAuthRequired     = errors.New("modal credentials not found")
	ErrSandboxPaused    = errors.New("sandbox is paused")
	ErrSandboxStopped   = errors.New("sandbox is stopped")
	ErrModalUnreachable = errors.New("could not connect to Modal")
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

// VolumeMount binds a named Modal Volume to an absolute container path.
type VolumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mount_path"`
}

// Snapshot represents a saved reusable Modal filesystem snapshot image.
type Snapshot struct {
	ID        string    `json:"id"`
	ImageID   string    `json:"image_id"`
	BoxName   string    `json:"box_name"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// ImageInfo is what is known about the image's lifetime, nil when nothing
	// is recorded. Stores fill it on read; it is ignored on write.
	ImageInfo *ImageInfo `json:"image_info,omitempty"`
}

// Box is the persisted state of a modalbox devbox stored in SQLite.
type Box struct {
	Name            string         `json:"name"`
	SandboxID       string         `json:"sandbox_id"`
	Profile         ProfileName    `json:"profile"`
	Runtime         Runtime        `json:"runtime"`
	GPU             string         `json:"gpu"`
	IdleSecs        int            `json:"idle_secs"`
	SessionSecs     int            `json:"session_secs"`
	EncryptedPort   int            `json:"encrypted_port"`
	ExtraPorts      []int          `json:"extra_ports,omitempty"`
	TunnelURL       string         `json:"tunnel_url"`
	TunnelURLs      map[int]string `json:"tunnel_urls,omitempty"`
	AuthToken       string         `json:"-"`
	Services        []string       `json:"services"`
	Secrets         []string       `json:"secrets,omitempty"`
	Volumes         []VolumeMount  `json:"volumes,omitempty"`
	RepoURL         string         `json:"repo_url,omitempty"`
	Status          BoxStatus      `json:"status"`
	SnapshotImageID string         `json:"snapshot_image_id,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
	LastActiveAt    time.Time      `json:"last_active_at"`
	// GPUGranted is the GPU type the current sandbox actually received, as
	// read from nvidia-smi inside it (e.g. "A10G" or "A100-80GB:2"). It is
	// only probed when GPU holds a preference list, and is empty when the
	// type is unknown. It can be better than what was asked for and is not
	// what Modal bills; see BilledGPU.
	GPUGranted string `json:"gpu_granted,omitempty"`
	// Tags are the caller-supplied Modal sandbox tags. modalbox adds its own
	// marker tags (see core.SystemTagKeys) on top of these at create time and
	// again whenever a snapshot-backed box is recreated on wake.
	Tags map[string]string `json:"tags,omitempty"`
	// SnapshotInfo is what is known about SnapshotImageID, nil when nothing is
	// recorded (for example for boxes paused by an older modalbox). Stores fill
	// it on read; it is ignored on write.
	SnapshotInfo *ImageInfo `json:"snapshot_info,omitempty"`
	// SourceImageID is the Modal image (im-...) the box's sandbox was started
	// from, when it was started from one: `--from`, `fork`, or a wake from a
	// pause snapshot. Empty when unknown, including for older boxes.
	SourceImageID string `json:"source_image_id,omitempty"`
	// TagsRejected is set when Modal refused the tags of the current sandbox,
	// so that it runs without any, including modalbox's own. Persistent (sx-)
	// sandboxes never carry tags and do not set it.
	TagsRejected bool `json:"tags_rejected,omitempty"`
	// ExitSnapshotRejected is set when Modal refused enable_exit_snapshot for
	// the current sandbox: nothing saves its files if it stops by itself.
	ExitSnapshotRejected bool `json:"exit_snapshot_rejected,omitempty"`
	// Warning is something the user should know about the wake or pause that
	// returned this box. It is not stored.
	Warning string `json:"warning,omitempty"`
	// Revision counts the calls of Store.UpdateBox for this box. UpdateBox only
	// replaces the revision it was read at.
	Revision int64 `json:"-"`
}

// GPUPreferences returns the box's GPU request as an ordered preference list
// (a single-element list for a single type, nil when the box has no GPU).
func (b *Box) GPUPreferences() []string {
	if b == nil {
		return nil
	}
	return SplitGPUList(b.GPU)
}

// SplitGPUList splits a comma-separated GPU preference list ("L4,A10G") into
// its trimmed, non-empty entries without validating them.
func SplitGPUList(spec string) []string {
	var out []string
	for _, part := range strings.Split(spec, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// AllPorts returns the box's primary encrypted port (when configured) followed
// by any deduplicated, ascending extra encrypted ports.
func (b *Box) AllPorts() []int {
	if b == nil {
		return nil
	}
	return collectPorts(b.EncryptedPort, b.ExtraPorts)
}

// HasPort reports whether port is configured as an encrypted port on this box.
func (b *Box) HasPort(port int) bool {
	if b == nil || port <= 0 {
		return false
	}
	for _, p := range b.AllPorts() {
		if p == port {
			return true
		}
	}
	return false
}

// TunnelURLForPort returns the Modal tunnel URL for the given port. When port
// is > 0, it checks TunnelURLs[port] and falls back to TunnelURL only if port
// matches a configured EncryptedPort. When port <= 0, it checks the configured
// EncryptedPort entry (if any) and falls back to TunnelURL.
func (b *Box) TunnelURLForPort(port int) string {
	if b == nil {
		return ""
	}
	if port > 0 {
		if b.TunnelURLs != nil {
			if u := strings.TrimSpace(b.TunnelURLs[port]); u != "" {
				return u
			}
		}
		if b.EncryptedPort > 0 && port == b.EncryptedPort {
			return strings.TrimSpace(b.TunnelURL)
		}
		return ""
	}
	if b.EncryptedPort > 0 && b.TunnelURLs != nil {
		if u := strings.TrimSpace(b.TunnelURLs[b.EncryptedPort]); u != "" {
			return u
		}
	}
	return strings.TrimSpace(b.TunnelURL)
}

// SSHHost returns the OpenSSH host alias for this box (e.g. "modalbox-api").
func (b *Box) SSHHost() string {
	return SSHHostPrefix + b.Name
}

// IsPersistent reports whether this box is backed by a Modal Persistent Sandbox (sx-*).
func (b *Box) IsPersistent() bool {
	return IsPersistentSandboxID(b.SandboxID)
}

// IsPersistentSandboxID reports whether id names a Modal Persistent Sandbox.
func IsPersistentSandboxID(id string) bool { return strings.HasPrefix(id, "sx-") }

// SameBox reports whether b and other describe one box, possibly at different
// times. A name is not enough: it can be taken by another process, or removed
// and used again. Waking a snapshot-backed box gives it a new sandbox but keeps
// its auth token, which is random per create.
func (b *Box) SameBox(other *Box) bool {
	switch {
	case b == nil || other == nil || b.Name != other.Name:
		return false
	case b.SandboxID != "" && b.SandboxID == other.SandboxID:
		return true
	case b.AuthToken != "" && other.AuthToken != "":
		return b.AuthToken == other.AuthToken
	}
	return !b.CreatedAt.IsZero() && b.CreatedAt.Equal(other.CreatedAt)
}

// HasService reports whether the named optional service (e.g. "comfyui") is enabled.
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
//
// GPU accepts a single Modal GPU type ("L4", "A100-80GB:2") or an ordered,
// comma-separated preference list ("L4,A10G,A100") that Modal falls back
// through when the preferred type has no capacity.
//
// Tags are extra Modal sandbox tags (for example a run id). They are persisted
// on the Box and re-applied when a snapshot-backed box is recreated on wake.
// Persistent (sx-) sandboxes are not tagged: for those they are stored locally
// but not sent.
type CreateOpts struct {
	Name             string            `json:"name"`
	Profile          ProfileName       `json:"profile"`
	Runtime          Runtime           `json:"runtime,omitempty"`
	GPU              string            `json:"gpu,omitempty"`
	IdleSecs         int               `json:"idle_secs,omitempty"`
	SessionSecs      int               `json:"session_secs,omitempty"`
	EncryptedPort    int               `json:"encrypted_port,omitempty"`
	ExtraPorts       []int             `json:"extra_ports,omitempty"`
	Services         []string          `json:"services,omitempty"`
	NoServices       bool              `json:"-"` // with empty Services: start none, not even one on record in the source image
	Secrets          []string          `json:"secrets,omitempty"`
	Volumes          []VolumeMount     `json:"volumes,omitempty"`
	Tags             map[string]string `json:"tags,omitempty"`
	RepoURL          string            `json:"repo_url,omitempty"`
	EnvVars          map[string]string `json:"-"`
	SSHPubKey        string            `json:"ssh_pub_key,omitempty"`
	AuthToken        string            `json:"-"`
	Image            string            `json:"image,omitempty"`
	ImageBuild       ImageBuild        `json:"image_build,omitempty"` // recipe image layers; overrides Image when set
	AppName          string            `json:"app_name,omitempty"`
	InitScript       string            `json:"-"`
	DockerLazyScript string            `json:"-"`
	// SkipRepoClone keeps RepoURL as stored box metadata without cloning it at
	// create time. Set when Image is a snapshot that already contains the
	// cloned repository (e.g. `modalbox fork`).
	SkipRepoClone bool `json:"-"`
}

// AllPorts returns the primary encrypted port (when configured) followed by deduplicated, sorted ExtraPorts.
func (o CreateOpts) AllPorts() []int {
	return collectPorts(o.EncryptedPort, o.ExtraPorts)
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

// Store defines local SQLite persistence for boxes, snapshots, and lifecycle events.
type Store interface {
	CreateBox(ctx context.Context, box *Box) error
	GetBox(ctx context.Context, name string) (*Box, error)
	ListBoxes(ctx context.Context) ([]*Box, error)
	// UpdateBox replaces the record of box. It fails with ErrBoxConflict if the
	// record was replaced since box was read, and with ErrBoxNotFound if it is
	// gone or belongs to another box with the same name.
	UpdateBox(ctx context.Context, box *Box) error
	// UpdateBoxStatus records the status seen on Modal for box, whose own Status
	// must still be the one it was read with. It fails like UpdateBox if the
	// record was replaced meanwhile, but never makes someone else's UpdateBox
	// fail, so it needs no lock.
	UpdateBoxStatus(ctx context.Context, box *Box, status BoxStatus, lastActive time.Time) error
	DeleteBox(ctx context.Context, name string) error
	CreateSnapshot(ctx context.Context, snap *Snapshot) error
	GetSnapshot(ctx context.Context, idOrImageID string) (*Snapshot, error)
	ListSnapshots(ctx context.Context, boxName string) ([]*Snapshot, error)
	DeleteSnapshot(ctx context.Context, id string) error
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
	Snapshot(ctx context.Context, box *Box) (string, error)
	Terminate(ctx context.Context, box *Box) error
	ExecStream(ctx context.Context, box *Box, cmd []string, opts *ExecOpts) (*ExecPipes, error)
	RefreshStatus(ctx context.Context, box *Box) (BoxStatus, error)
	CheckAuth(ctx context.Context) error
}

// BoxStatePersister is an optional LifecycleClient capability. If PersistsTo is
// true, a wake or pause that succeeded has saved the box to st while it held the
// box's lock, and one that could not save it returned an error.
type BoxStatePersister interface {
	PersistsTo(st Store) bool
}

// PersistsTo reports whether lc saves the boxes it wakes and pauses to st itself.
// The caller must then not write the box again: it no longer holds the lock, so
// that could undo what another process did meanwhile.
func PersistsTo(lc LifecycleClient, st Store) bool {
	p, ok := lc.(BoxStatePersister)
	return ok && p.PersistsTo(st)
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

var volumeNameRegexp = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

var reservedVolumeMountPaths = map[string]struct{}{
	"/":        {},
	"/bin":     {},
	"/sbin":    {},
	"/usr":     {},
	"/etc":     {},
	"/lib":     {},
	"/lib64":   {},
	"/proc":    {},
	"/sys":     {},
	"/dev":     {},
	"/run":     {},
	"/var/run": {},
}

// ParseVolumeMount parses a "<volume-name>:</abs/mount/path>" specification.
func ParseVolumeMount(spec string) (VolumeMount, error) {
	trimmed := strings.TrimSpace(spec)
	idx := strings.IndexByte(trimmed, ':')
	if idx <= 0 || idx == len(trimmed)-1 {
		return VolumeMount{}, fmt.Errorf("%w: volume %q must use format <name>:</mount/path>", ErrInvalidConfig, spec)
	}
	vm := VolumeMount{
		Name:      strings.TrimSpace(trimmed[:idx]),
		MountPath: strings.TrimSpace(trimmed[idx+1:]),
	}
	if err := ValidateVolumeMount(vm); err != nil {
		return VolumeMount{}, err
	}
	vm.MountPath = path.Clean(vm.MountPath)
	return vm, nil
}

// ValidateVolumeMount validates a Modal Volume name and Linux mount path.
func ValidateVolumeMount(vm VolumeMount) error {
	if !volumeNameRegexp.MatchString(vm.Name) {
		return fmt.Errorf("%w: volume name %q must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$", ErrInvalidConfig, vm.Name)
	}
	if !strings.HasPrefix(vm.MountPath, "/") {
		return fmt.Errorf("%w: volume mount path %q must be an absolute container path starting with '/'", ErrInvalidConfig, vm.MountPath)
	}
	cleaned := path.Clean(vm.MountPath)
	if _, forbidden := reservedVolumeMountPaths[cleaned]; forbidden {
		return fmt.Errorf("%w: volume mount path %q conflicts with a reserved system directory", ErrInvalidConfig, cleaned)
	}
	return nil
}

func collectPorts(primary int, extras []int) []int {
	seen := make(map[int]struct{}, len(extras)+1)
	if primary > 0 {
		seen[primary] = struct{}{}
	}
	uniqExtras := make([]int, 0, len(extras))
	for _, p := range extras {
		if p < 1 || p > 65535 {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		uniqExtras = append(uniqExtras, p)
	}
	sort.Ints(uniqExtras)
	if primary > 0 {
		out := make([]int, 0, 1+len(uniqExtras))
		out = append(out, primary)
		out = append(out, uniqExtras...)
		return out
	}
	if len(uniqExtras) == 0 {
		return nil
	}
	return uniqExtras
}
