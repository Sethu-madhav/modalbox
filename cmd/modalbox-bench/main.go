package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/bench"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// version is set at link time via -ldflags "-X main.version=...". Binaries built
// without it fall back to the module version recorded in Go build info.
var version = "dev"

func init() {
	if version != "dev" {
		return
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			version = v
		}
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := newBenchCmd()
	stopOnHangup(cmd)
	if err := cmd.ExecuteContext(ctx); err != nil {
		var exitErr *types.ExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.Code)
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

type benchRunFunc func(ctx context.Context, cfg *types.Config, opts bench.Options, modalboxBin string, out, errOut io.Writer, jsonOut bool) error

func newBenchCmd() *cobra.Command {
	return newBenchCmdWith(runBench, resolveModalboxBinary)
}

func newBenchCmdWith(runFn benchRunFunc, resolveBin func(string) (string, error)) *cobra.Command {
	var (
		profileName string
		gpu         string
		runtimeName string
		imageRef    string
		runs        int
		sizeStr     string
		idleStr     string
		warmup      bool
		jsonOut     bool
		modalboxBin string
	)

	cmd := &cobra.Command{
		Use:   "modalbox-bench",
		Short: "Measure create, connect, wake, round-trip, transfer, pause and terminate times",
		Long: "Creates throwaway boxes (real, billed Modal sandboxes named bench-<hex>), times the operations a user waits on " +
			"(create, first SSH connect, wake-on-connect from paused, interactive round trips, SFTP throughput, pause, terminate), " +
			"and always terminates and removes them. Uses a private SSH config and key; ~/.ssh is not touched.",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			if runs < 1 {
				return fmt.Errorf("%w: --runs must be at least 1 (got %d)", types.ErrInvalidConfig, runs)
			}
			payload, err := bench.ParseSize(sizeStr)
			if err != nil {
				return fmt.Errorf("invalid --size: %w", err)
			}
			idleSecs, err := parseIdleDuration(idleStr)
			if err != nil {
				return err
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.HubURL) != "" {
				return fmt.Errorf("cannot run `modalbox-bench` against secondary hub client (%s): benchmarks must be run on the hub host, where the Modal credentials and state.db live", cfg.HubURL)
			}

			if strings.TrimSpace(gpu) != "" && !cmd.Flags().Changed("profile") {
				profileName = string(types.ProfileGPU)
			}

			opts := bench.Options{
				Profile:          types.ProfileName(strings.TrimSpace(profileName)),
				GPU:              strings.TrimSpace(gpu),
				Runtime:          types.Runtime(strings.TrimSpace(runtimeName)),
				Image:            firstNonEmpty(imageRef, cfg.DefaultImage),
				AppName:          cfg.AppName,
				IdleSecs:         idleSecs,
				InitScript:       image.InitScript,
				DockerLazyScript: image.DockerLazyScript,
				Runs:             runs,
				PayloadBytes:     payload,
				Warmup:           warmup,
				ModalboxVersion:  version,
			}
			if err := opts.Validate(); err != nil {
				return err
			}

			binPath, err := resolveBin(modalboxBin)
			if err != nil {
				return err
			}

			return runFn(ctx, cfg, opts, binPath, cmd.OutOrStdout(), cmd.ErrOrStderr(), jsonOut)
		},
	}

	cmd.Flags().StringVarP(&profileName, "profile", "p", string(types.ProfileLite), "Machine profile for the bench boxes: dev, lite, or gpu")
	cmd.Flags().StringVar(&gpu, "gpu", "", types.GPUHelp+"; implies --profile gpu")
	cmd.Flags().StringVar(&runtimeName, "runtime", "", "Override sandbox runtime (vm or gvisor)")
	cmd.Flags().StringVar(&imageRef, "image", "", "Override container image ref or Modal image ID (im-...)")
	cmd.Flags().IntVar(&runs, "runs", bench.DefaultRuns, "Number of measured runs, each on a fresh box")
	cmd.Flags().StringVar(&sizeStr, "size", "8MiB", "SFTP payload size (e.g. 8MiB, 512KB, 1GiB; 0 skips transfers)")
	cmd.Flags().StringVar(&idleStr, "idle", "5m", "Idle auto-pause timeout of the bench boxes (a safety net if the bench is killed)")
	cmd.Flags().BoolVar(&warmup, "warmup", false, "Create and terminate one unmeasured box first so a cold image build is not measured")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Print the report as JSON instead of a table")
	cmd.Flags().StringVar(&modalboxBin, "modalbox-bin", "", "Path to the modalbox binary used for ssh-proxy (default: sibling modalbox next to modalbox-bench, or PATH)")

	return cmd
}

func runBench(ctx context.Context, cfg *types.Config, opts bench.Options, binPath string, out, errOut io.Writer, jsonOut bool) error {
	driver, err := bench.NewOpenSSHDriver(bench.OpenSSHOptions{BinaryPath: binPath})
	if err != nil {
		return err
	}
	defer driver.Close()

	st, err := openLocalStore()
	if err != nil {
		return err
	}
	defer st.Close()

	lifecycle, err := newLifecycleClient(cfg, st)
	if err != nil {
		return err
	}
	defer lifecycle.Close()

	report, runErr := bench.Run(ctx, bench.Deps{
		Lifecycle: lifecycle,
		Store:     st,
		Driver:    driver,
		Progress:  errOut,
	}, opts)
	if report != nil {
		var renderErr error
		if jsonOut {
			renderErr = bench.RenderJSON(out, report)
		} else {
			renderErr = bench.RenderTable(out, report)
		}
		if runErr == nil && renderErr != nil {
			return renderErr
		}
	}
	return runErr
}

// stopOnHangup makes cmd react to a closed terminal (SIGHUP, when not ignored
// under nohup) or a closed output pipe (SIGPIPE) as it does to Ctrl-C, so
// benchmark sandboxes are always terminated before exit.
func stopOnHangup(cmd *cobra.Command) {
	run := cmd.RunE
	if run == nil {
		return
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		ctx, stop := context.WithCancel(cmd.Context())
		defer stop()
		if !signal.Ignored(syscall.SIGHUP) {
			var stopHangup context.CancelFunc
			ctx, stopHangup = signal.NotifyContext(ctx, syscall.SIGHUP)
			defer stopHangup()
		}
		pipe := make(chan os.Signal, 1)
		signal.Notify(pipe, syscall.SIGPIPE)
		defer signal.Stop(pipe)

		cmd.SetContext(ctx)
		cmd.SetOut(&pipeWriter{cmd.OutOrStdout(), stop})
		cmd.SetErr(&pipeWriter{cmd.ErrOrStderr(), stop})
		return run(cmd, args)
	}
}

type pipeWriter struct {
	w      io.Writer
	closed func()
}

func (p *pipeWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if errors.Is(err, syscall.EPIPE) {
		p.closed()
	}
	return n, err
}

func modalboxBinaryName() string {
	if runtime.GOOS == "windows" {
		return "modalbox.exe"
	}
	return "modalbox"
}

func resolveModalboxBinary(explicit string) (string, error) {
	return resolveModalboxBinaryWith(explicit, os.Executable, exec.LookPath)
}

func resolveModalboxBinaryWith(explicit string, executable func() (string, error), lookPath func(string) (string, error)) (string, error) {
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		return resolveExplicitModalboxBinary(explicit, lookPath)
	}

	binName := modalboxBinaryName()
	if executable != nil {
		if exe, err := executable(); err == nil && strings.TrimSpace(exe) != "" {
			dirs := []string{filepath.Dir(exe)}
			if resolved, err := filepath.EvalSymlinks(exe); err == nil {
				if dir := filepath.Dir(resolved); dir != dirs[0] {
					dirs = append(dirs, dir)
				}
			}
			for _, dir := range dirs {
				if path, ok := existingRegularFile(filepath.Join(dir, binName)); ok {
					return path, nil
				}
			}
		}
	}

	if lookPath != nil {
		if found, err := lookPath(binName); err == nil && strings.TrimSpace(found) != "" {
			return canonicalBinaryPath(found), nil
		}
	}

	return "", fmt.Errorf("could not locate %s binary (needed for ssh-proxy): not found next to modalbox-bench or in PATH; build it with `make build` or pass --modalbox-bin", binName)
}

func resolveExplicitModalboxBinary(explicit string, lookPath func(string) (string, error)) (string, error) {
	if strings.ContainsAny(explicit, `/\`) || filepath.IsAbs(explicit) {
		fi, err := os.Stat(explicit)
		if err != nil {
			return "", fmt.Errorf("invalid --modalbox-bin %q: %w", explicit, err)
		}
		if fi.IsDir() {
			return "", fmt.Errorf("invalid --modalbox-bin %q: is a directory", explicit)
		}
		return canonicalBinaryPath(explicit), nil
	}
	if lookPath != nil {
		if found, err := lookPath(explicit); err == nil && strings.TrimSpace(found) != "" {
			return canonicalBinaryPath(found), nil
		}
	}
	return "", fmt.Errorf("invalid --modalbox-bin %q: not found in PATH", explicit)
}

func existingRegularFile(p string) (string, bool) {
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return "", false
	}
	return canonicalBinaryPath(p), true
}

func canonicalBinaryPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return p
}

func openLocalStore() (*store.SQLiteStore, error) {
	if _, err := types.EnsureStateDir(); err != nil {
		return nil, err
	}
	dbPath, err := types.StateDBPath()
	if err != nil {
		return nil, err
	}
	return store.Open(dbPath)
}

func newLifecycleClient(cfg *types.Config, st types.Store) (*core.ModalClient, error) {
	opts := []core.ModalOption{
		core.WithImageScripts(image.InitScript, image.DockerLazyScript),
		core.WithWaitNotice(func(msg string) { fmt.Fprintf(os.Stderr, "[modalbox] %s\n", msg) }),
	}
	if st != nil {
		opts = append(opts, core.WithStore(st))
	}
	return core.NewModalClient(cfg, opts...)
}

func parseIdleDuration(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid --idle duration %q: %w (examples: 10m, 30m, 1h)", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid --idle duration %q: must be positive", raw)
	}
	secs := int(d.Seconds())
	if secs < 1 {
		return 0, fmt.Errorf("invalid --idle duration %q: must be at least 1s", raw)
	}
	return secs, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
