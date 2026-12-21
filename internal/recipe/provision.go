package recipe

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	filesTimeout          = 2 * time.Minute
	serviceInstallTimeout = 2 * time.Minute
)

// WriteFiles writes the recipe copy and generated scripts into the box.
func (r *Recipe) WriteFiles(ctx context.Context, lc types.LifecycleClient, box *types.Box, out io.Writer) error {
	return RunInBox(ctx, lc, box, r.WriteFilesArgv(), filesTimeout, out)
}

// RunSetup runs the setup script (which also installs the service) as dev,
// streaming its output to out. WriteFiles must have run.
func (r *Recipe) RunSetup(ctx context.Context, lc types.LifecycleClient, box *types.Box, out io.Writer) error {
	return RunInBox(ctx, lc, box, SetupArgv(), r.SetupTimeout, out)
}

// InstallService installs and starts the service without running setup.
func (r *Recipe) InstallService(ctx context.Context, lc types.LifecycleClient, box *types.Box, out io.Writer) error {
	return RunInBox(ctx, lc, box, InstallServiceArgv(), serviceInstallTimeout, out)
}

// RunInBox runs argv in the box, copying its stdout and stderr to out. A
// non-zero exit is an error. timeout bounds the remote command (Modal kills
// it) and, with a minute's slack, the local wait.
func RunInBox(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, timeout time.Duration, out io.Writer) error {
	wctx, cancel := context.WithTimeout(ctx, timeout+time.Minute)
	defer cancel()
	pipes, err := lc.ExecStream(wctx, box, argv, &types.ExecOpts{Timeout: timeout})
	if err != nil {
		return err
	}
	lw := &syncWriter{w: out}
	var wg sync.WaitGroup
	streams := []io.ReadCloser{pipes.Stdout, pipes.Stderr}
	for _, s := range streams {
		if s != nil {
			wg.Go(func() { _, _ = io.Copy(lw, s) })
		}
	}
	code, err := pipes.WaitContext(wctx)
	if err != nil {
		for _, s := range streams {
			if s != nil {
				_ = s.Close()
			}
		}
	}
	wg.Wait()
	switch {
	case wctx.Err() != nil && ctx.Err() == nil:
		return fmt.Errorf("timed out after %s", timeout)
	case err != nil:
		return err
	case code != 0:
		return fmt.Errorf("exit status %d", code)
	}
	return nil
}

// syncWriter serializes writes from the stdout and stderr copiers.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *syncWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
