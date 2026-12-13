package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/recipe"
)

func newRecipeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "recipe",
		Short: "List, print, and check workload recipes for `modalbox up --recipe`",
		Long: "Recipes are TOML files describing a workload: box shape (profile, GPU preference list, idle, ports, Volumes, Secrets, env), " +
			"image layers built on top of the modalbox layer, setup commands run once as dev, an optional service started by the box's init, " +
			"and a default batch command. Built-in recipes are embedded in the binary; `modalbox recipe show NAME > my.toml` is a starting point for your own.",
	}
	cmd.AddCommand(newRecipeLsCmd(), newRecipeShowCmd(), newRecipeCheckCmd())
	return cmd
}

func newRecipeLsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List built-in recipes",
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
				fmt.Fprintf(out, "%s: ok (%s, %s)\n", a, r.Name, r.Status)
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d recipes invalid", failed, len(args))
			}
			return nil
		},
	}
}

type recipeListEntry struct {
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	StatusNote  string   `json:"status_note"`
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
			Name: r.Name, Status: r.Status, StatusNote: r.StatusNote, Description: r.Description,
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
	fmt.Fprintln(w, "\nUse: modalbox up <box> --recipe <name>    Print one: modalbox recipe show <name>")
	return nil
}
