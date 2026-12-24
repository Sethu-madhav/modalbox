package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newRecipeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "recipe",
		Short: "List, print, check, and prepare workload recipes for `modalbox up` and `modalbox run`",
		Long: "Recipes are TOML files describing a workload: box shape (profile, GPU preference list, idle, ports, Volumes, Secrets, env), " +
			"image layers built on top of the modalbox layer, setup commands run once as dev, an optional service started by the box's init, " +
			"and a default batch command for `modalbox run --recipe`. Built-in recipes are embedded in the binary; `modalbox recipe show NAME > my.toml` is a starting point for your own.",
	}
	cmd.AddCommand(newRecipeLsCmd(), newRecipeShowCmd(), newRecipeCheckCmd(), newRecipePrepareCmd())
	return cmd
}

func newRecipeLsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List built-in recipes and their licences",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rs, err := recipe.Builtins()
			if err != nil {
				return err
			}
			return renderRecipeList(cmd.OutOrStdout(), rs, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print as JSON")
	return cmd
}

func newRecipeShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <name|path>",
		Short: "Print a recipe's TOML exactly as `up --recipe` reads it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := recipe.Load(args[0])
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(r.Raw)
			return err
		},
	}
}

func newRecipeCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check <name|path>...",
		Short: "Validate recipes without contacting Modal",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			var failed int
			for _, a := range args {
				r, err := recipe.Load(a)
				if err != nil {
					failed++
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", a, err)
					continue
				}
				status := ""
				if r.Status != "" {
					status = ", " + r.Status
				}
				fmt.Fprintf(out, "%s: ok (%s%s)\n", a, r.Name, status)
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d recipes invalid", failed, len(args))
			}
			return nil
		},
	}
}

func newRecipePrepareCmd() *cobra.Command {
	var opts batch.Options
	cmd := &cobra.Command{
		Use:   "prepare <name|path>",
		Short: "Run a recipe's setup once and save the result as a snapshot for `modalbox run --recipe`",
		Long: "Creates one sandbox, runs the recipe's setup in it, saves a snapshot, and removes the sandbox. `modalbox run --recipe` does " +
			"this by itself when there is no usable snapshot; use this command to do it ahead of time or to replace a snapshot (--rebuild). " +
			"The command says what it will cost at most before it creates anything, and does nothing if a usable snapshot exists.\n\n" +
			"The snapshot is recorded in this machine's local state, so another machine prepares its own. It stays on Modal until you " +
			"delete it with `modalbox snapshot rm`; a replaced one is kept under another ID until then. `modalbox run` finds it when the recipe and the options below are the same: a " +
			"different --profile, --image, --from, --volume, or a different value for one of the recipe's [env] keys means a separate " +
			"snapshot; --gpu, --secret, --tag and other --env-file keys do not.\n\n" +
			"If setup fails or you press Ctrl-C, nothing is saved and the sandbox is removed. Press Ctrl-C again to see what is still going on, and once more to exit without waiting. To look into a failure, `modalbox up NAME --recipe X` keeps the box, paused.",
		Args: cobra.ExactArgs(1),
	}
	var tagSpecs []string
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		opts.Recipe = args[0]
		tags, err := core.ParseTagAssignments(tagSpecs)
		if err != nil {
			return err
		}
		opts.Tags = tags
		if err := opts.CheckPrepare(); err != nil {
			return err
		}
		deps, closeDeps, err := openBatchDeps(cmd, "recipe prepare")
		if err != nil {
			return err
		}
		return recipePrepareOrQuit(cmd.Context(), deps, opts, closeDeps, repeatedSignals)
	}
	f := cmd.Flags()
	f.BoolVar(&opts.Rebuild, "rebuild", false, "Prepare again even if a usable snapshot exists, and replace it")
	f.StringVarP(&opts.Profile, "profile", "p", "", "Machine profile instead of the recipe's: dev, lite, or gpu")
	f.StringVar(&opts.GPU, "gpu", "", types.GPUHelp+"; replaces the recipe's list")
	f.StringVar(&opts.Image, "image", "", "Container image ref or Modal image ID (im-...) to run setup on, instead of the recipe's image")
	f.StringVar(&opts.From, "from", "", "Saved snapshot, paused box, or Modal image ID (im-...) to run setup on, instead of the recipe's image")
	f.StringArrayVar(&opts.Volumes, "volume", nil, "Mount a Modal Volume as <name>:</abs/path> (repeatable); replaces the recipe's volume at the same path")
	f.StringArrayVar(&opts.Secrets, "secret", nil, "Modal named secret to attach during setup (repeatable)")
	f.StringVar(&opts.EnvFile, "env-file", "", "Path to a .env file whose variables setup sees; they are removed again before the snapshot")
	f.StringArrayVar(&tagSpecs, "tag", nil, tagFlagHelp)
	f.BoolVar(&opts.JSON, "json", false, "Print the result as JSON on stdout (setup output and progress go to stderr)")
	return cmd
}

// recipePrepareOrQuit is runRecipePrepare for a user who may press Ctrl-C again
// (see finishOrQuit). It calls closeAll once the work is over.
func recipePrepareOrQuit(ctx context.Context, deps runDeps, opts runOptions, closeAll func(), repeated func() (<-chan os.Signal, func())) error {
	deps.Live = &fanout.Live{}
	return finishOrQuit(ctx, deps.ErrOut, deps.Live, repeated, func() error {
		defer closeAll()
		return runRecipePrepare(ctx, deps, opts)
	})
}

func runRecipePrepare(ctx context.Context, deps runDeps, opts runOptions) error {
	p, err := batch.Prepare(ctx, deps, opts)
	if p == nil {
		return err
	}
	if opts.JSON {
		if jerr := printJSON(deps.Out, p); jerr != nil {
			return jerr
		}
		return err
	}
	if p.SaveError != "" {
		return err
	}
	fmt.Fprintf(deps.Out, "Recipe %s is prepared: snapshot %s (%s).\n", p.Name, p.SnapshotID, p.ImageID)
	if p.UsableUntil != nil {
		fmt.Fprintf(deps.Out, "It will be prepared again after %s, because Modal then deletes the image.\n", p.UsableUntil.Local().Format("2006-01-02"))
	}
	fmt.Fprintf(deps.Out, "Use it: modalbox run --recipe %s\n", opts.Recipe)
	if p.Estimate != nil {
		renderCost(deps.Out, *p.Estimate, p.BilledCostCommand, p.BilledCostNote)
	}
	return err
}

func indentLines(text, indent string) string {
	return indent + strings.ReplaceAll(text, "\n", "\n"+indent)
}

type recipeListEntry struct {
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	StatusNote  string   `json:"status_note"`
	Licence     string   `json:"licence"`
	Description string   `json:"description"`
	Profile     string   `json:"profile"`
	GPU         []string `json:"gpu,omitempty"`
	Ports       []int    `json:"ports,omitempty"`
	Service     bool     `json:"service"`
	Batch       bool     `json:"batch"`
}

func renderRecipeList(w io.Writer, rs []*recipe.Recipe, asJSON bool) error {
	entries := make([]recipeListEntry, 0, len(rs))
	for _, r := range rs {
		entries = append(entries, recipeListEntry{
			Name: r.Name, Status: r.Status, StatusNote: r.StatusNote, Licence: r.LicenceNote(), Description: r.Description,
			Profile: r.Box.Profile, GPU: r.Box.GPU, Ports: r.Box.Ports,
			Service: r.Service != nil, Batch: r.Batch != nil,
		})
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(entries)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATUS\tPROFILE\tGPU\tDESCRIPTION")
	for _, e := range entries {
		gpu := strings.Join(e.GPU, ",")
		if gpu == "" {
			gpu = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Name, e.Status, e.Profile, gpu, e.Description)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(w, "\nLicences (read them before you use a recipe):")
	for _, e := range entries {
		fmt.Fprintf(w, "  %s:\n%s\n", e.Name, indentLines(e.Licence, "    "))
	}
	fmt.Fprintln(w, "\nUse: modalbox up <box> --recipe <name>, or modalbox run --recipe <name>    Print one: modalbox recipe show <name>")
	return nil
}
