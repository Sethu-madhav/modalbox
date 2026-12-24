package recipe

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	filesTimeout          = 2 * time.Minute
	serviceInstallTimeout = 2 * time.Minute
)

// WriteFiles writes the recipe copy and generated scripts into the box.
func (r *Recipe) WriteFiles(ctx context.Context, lc types.LifecycleClient, box *types.Box, out io.Writer) error {
	return runInBox(ctx, lc, box, r.WriteFilesArgv(), filesTimeout, out)
}

// RunSetup runs the setup script (which also installs the service) as dev,
// streaming its output to out. WriteFiles must have run.
func (r *Recipe) RunSetup(ctx context.Context, lc types.LifecycleClient, box *types.Box, out io.Writer) error {
	return runInBox(ctx, lc, box, SetupArgv(), r.SetupTimeout, out)
}

// InstallService installs and starts the service without running setup.
func (r *Recipe) InstallService(ctx context.Context, lc types.LifecycleClient, box *types.Box, out io.Writer) error {
	return runInBox(ctx, lc, box, InstallServiceArgv(), serviceInstallTimeout, out)
}

// runInBox runs argv in the box, without input, copying its stdout and stderr
// to out. A non-zero exit is an error. timeout, in whole seconds, bounds the
// command. Like every fanout.StreamCommand it does not wait for background
// processes that keep the output open.
func runInBox(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, timeout time.Duration, out io.Writer) error {
	w := &sharedWriter{w: out}
	code, _, err := fanout.StreamCommand(ctx, lc, box, argv, nil, timeout, fanout.Hooks{}, w, w)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit status %d", code)
	}
	return nil
}

// sharedWriter lets a command's stdout and stderr go to the same writer, one
// write at a time. Close leaves w open, because it is the caller's, but keeps a
// copier that is still stuck from writing to it later.
type sharedWriter struct {
	mu     sync.Mutex
	w      io.Writer
	closed bool
}

func (s *sharedWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return len(p), nil
	}
	return s.w.Write(p)
}

func (s *sharedWriter) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
