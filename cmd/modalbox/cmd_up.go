package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/proxy"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// tagFlagHelp is shared by the commands that take --tag.
const tagFlagHelp = "Tag KEY=VALUE to put on the Modal sandbox (repeatable), for 'modalbox cost --filter KEY=VALUE'. " +
	"Persistent (sx-) sandboxes cannot carry tags"

func newUpCmd() *cobra.Command {
	var (
		profileName string
		gpu         string
		idleStr     string
		enableT3    bool
		secrets     []string
		imageRef    string
		runtimeName string
		volumeSpecs []string
		portSpecs   []string
		fromRef     string
		repoURL     string
		envFile     string
		recipeRef   string
		skipSetup   bool
		tagSpecs    []string
	)

	cmd := &cobra.Command{
		Use:   "up <name>",
		Short: "Create and start a new Modalbox devbox",
		Long: "Creates a new Modal sandbox using the selected profile (dev, lite, or gpu), configures SSH access and optional services, and persists it in the local state database.\n\n" +
			"--recipe NAME|PATH brings a workload up in one command: a built-in recipe name (see `modalbox recipe ls`) or a recipe file path (use ./name for a file in the current directory). " +
			"The recipe's image layers are built on Modal on top of the modalbox layer, its setup commands run once as dev after the box starts, and its service (if any) is started by the box's init and again after every wake. " +
			"If setup fails or you press Ctrl-C, the box is paused ($0/hr) and kept so you can inspect it, and up exits non-zero. " +
			"Saving its disk can take many minutes. Press Ctrl-C again to see what is still going on, and once more to exit without waiting.\n\n" + recipe.PrecedenceHelp,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()

			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
			}

			var rec *recipe.Recipe
			if strings.TrimSpace(recipeRef) != "" {
				var err error
				if rec, err = recipe.Load(recipeRef); err != nil {
					return err
				}
			} else if skipSetup {
				return fmt.Errorf("%w: --skip-setup requires --recipe", types.ErrInvalidConfig)
			}

			idleSecs, err := parseIdleDuration(idleStr)
			if err != nil {
				return err
			}

			fromRef = strings.TrimSpace(fromRef)
			imageRef = strings.TrimSpace(imageRef)
			if fromRef != "" && imageRef != "" {
				return fmt.Errorf("%w: cannot combine --from and --image", types.ErrInvalidConfig)
			}

			volumes := make([]types.VolumeMount, 0, len(volumeSpecs))
			for _, spec := range volumeSpecs {
				vm, err := types.ParseVolumeMount(spec)
				if err != nil {
					return err
				}
				volumes = append(volumes, vm)
			}

			extraPorts, err := parsePortSpecs(portSpecs)
			if err != nil {
				return err
			}

			tags, err := core.ParseTagAssignments(tagSpecs)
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

			var envVars map[string]string
			if trimmedEnvFile := strings.TrimSpace(envFile); trimmedEnvFile != "" {
				envVars, err = core.ParseEnvFile(trimmedEnvFile)
				if err != nil {
					return err
				}
			}

			if strings.TrimSpace(gpu) != "" && !cmd.Flags().Changed("profile") {
				profileName = string(types.ProfileGPU)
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
				ExtraPorts:       extraPorts,
				Services:         services,
				Secrets:          secrets,
				Volumes:          volumes,
				Tags:             tags,
				RepoURL:          strings.TrimSpace(repoURL),
				EnvVars:          envVars,
				Image:            firstNonEmpty(imageRef, cfg.DefaultImage),
				AppName:          cfg.AppName,
				InitScript:       image.InitScript,
				DockerLazyScript: image.DockerLazyScript,
			}

			if rec != nil {
				rec.Apply(&opts, cmd.Flags().Changed)
			}

			// Validate profile/GPU/runtime/idle/volumes/ports/repo/env early before opening Modal resources.
			resolvedOpts, _, err := core.ResolveCreateOpts(opts)
			if err != nil {
				if rec != nil {
					return fmt.Errorf("recipe %s: %w", rec.Name, err)
				}
				return err
			}
			resolvedOpts.InitScript = image.InitScript
			resolvedOpts.DockerLazyScript = image.DockerLazyScript

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			working := false // the goroutine that may outlive this function has st
			defer func() {
				if !working {
					_ = st.Close()
				}
			}()

			if _, err := st.GetBox(ctx, resolvedOpts.Name); err == nil {
				return fmt.Errorf("%w: %s (use `modalbox wake %s` or `modalbox rm %s`)", types.ErrBoxExists, resolvedOpts.Name, resolvedOpts.Name, resolvedOpts.Name)
			}

			var fromBoxToSnapshot *types.Box
			if fromRef != "" {
				var fromImageID string
				fromImageID, fromBoxToSnapshot, err = resolveFromSource(ctx, fromRef, st)
				if err != nil {
					return err
				}
				if fromImageID != "" {
					resolvedOpts.Image = fromImageID
				}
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

			working = true
			d := upDeps{lc: lifecycle, st: st, cfg: cfg, out: out, errOut: cmd.ErrOrStderr()}
			return upOrQuit(ctx, d, upRequest{
				opts: resolvedOpts, snapshotFrom: fromBoxToSnapshot, from: fromRef, recipe: rec, skipSetup: skipSetup,
				ownImage: imageRef != "" || fromRef != "",
			}, func() { lifecycle.Close(); _ = st.Close() }, repeatedSignals)
		},
	}

	cmd.Flags().StringVarP(&profileName, "profile", "p", string(types.ProfileDev), "Machine profile: dev (vm+docker), lite (gvisor), or gpu (gvisor+GPU)")
	cmd.Flags().StringVar(&gpu, "gpu", "", types.GPUHelp+"; implies --profile gpu")
	cmd.Flags().StringVar(&idleStr, "idle", "", "Idle auto-pause timeout (e.g. 30m, 10m; defaults to profile setting)")
	cmd.Flags().BoolVar(&enableT3, "t3", false, "Enable T3 Code HTTP/WebSocket service on encrypted port 3773")
	cmd.Flags().StringArrayVar(&secrets, "secret", nil, "Modal named secret to attach (repeatable)")
	cmd.Flags().StringVar(&imageRef, "image", "", "Override container image ref or Modal image ID (im-...)")
	cmd.Flags().StringVar(&runtimeName, "runtime", "", "Override sandbox runtime (vm or gvisor)")
	cmd.Flags().StringArrayVar(&volumeSpecs, "volume", nil, "Mount a Modal Volume as <name>:</abs/mount/path> (repeatable)")
	cmd.Flags().StringSliceVar(&portSpecs, "port", nil, "Expose extra encrypted preview port(s) (repeatable or comma-separated, e.g. --port 3000,8000)")
	cmd.Flags().StringVar(&fromRef, "from", "", "Clone filesystem from an existing box name, saved snapshot ID, or Modal image ID (im-...)")
	cmd.Flags().StringVar(&repoURL, "repo", "", "Git repository URL to clone into /home/dev/workspace")
	cmd.Flags().StringVar(&envFile, "env-file", "", "Path to .env file whose variables are injected into the box")
	cmd.Flags().StringArrayVar(&tagSpecs, "tag", nil, tagFlagHelp)
	cmd.Flags().StringVar(&recipeRef, "recipe", "", "Bring a workload up from a recipe: a built-in name (modalbox recipe ls) or a file path; flags override the recipe (see --help)")
	cmd.Flags().BoolVar(&skipSetup, "skip-setup", false, "With --recipe: do not run the recipe's setup commands (its service is still installed)")

	return cmd
}

type upDeps struct {
	lc          types.LifecycleClient
	st          types.Store
	cfg         *types.Config
	live        *fanout.Live // set by upOrQuit
	out, errOut io.Writer
}

type upRequest struct {
	opts         types.CreateOpts // resolved
	snapshotFrom *types.Box       // --from is this box, which must be snapshotted first
	from         string           // --from, for the event log
	recipe       *recipe.Recipe
	skipSetup    bool
	ownImage     bool // --image or --from replaces the recipe's image
}

// upOrQuit is runUp for a user who may press Ctrl-C again (see finishOrQuit).
// It calls closeAll once the work is over.
func upOrQuit(ctx context.Context, d upDeps, r upRequest, closeAll func(), repeated func() (<-chan os.Signal, func())) error {
	d.live = &fanout.Live{}
	return finishOrQuit(ctx, d.errOut, d.live, repeated, func() error {
		defer closeAll()
		return runUp(ctx, d, r)
	})
}

// runUp creates the box, records it, sets it up and prints the summary. After an
// interrupt it still removes a sandbox that cannot be used, and pauses a box
// whose setup was cut short.
func runUp(ctx context.Context, d upDeps, r upRequest) error {
	opts := r.opts
	if r.snapshotFrom != nil {
		fmt.Fprintf(d.errOut, "Snapshotting source box %q...\n", r.snapshotFrom.Name)
		snapImageID, err := boxops.SnapshotSource(ctx, d.lc, r.snapshotFrom)
		if err != nil {
			return err
		}
		if w := boxops.SourceWarning(ctx, d.st, r.snapshotFrom.Name, snapImageID); w != "" {
			fmt.Fprintf(d.errOut, "Warning: %s.\n", w)
		}
		opts.Image = snapImageID
	}

	if r.recipe != nil {
		fmt.Fprintf(d.errOut, "Recipe %q (%s): %s\n", r.recipe.Name, r.recipe.Status, r.recipe.StatusNote)
		if r.recipe.Licence != "" && !r.skipSetup {
			fmt.Fprintf(d.errOut, "Licence of recipe %q:\n%s\n", r.recipe.Name, indentLines(r.recipe.Licence, "  "))
		}
		if opts.ImageBuild.IsSet() {
			fmt.Fprintf(d.errOut, "Building the recipe image on Modal if it is not cached (the first build can take a long time; build logs are in the Modal dashboard)...\n")
		} else if r.ownImage {
			fmt.Fprintf(d.errOut, "Using --image/--from instead of the recipe's image.\n")
		}
	}
	for _, note := range types.GPUNotes(opts.GPU) {
		fmt.Fprintf(d.errOut, "Note: %s.\n", note)
	}
	fmt.Fprintf(d.errOut, "Creating box %q (profile=%s, runtime=%s)...\n", opts.Name, opts.Profile, opts.Runtime)

	d.live.Creating(opts.Name)
	defer d.live.Ended(opts.Name)
	box, err := d.lc.Create(ctx, opts)
	if err != nil {
		return err
	}

	detail := fmt.Sprintf("profile=%s runtime=%s sandbox=%s", box.Profile, box.Runtime, box.SandboxID)
	if box.GPU != "" {
		detail += " gpu=" + box.GPU
	}
	if r.from != "" {
		detail += " from=" + r.from
	}
	if r.recipe != nil {
		detail += " recipe=" + r.recipe.Name
	}
	if err := boxops.PersistCreated(ctx, d.st, d.lc, box, detail, d.errOut); err != nil {
		return err
	}

	if r.recipe != nil {
		// Said before setup starts, because live is only read after an interrupt,
		// and that makes provisionRecipe stop the setup and pause the box.
		d.live.Pausing(box.Name)
		if err := provisionRecipe(ctx, d.lc, d.st, box, r.recipe, r.skipSetup, d.errOut); err != nil {
			return err
		}
	}

	renderUpSummary(d.out, box, d.cfg)
	printSandboxWarnings(d.errOut, box)
	if r.recipe != nil {
		renderRecipeSummary(d.out, box, r.recipe, d.cfg, r.skipSetup)
	}
	return nil
}

func parsePortSpecs(specs []string) ([]int, error) { return boxops.ParsePorts(specs) }

func storedSnapshotImage(box *types.Box) string { return boxops.StoredSnapshotImage(box) }

func resolveFromSource(ctx context.Context, from string, st types.Store) (string, *types.Box, error) {
	return boxops.ResolveSource(ctx, from, st)
}

func renderUpSummary(out io.Writer, box *types.Box, cfg *types.Config) {
	proxyURL := proxy.BoxProxyURL(box.Name, cfg)

	fmt.Fprintf(out, "Box %q is ready!\n\n", box.Name)
	fmt.Fprintf(out, "  Name:        %s\n", box.Name)
	fmt.Fprintf(out, "  Sandbox ID:  %s\n", box.SandboxID)
	fmt.Fprintf(out, "  Profile:     %s (%s)\n", box.Profile, box.Runtime)
	if box.GPU != "" {
		fmt.Fprintf(out, "  GPU:         %s\n", formatGPUDetail(box))
	}
	fmt.Fprintf(out, "  Idle auto:   %s ($0/hr when paused)\n", formatDurationShort(box.IdleSecs))
	if len(box.Tags) > 0 {
		fmt.Fprintf(out, "  Tags:        %s\n", formatTagsDetail(box))
	}
	if len(box.Services) > 0 {
		fmt.Fprintf(out, "  Services:    %s\n", strings.Join(box.Services, ", "))
	}
	if len(box.Volumes) > 0 {
		fmt.Fprintf(out, "  Volumes:     %s\n", formatVolumeMounts(box.Volumes))
	}
	if box.RepoURL != "" {
		fmt.Fprintf(out, "  Repo:        %s\n", box.RepoURL)
	}
	fmt.Fprintf(out, "  SSH host:    %s\n", box.SSHHost())
	fmt.Fprintf(out, "  HTTPS/WSS:   %s\n", proxyURL)
	if len(box.ExtraPorts) > 0 {
		fmt.Fprintf(out, "  Previews:\n")
		for _, p := range box.ExtraPorts {
			fmt.Fprintf(out, "    :%d -> %s\n", p, proxy.BoxPortProxyURL(box.Name, p, cfg))
		}
	}
	if box.TunnelURL != "" {
		fmt.Fprintf(out, "  Tunnel URL:  %s\n", box.TunnelURL)
	}
	fmt.Fprintf(out, "\nConnect:\n")
	fmt.Fprintf(out, "  modalbox ssh %s\n", box.Name)
	fmt.Fprintf(out, "  modalbox pair %s\n", box.Name)
}

func formatVolumeMounts(volumes []types.VolumeMount) string {
	parts := make([]string, 0, len(volumes))
	for _, v := range volumes {
		parts = append(parts, fmt.Sprintf("%s:%s", v.Name, v.MountPath))
	}
	return strings.Join(parts, ", ")
}

func formatPortList(ports []int) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		parts = append(parts, strconv.Itoa(p))
	}
	return strings.Join(parts, ", ")
}
