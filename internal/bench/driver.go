package bench

import (
	"context"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/timing"
)

// SSHDriver performs the client-side SSH operations the benchmark times. The
// production implementation shells out to the system OpenSSH client; tests use
// a fake.
type SSHDriver interface {
	// PublicKey is the authorized key to install into bench boxes.
	PublicKey() string
	// MuxSupported reports whether a ControlMaster connection can be shared.
	MuxSupported() bool
	// Connect makes one fresh, non-multiplexed connection that runs `true`,
	// returning its wall time and the ssh-proxy trace phases (nil if none).
	Connect(ctx context.Context, host string) (time.Duration, []timing.Phase, error)
	// OpenMaster starts a ControlMaster connection and waits until it is usable.
	OpenMaster(ctx context.Context, host string) error
	// CloseMaster stops the master for host; it is a no-op when none is open.
	CloseMaster(ctx context.Context, host string) error
	// Exec runs `true` over the master (or a fresh connection without mux).
	Exec(ctx context.Context, host string) (time.Duration, error)
	// RoundTrips measures n line echo round trips inside one `cat` session,
	// after one unmeasured warm-up round trip.
	RoundTrips(ctx context.Context, host string, n int) ([]time.Duration, error)
	// Upload copies localPath to remotePath over SFTP.
	Upload(ctx context.Context, host, localPath, remotePath string) (time.Duration, error)
	// Download copies remotePath to localPath over SFTP.
	Download(ctx context.Context, host, remotePath, localPath string) (time.Duration, error)
	// Close stops any child processes and removes the driver's private files.
	Close() error
}
