package batch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Every built-in recipe must be usable by run and prepare as it stands.
func TestBuiltinRecipesNormalize(t *testing.T) {
	rs, err := recipe.Builtins()
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for _, r := range rs {
		o := Options{Recipe: r.Name, Count: 4}
		if err := o.Normalize(); err != nil {
			t.Errorf("%s: %v", r.Name, err)
			continue
		}
		if !o.needsPrepare() || !o.batchCommand || o.OutputPath != r.Batch.OutputDir || o.Workdir != r.Batch.Workdir || o.GPU != r.GPUSpec() {
			t.Errorf("%s: options %+v", r.Name, o)
		}
		if len(o.warnings) != 1 || !strings.Contains(o.warnings[0], "--collect") {
			t.Errorf("%s: warnings %q", r.Name, o.warnings)
		}
		c, err := prepareCreateOpts(context.Background(), Deps{}, &o)
		if err != nil {
			t.Fatal(err)
		}
		key := snapshotKey(&o, c, "")
		c.Name = prepareBoxName(r.Name, key)
		if _, _, err := core.ResolveCreateOpts(c); err != nil {
			t.Errorf("%s: prepare options: %v", r.Name, err)
		}
		if prev := keys[key]; prev != "" {
			t.Errorf("%s and %s share a snapshot key", prev, r.Name)
		}
		keys[key] = r.Name
		if snapshotKey(&o, c, "other") == key {
			t.Errorf("%s: the workspace is not part of the key", r.Name)
		}
	}
}

func TestPrepareBoxNameFits(t *testing.T) {
	name := prepareBoxName(strings.Repeat("r", 63), "0123456789ab")
	if err := types.ValidateBoxName(name); err != nil || !strings.HasSuffix(name, "-0123456789ab") {
		t.Errorf("%q: %v", name, err)
	}
}

// `run --recipe X --input FILE` must put the file where the batch command of X
// looks, and tell the command where that is.
func TestRecipeInputsGoWhereTheCommandLooks(t *testing.T) {
	file := filepath.Join(t.TempDir(), "scene.blend")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(t.TempDir(), "custom.toml")
	if err := os.WriteFile(custom, []byte("name = \"c\"\ndescription = \"d\"\nstatus = \"untested\"\nstatus_note = \"n\"\n"+
		"[batch]\ncommand = \"ls $MODALBOX_INPUT\"\ninput_dir = \"/srv/in/\"\noutput_dir = \"/srv/out\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{custom: "/srv/in"}
	for _, name := range recipe.BuiltinNames() {
		r, err := recipe.Load(name)
		if err != nil {
			t.Fatal(err)
		}
		want[name] = "/home/dev/inputs"
		// Someone may also run the command by hand, without the variable.
		if !strings.Contains(r.Batch.Command, "/home/dev/inputs") || strings.Contains(string(r.Raw), "batch-in") {
			t.Errorf("%s: the command does not default to /home/dev/inputs", name)
		}
	}
	for ref, dir := range want {
		o := Options{Recipe: ref, Inputs: []string{file}, InputFiles: []Input{{Local: file, Remote: "second"}, {Local: file, Remote: "/x/third"}}}
		if err := o.Normalize(); err != nil {
			t.Errorf("%s: %v", ref, err)
			continue
		}
		if o.inputs[0].Remote != dir+"/scene.blend" || o.inputs[1].Remote != dir+"/second" || o.inputs[2].Remote != "/x/third" {
			t.Errorf("%s: inputs %+v", ref, o.inputs)
		}
		r := &runner{opts: o, res: &Result{}}
		if got := r.baseEnv(&Sandbox{Member: &fanout.Member{}})["MODALBOX_INPUT"]; got != dir {
			t.Errorf("%s: MODALBOX_INPUT = %q, want %q", ref, got, dir)
		}
	}
}
