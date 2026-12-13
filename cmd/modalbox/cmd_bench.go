package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/bench"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newBenchCmd() *cobra.Command {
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
	)

	cmd := &cobra.Command{
		Use:   "bench",
		Short: "Measure create, connect, wake, round-trip, transfer, pause and terminate times",
		Long: "Creates throwaway boxes (real, billed Modal sandboxes named bench-<hex>), times the operations a user waits on " +
			"(create, first SSH connect, wake-on-connect from paused, interactive round trips, SFTP throughput, pause, terminate), " +
			"and always terminates and removes them. Uses a private SSH config and key; ~/.ssh is not touched.",
		Args: cobra.NoArgs,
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
				return fmt.Errorf("cannot run `modalbox bench` against secondary hub client (%s): benchmarks must be run on the hub host, where the Modal credentials and state.db live", cfg.HubURL)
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

			binPath, err := resolveExecutablePath()
			if err != nil {
				return err
			}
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
				Progress:  cmd.ErrOrStderr(),
			}, opts)
			if report != nil {
				var renderErr error
				if jsonOut {
					renderErr = bench.RenderJSON(cmd.OutOrStdout(), report)
				} else {
					renderErr = bench.RenderTable(cmd.OutOrStdout(), report)
				}
				if runErr == nil && renderErr != nil {
					return renderErr
				}
			}
			return runErr
		},
	}

	cmd.Flags().StringVarP(&profileName, "profile", "p", string(types.ProfileLite), "Machine profile for the bench boxes: dev, lite, or gpu")
	cmd.Flags().StringVar(&gpu, "gpu", "", "GPU specification for --profile gpu (e.g. T4, L4, A10G)")
	cmd.Flags().StringVar(&runtimeName, "runtime", "", "Override sandbox runtime (vm or gvisor)")
	cmd.Flags().StringVar(&imageRef, "image", "", "Override container image ref or Modal image ID (im-...)")
	cmd.Flags().IntVar(&runs, "runs", bench.DefaultRuns, "Number of measured runs, each on a fresh box")
	cmd.Flags().StringVar(&sizeStr, "size", "8MiB", "SFTP payload size (e.g. 8MiB, 512KB, 1GiB; 0 skips transfers)")
	cmd.Flags().StringVar(&idleStr, "idle", "5m", "Idle auto-pause timeout of the bench boxes (a safety net if the bench is killed)")
	cmd.Flags().BoolVar(&warmup, "warmup", false, "Create and terminate one unmeasured box first so a cold image build is not measured")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Print the report as JSON instead of a table")

	return cmd
}
