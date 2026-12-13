package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/proxy"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const recipePrecedenceHelp = `With --recipe, the recipe supplies the defaults and flags given on the command
line win:
  --profile, --runtime, --idle, --gpu   replace the recipe's value (--gpu replaces
                                        the whole GPU preference list; a --profile
                                        other than gpu drops the recipe's GPUs)
  --port, --secret                      are added to the recipe's lists
  --volume                              is added; a --volume at the same mount
                                        path replaces the recipe's volume there
  --env-file                            keys override the recipe's [env] keys
  --image, --from                       replace the recipe's image build
                                        (setup still runs; add --skip-setup to
                                        skip it, e.g. for a snapshot of a box
                                        that was already set up)`

const (
	recipeFilesTimeout = 2 * time.Minute
	// recipeServiceInstallTimeout bounds --skip-setup's service install.
	recipeServiceInstallTimeout = 2 * time.Minute
	recipeCleanupTimeout        = 3 * time.Minute
)

// applyRecipe fills opts from r wherever the corresponding flag was not given
// (changed reports whether a flag was set on the command line), following
// recipePrecedenceHelp. It returns the GPU choices to try, in order.
func applyRecipe(opts *types.CreateOpts, r *recipe.Recipe, changed func(string) bool) []string {
	if !changed("profile") {
		opts.Profile = types.ProfileName(r.Box.Profile)
	}
	if !changed("runtime") && r.Box.Runtime != "" {
		opts.Runtime = types.Runtime(r.Box.Runtime)
	}
	if !changed("idle") && r.IdleSecs > 0 {
		opts.IdleSecs = r.IdleSecs
	}

	gpus := []string{opts.GPU}
	switch {
	case changed("gpu"):
	case changed("profile") && !strings.EqualFold(strings.TrimSpace(string(opts.Profile)), string(types.ProfileGPU)):
	case len(r.Box.GPU) > 0:
		gpus = append([]string(nil), r.Box.GPU...)
	}
	opts.GPU = gpus[0]

	opts.ExtraPorts = unionInts(r.Box.Ports, opts.ExtraPorts)
	opts.Secrets = unionStrings(r.Box.Secrets, opts.Secrets)
	opts.Volumes = mergeVolumes(r.VolumeMounts, opts.Volumes)

	if len(r.Env) > 0 {
		env := make(map[string]string, len(r.Env)+len(opts.EnvVars))
		for k, v := range r.Env {
			env[k] = v
		}
		for k, v := range opts.EnvVars {
			env[k] = v
		}
		opts.EnvVars = env
	}

	if r.Service != nil {
		opts.Services = unionStrings(opts.Services, []string{r.Name})
	}

	if !changed("image") && !changed("from") && (r.Image.Base != "" || len(r.Image.Commands) > 0) {
		opts.ImageBuild = types.ImageBuild{Base: r.Image.Base, Commands: append([]string(nil), r.Image.Commands...)}
	}
	return gpus
}

func unionInts(a, b []int) []int {
	seen := map[int]bool{}
	var out []int
	for _, v := range append(append([]int(nil), a...), b...) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func unionStrings(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range append(append([]string(nil), a...), b...) {
		if v = strings.TrimSpace(v); v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// mergeVolumes returns base with overrides applied: an override at a mount
// path base already uses replaces that entry; others are appended.
func mergeVolumes(base, overrides []types.VolumeMount) []types.VolumeMount {
	out := append([]types.VolumeMount(nil), base...)
	for _, o := range overrides {
		replaced := false
		for i := range out {
			if out[i].MountPath == o.MountPath {
				out[i] = o
				replaced = true
			}
		}
		if !replaced {
			out = append(out, o)
		}
	}
	return out
}

// createWithGPUChoices creates the box with the first GPU choice and, when
// Modal refuses that create for a reason a different GPU could fix, tries
// the next. Each failed attempt's sandbox is already terminated by Create.
// With one choice (or no GPU) it is a plain Create.
func createWithGPUChoices(ctx context.Context, lc types.LifecycleClient, opts types.CreateOpts, gpus []string, errOut io.Writer) (*types.Box, error) {
	if len(gpus) == 0 {
		gpus = []string{opts.GPU}
	}
	var lastErr error
	for i, g := range gpus {
		o := opts
		o.GPU = g
		if len(gpus) > 1 {
			fmt.Fprintf(errOut, "Trying GPU %s (choice %d of %d)...\n", g, i+1, len(gpus))
		}
		box, err := lc.Create(ctx, o)
		if err == nil {
			return box, nil
		}
		lastErr = err
		if i == len(gpus)-1 || !gpuRetryable(ctx, err) {
			break
		}
		fmt.Fprintf(errOut, "Create with GPU %s failed: %v\n", g, err)
	}
	return nil, lastErr
}

// gpuRetryable reports whether a failed create might succeed with another
// GPU: not for cancellation, invalid configuration, credentials, image build
// failures, or a missing secret/volume/app, which no GPU choice changes.
func gpuRetryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	for _, sentinel := range []error{types.ErrInvalidConfig, types.ErrInvalidProfile, types.ErrAuthRequired} {
		if errors.Is(err, sentinel) {
			return false
		}
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"image build", "resolve modal secret", "resolve modal volume", "resolve modal app", "load modal image"} {
		if strings.Contains(msg, s) {
			return false
		}
	}
	return true
}

// syncOutWriter serializes writes from the stdout and stderr copiers.
type syncOutWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *syncOutWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// runInBox runs argv in the box, copying its stdout and stderr to out, and
// returns its exit code. timeout bounds the remote command (Modal kills it)
// and, with a minute's slack, the local wait.
func runInBox(ctx context.Context, lc types.LifecycleClient, box *types.Box, argv []string, timeout time.Duration, out io.Writer) (int, error) {
	wctx, cancel := context.WithTimeout(ctx, timeout+time.Minute)
	defer cancel()
	pipes, err := lc.ExecStream(wctx, box, argv, &types.ExecOpts{Timeout: timeout})
	if err != nil {
		return -1, err
	}
	lw := &syncOutWriter{w: out}
	var wg sync.WaitGroup
	for _, r := range []io.ReadCloser{pipes.Stdout, pipes.Stderr} {
		if r == nil {
			continue
		}
		wg.Add(1)
		go func(r io.ReadCloser) {
			defer wg.Done()
			_, _ = io.Copy(lw, r)
		}(r)
	}
	code, err := pipes.WaitContext(wctx)
	if err != nil {
		for _, r := range []io.ReadCloser{pipes.Stdout, pipes.Stderr} {
			if r != nil {
				_ = r.Close()
			}
		}
	}
	wg.Wait()
	if err == nil && wctx.Err() != nil && ctx.Err() == nil {
		err = fmt.Errorf("timed out after %s", timeout)
	}
	return code, err
}

// provisionRecipe runs once after the box is created and saved: it writes
// the recipe and generated scripts into the box, runs setup (unless
// skipSetup), and installs the service. On failure the box is paused (or,
// if pausing fails, its sandbox terminated) so it stops billing, the way in
// and the way to remove it are printed, and an error is returned.
func provisionRecipe(ctx context.Context, lc types.LifecycleClient, st types.Store, box *types.Box, r *recipe.Recipe, skipSetup bool, errOut io.Writer) error {
	code, err := runInBox(ctx, lc, box, r.WriteFilesArgv(), recipeFilesTimeout, errOut)
	if err == nil && code != 0 {
		err = &types.ExitError{Code: code}
	}
	if err != nil {
		return recipeSetupFailed(ctx, lc, st, box, r, fmt.Errorf("write recipe files into the box: %v", err), errOut)
	}
	if !r.HasSetup() {
		return nil
	}

	if skipSetup {
		if r.Service == nil {
			fmt.Fprintf(errOut, "Skipping setup of recipe %q (--skip-setup).\n", r.Name)
			return nil
		}
		fmt.Fprintf(errOut, "Skipping setup of recipe %q (--skip-setup); installing its service.\n", r.Name)
		code, err := runInBox(ctx, lc, box, recipe.InstallServiceArgv(), recipeServiceInstallTimeout, errOut)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit status %d", code)
		}
		if err != nil {
			return recipeSetupFailed(ctx, lc, st, box, r, fmt.Errorf("install service: %v", err), errOut)
		}
		return nil
	}

	fmt.Fprintf(errOut, "Running setup of recipe %q as dev (timeout %s; log in the box: %s)...\n", r.Name, r.SetupTimeout, recipe.SetupLogPath())
	start := time.Now()
	code, err = runInBox(ctx, lc, box, recipe.SetupArgv(), r.SetupTimeout, errOut)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit status %d", code)
	}
	if err != nil {
		return recipeSetupFailed(ctx, lc, st, box, r, err, errOut)
	}
	fmt.Fprintf(errOut, "Setup of recipe %q finished in %s.\n", r.Name, time.Since(start).Round(time.Second))
	return nil
}

func recipeSetupFailed(ctx context.Context, lc types.LifecycleClient, st types.Store, box *types.Box, r *recipe.Recipe, cause error, errOut io.Writer) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recipeCleanupTimeout)
	defer cancel()

	fmt.Fprintf(errOut, "\nSetup of recipe %q failed: %v\n", r.Name, cause)
	_ = st.LogEvent(cctx, box.Name, types.EventError, fmt.Sprintf("recipe %s setup failed: %v", r.Name, cause))

	paused, perr := lc.Pause(cctx, box)
	if perr == nil {
		if paused != nil {
			_ = st.UpdateBox(cctx, paused)
		}
		_ = st.LogEvent(cctx, box.Name, types.EventPaused, "after recipe setup failure")
		fmt.Fprintf(errOut, "The box %q is kept and paused ($0/hr) so you can see what went wrong.\n\n", box.Name)
		fmt.Fprintf(errOut, "  Get in:     modalbox ssh %s   (wakes it)\n", box.Name)
		fmt.Fprintf(errOut, "  Setup log:  %s\n", recipe.SetupLogPath())
		fmt.Fprintf(errOut, "  Re-run:     modalbox ssh %s -- bash -l %s\n", box.Name, recipe.SetupScriptPath())
		fmt.Fprintf(errOut, "  Remove:     modalbox rm %s\n", box.Name)
	} else {
		fmt.Fprintf(errOut, "Could not pause box %q: %v\nTerminating its sandbox so it stops billing.\n", box.Name, perr)
		if terr := lc.Terminate(cctx, box); terr != nil {
			fmt.Fprintf(errOut, "Could not terminate sandbox %s either: %v\n", box.SandboxID, terr)
			fmt.Fprintf(errOut, "It keeps billing until its idle timeout (%s). Remove it with: modalbox rm %s --force\n", formatDurationShort(box.IdleSecs), box.Name)
		} else {
			_ = st.UpdateBoxStatus(cctx, box.Name, types.StatusStopped, time.Now().UTC())
			_ = st.LogEvent(cctx, box.Name, types.EventError, "sandbox terminated after recipe setup failure")
			fmt.Fprintf(errOut, "Sandbox terminated. Remove the record with: modalbox rm %s\n", box.Name)
		}
	}
	return fmt.Errorf("recipe %s: setup failed on box %q: %v", r.Name, box.Name, cause)
}

// renderRecipeSummary prints what the recipe set up, after renderUpSummary.
func renderRecipeSummary(out io.Writer, box *types.Box, r *recipe.Recipe, cfg *types.Config, skipSetup bool) {
	fmt.Fprintf(out, "\nRecipe:        %s (%s)\n", r.Name, r.Status)
	if r.Service != nil {
		fmt.Fprintf(out, "  Service:     %s on :%d -> %s\n", r.Name, r.Service.Port, proxy.BoxPortProxyURL(box.Name, r.Service.Port, cfg))
		fmt.Fprintf(out, "  Service log: modalbox ssh %s -- tail -f %s\n", box.Name, recipe.ServiceLogPath(r.Name))
		fmt.Fprintf(out, "  It starts again after every wake; to restart it: modalbox ssh %s -- sudo modalbox-init --bootstrap\n", box.Name)
	}
	if len(r.Setup.Commands) > 0 {
		if skipSetup {
			fmt.Fprintf(out, "  Setup:       skipped; run it with: modalbox ssh %s -- bash -l %s\n", box.Name, recipe.SetupScriptPath())
		} else {
			fmt.Fprintf(out, "  Setup log:   %s\n", recipe.SetupLogPath())
		}
	}
	if r.Batch != nil {
		fmt.Fprintf(out, "  Batch:       output in %s\n", r.Batch.OutputDir)
	}
}

// validateGPUChoices checks every GPU choice the way `up` will create with.
func validateGPUChoices(opts types.CreateOpts, gpus []string) error {
	for _, g := range gpus {
		o := opts
		o.GPU = g
		if _, _, err := core.ResolveCreateOpts(o); err != nil {
			if len(gpus) > 1 {
				return fmt.Errorf("gpu %q: %w", g, err)
			}
			return err
		}
	}
	return nil
}
