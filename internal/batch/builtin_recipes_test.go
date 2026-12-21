package batch

import (
	"context"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/core"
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
		c, err := prepareCreateOpts(context.Background(), Deps{}, &o, "x")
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
