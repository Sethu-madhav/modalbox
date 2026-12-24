package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestRunCommandFindsItsInputs(t *testing.T) {
	scene := filepath.Join(t.TempDir(), "my scene.blend")
	if err := os.WriteFile(scene, []byte("scene\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const inputDir = "input_dir = \"/home/dev/scenes\"\n"
	cat := []string{"/bin/sh", "-c", `cat "$MODALBOX_INPUT/my scene.blend" > "$MODALBOX_OUTPUT/seen"`}
	for name, tc := range map[string]struct {
		toml    string // extra lines of the recipe's [batch]; "-" for no recipe
		command []string
		items   []string
		dir     string
	}{
		"no recipe":        {toml: "-", command: cat, dir: "inputs"},
		"no recipe, items": {toml: "-", command: cat, items: []string{"a", "b"}, dir: "inputs"},
		"recipe":           {dir: "inputs"},
		"recipe input_dir": {toml: inputDir, dir: "scenes"},
		"own command":      {toml: inputDir, command: cat, dir: "scenes"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecipeRunHarness(t)
			h.write(t, strings.Replace(runRecipeTOML, "[batch]\n", "[batch]\n"+strings.TrimPrefix(tc.toml, "-"), 1))
			h.write(t, strings.Replace(readFile(t, h.path), "d={}\n", "d={}\ncat \"$MODALBOX_INPUT/my scene.blend\" > \"$MODALBOX_OUTPUT/seen\"\n", 1))
			collect := t.TempDir()
			o := runOptions{Recipe: h.path, RunID: "r1", Count: 1, Inputs: []string{scene}, CollectDir: collect, Command: tc.command, Items: tc.items}
			if tc.toml == "-" {
				o.Recipe = ""
			}
			if err := runRun(context.Background(), h.deps(), o); err != nil {
				t.Fatalf("%v\n%s", err, h.errOut)
			}
			got, _ := filepath.Glob(filepath.Join(collect, "r1", "*", "seen"))
			if len(got) != max(1, len(tc.items)) || readFile(t, got[0]) != "scene\n" {
				t.Errorf("collected %v", got)
			}
			if p := filepath.Join(h.lc.home("run-r1-0"), tc.dir, "my scene.blend"); readFile(t, p) != "scene\n" {
				t.Errorf("not in %s", p)
			}
		})
	}
}

func TestRunInputDirectoryExistsWithoutInputs(t *testing.T) {
	h := newRunHarness(t)
	err := runRun(context.Background(), h.deps(), runOptions{Count: 1, Command: []string{"/bin/sh", "-c", `cd "$MODALBOX_INPUT" && [ -z "$(ls -A)" ]`}})
	if err != nil {
		t.Errorf("%v\n%s", err, h.errOut)
	}
}

// A collect directory that cannot be made must be noticed before preparing the
// recipe or taking a snapshot costs anything.
func TestRunChecksCollectDirectoryFirst(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h := newRecipeRunHarness(t)
	if err := h.st.CreateBox(context.Background(), forkSourceBox("dev1")); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(o *runOptions){
		"recipe": func(*runOptions) {},
		"box":    func(o *runOptions) { o.Recipe, o.From, o.Command = "", "dev1", []string{"true"} },
	} {
		err := h.run(t, func(o *runOptions) { mut(o); o.CollectDir = filepath.Join(file, "out") })
		if err == nil || !strings.Contains(err.Error(), "create collect directory") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(h.rl.createOpts) != 0 || len(h.rl.snapshots) != 0 {
		t.Errorf("%d sandboxes created, snapshots of %v", len(h.rl.createOpts), h.rl.snapshots)
	}

	// The run directory does not stay behind if the run never starts.
	h.rl.setupCode = 7
	collect := t.TempDir()
	if err := h.run(t, func(o *runOptions) { o.CollectDir = collect }); err == nil {
		t.Error("no error")
	}
	if left, _ := os.ReadDir(collect); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// noSnapshotStore cannot record snapshots.
type noSnapshotStore struct{ types.Store }

func (noSnapshotStore) CreateSnapshot(context.Context, *types.Snapshot) error {
	return errors.New("disk full")
}

func TestRunReportsProblemsOfPreparing(t *testing.T) {
	// The snapshot that was paid for is not on record, but the run goes on.
	h := newRecipeRunHarness(t)
	deps := h.deps()
	deps.Store = noSnapshotStore{h.st}
	err := runRun(context.Background(), deps, runOptions{Recipe: h.path, JSON: true})
	if err == nil || !strings.Contains(err.Error(), "could not be saved in local state") {
		t.Errorf("err = %v", err)
	}
	var res struct {
		OK        bool
		Sandboxes []struct {
			ExitCode *int `json:"exit_code"`
		}
	}
	if err := json.Unmarshal(h.out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.OK || len(res.Sandboxes) != 1 || res.Sandboxes[0].ExitCode == nil || *res.Sandboxes[0].ExitCode != 0 {
		t.Errorf("result = %+v", res)
	}

	// Neither problem may hide the other, or be hidden by an interrupt.
	for name, run := range map[string]func(ctx context.Context, d runDeps, o runOptions) error{"run, interrupted": runRun, "recipe prepare": runRecipePrepare} {
		h = newRecipeRunHarness(t)
		h.rl.termErr = errors.New("modal down")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if name != "recipe prepare" {
			h.rl.duringSnap = cancel
		}
		deps = h.deps()
		deps.Store = noSnapshotStore{h.st}
		err = run(ctx, deps, runOptions{Recipe: h.path})
		for _, want := range []string{"may still be billing", "modalbox rm prep-demo-", "could not be saved in local state"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error lacks %q: %v", name, want, err)
			}
		}
	}
}
