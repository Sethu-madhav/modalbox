package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"modalbox/image"
	"modalbox/internal/core"
	"modalbox/internal/proxy"
	"modalbox/internal/types"
)

func newUpCmd() *cobra.Command {
	var (
		profileName string
		gpu         string
		idleStr     string
		enableT3    bool
		secrets     []string
		imageRef    string
		runtimeName string
	)

	cmd := &cobra.Command{
		Use:   "up <name>",
		Short: "Create and start a new Modalbox devbox",
		Long:  "Creates a new Modal sandbox using the selected profile (dev, lite, or gpu), configures SSH access and optional services, and persists it in the local state database.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()

			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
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
				return fmt.Errorf("cannot run `modalbox up` against secondary hub client (%s): creating boxes must be run on the hub host to avoid split-brain state.db", cfg.HubURL)
			}

			var services []string
			if enableT3 {
				services = append(services, "t3")
			}

			opts := types.CreateOpts{
				Name:             name,
				Profile:          types.ProfileName(strings.TrimSpace(profileName)),
				Runtime:          types.Runtime(strings.TrimSpace(runtimeName)),
				GPU:              strings.TrimSpace(gpu),
				IdleSecs:         idleSecs,
				Services:         services,
				Secrets:          secrets,
				Image:            firstNonEmpty(imageRef, cfg.DefaultImage),
				AppName:          cfg.AppName,
				InitScript:       image.InitScript,
				DockerLazyScript: image.DockerLazyScript,
			}

			// Validate profile/GPU/runtime/idle early before opening Modal resources.
			resolvedOpts, _, err := core.ResolveCreateOpts(opts)
			if err != nil {
				return err
			}
			resolvedOpts.InitScript = image.InitScript
			resolvedOpts.DockerLazyScript = image.DockerLazyScript

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			if _, err := st.GetBox(ctx, resolvedOpts.Name); err == nil {
				return fmt.Errorf("%w: %s (use `modalbox wake %s` or `modalbox rm %s`)", types.ErrBoxExists, resolvedOpts.Name, resolvedOpts.Name, resolvedOpts.Name)
			}

			pubKey, _, err := ensureOrReadPublicKey(cfg)
			if err != nil {
				return fmt.Errorf("resolve SSH public key: %w", err)
			}
			resolvedOpts.SSHPubKey = pubKey

			lifecycle, err := newLifecycleClient(cfg, st)
			if err != nil {
				return err
			}
			defer lifecycle.Close()

			fmt.Fprintf(cmd.ErrOrStderr(), "Creating box %q (profile=%s, runtime=%s)...\n", resolvedOpts.Name, resolvedOpts.Profile, resolvedOpts.Runtime)

			box, err := lifecycle.Create(ctx, resolvedOpts)
			if err != nil {
				return err
			}

			if err := st.CreateBox(ctx, box); err != nil {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				if termErr := lifecycle.Terminate(cleanupCtx, box); termErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to terminate sandbox %s after state save error: %v\n", box.SandboxID, termErr)
				}
				cancel()
				return fmt.Errorf("save box state: %w", err)
			}

			detail := fmt.Sprintf("profile=%s runtime=%s sandbox=%s", box.Profile, box.Runtime, box.SandboxID)
			if box.GPU != "" {
				detail += " gpu=" + box.GPU
			}
			_ = st.LogEvent(ctx, box.Name, types.EventCreated, detail)

			proxyURL := proxy.BoxProxyURL(box.Name, cfg)

			fmt.Fprintf(out, "Box %q is ready!\n\n", box.Name)
			fmt.Fprintf(out, "  Name:        %s\n", box.Name)
			fmt.Fprintf(out, "  Sandbox ID:  %s\n", box.SandboxID)
			fmt.Fprintf(out, "  Profile:     %s (%s)\n", box.Profile, box.Runtime)
			if box.GPU != "" {
				fmt.Fprintf(out, "  GPU:         %s\n", box.GPU)
			}
			fmt.Fprintf(out, "  Idle auto:   %s ($0/hr when paused)\n", formatDurationShort(box.IdleSecs))
			if len(box.Services) > 0 {
				fmt.Fprintf(out, "  Services:    %s\n", strings.Join(box.Services, ", "))
			}
			fmt.Fprintf(out, "  SSH host:    %s\n", box.SSHHost())
			fmt.Fprintf(out, "  HTTPS/WSS:   %s\n", proxyURL)
			if box.TunnelURL != "" {
				fmt.Fprintf(out, "  Tunnel URL:  %s\n", box.TunnelURL)
			}
			fmt.Fprintf(out, "\nConnect:\n")
			fmt.Fprintf(out, "  modalbox ssh %s\n", box.Name)
			fmt.Fprintf(out, "  modalbox pair %s\n", box.Name)
			return nil
		},
	}

	cmd.Flags().StringVarP(&profileName, "profile", "p", string(types.ProfileDev), "Machine profile: dev (vm+docker), lite (gvisor), or gpu (gvisor+GPU)")
	cmd.Flags().StringVar(&gpu, "gpu", "", "GPU specification for --profile gpu (e.g. T4, L4, A10G, A100, H100, H200, B200)")
	cmd.Flags().StringVar(&idleStr, "idle", "", "Idle auto-pause timeout (e.g. 30m, 10m; defaults to profile setting)")
	cmd.Flags().BoolVar(&enableT3, "t3", false, "Enable T3 Code HTTP/WebSocket service on encrypted port 3773")
	cmd.Flags().StringArrayVar(&secrets, "secret", nil, "Modal named secret to attach (repeatable)")
	cmd.Flags().StringVar(&imageRef, "image", "", "Override container image ref or Modal image ID (im-...)")
	cmd.Flags().StringVar(&runtimeName, "runtime", "", "Override sandbox runtime (vm or gvisor)")

	return cmd
}
