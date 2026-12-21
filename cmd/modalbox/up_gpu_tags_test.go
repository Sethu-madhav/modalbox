package main

import (
	"io"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Every built-in recipe's GPU list must survive as one ranked list.
func TestRecipeGPUListReachesCreateOptsRanked(t *testing.T) {
	rs, err := recipe.Builtins()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		opts := types.CreateOpts{Name: "b", Profile: types.ProfileDev}
		r.Apply(&opts, changedSet())
		resolved, _, err := core.ResolveCreateOpts(opts)
		if err != nil {
			t.Fatalf("%s: %v", r.Name, err)
		}
		if want := strings.Join(r.Box.GPU, ","); resolved.GPU != want || resolved.Profile != types.ProfileGPU {
			t.Errorf("%s: GPU %q profile %s, want %q", r.Name, resolved.GPU, resolved.Profile, want)
		}
	}
}

func TestGPUFlagImpliesGPUProfileWithRecipe(t *testing.T) {
	r := mustRecipe(t, "name=\"d\"\ndescription=\"d\"\nstatus=\"untested\"\nstatus_note=\"n\"\n")
	opts := types.CreateOpts{Name: "b", Profile: types.ProfileDev, GPU: "L4,A10G"}
	r.Apply(&opts, changedSet("gpu"))
	if opts.Profile != types.ProfileGPU || opts.GPU != "L4,A10G" {
		t.Errorf("profile %s gpu %q", opts.Profile, opts.GPU)
	}
}

func TestUpGPUAndTagFlags(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MODALBOX_DIR", t.TempDir())
	cmd := newUpCmd()
	if u := cmd.Flags().Lookup("gpu").Usage; !strings.Contains(u, "L4,A10G,A100") || !strings.Contains(u, "order of preference") {
		t.Errorf("--gpu help does not describe preference lists: %s", u)
	}
	for args, want := range map[string]string{
		"--tag novalue":                         "KEY=VALUE",
		"--tag modalbox=1":                      "reserved",
		"--profile dev --gpu L4":                "only allowed with --profile gpu",
		"--gpu L4,RTX9090":                      `unsupported GPU "RTX9090"`,
		"--recipe comfyui --gpu L4,,A100":       "empty entry",
		"--recipe comfyui --tag modalbox_box=x": "reserved",
	} {
		root := newRootCmd()
		root.SetArgs(append([]string{"up", "b"}, strings.Fields(args)...))
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("up b %s: err = %v, want %q", args, err, want)
		}
	}
}
