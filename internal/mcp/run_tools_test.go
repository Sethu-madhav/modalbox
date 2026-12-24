package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func (h *runHarness) requireNothingCreated(t *testing.T) {
	t.Helper()
	if h.created() != 0 || len(h.srv.runs.list()) != 0 {
		t.Errorf("%d sandboxes created, %d runs started", h.created(), len(h.srv.runs.list()))
	}
	h.st.mu.Lock()
	defer h.st.mu.Unlock()
	if len(h.st.boxes)+len(h.st.snapshots)+len(h.st.events) != 0 {
		t.Error("local state was changed")
	}
}

func TestRunDryRun(t *testing.T) {
	h := newRunHarness(t)
	collect := filepath.Join(h.dir, "new", "out")
	p := h.mustCall(t, toolNameRun, map[string]any{"dry_run": true, "command": "user-command", "count": 4, "gpu": "l4,a10g", "max_runtime_secs": 1800, "collect_dir": collect})
	rate := types.EstimateHourlyRate(&types.Box{Status: types.StatusRunning, Profile: types.ProfileGPU, GPU: "A10G"})
	if p["dry_run"] != true || p["run_id"] != nil || p["profile"] != "gpu" || p["gpu"] != "L4,A10G" || p["sandboxes"] != 4.0 || p["max_runtime_secs"] != 1800.0 {
		t.Errorf("plan = %v", p)
	}
	if hourly := p["est_hourly_usd"].(float64); math.Abs(hourly-4*rate) > 1e-9 || math.Abs(p["est_usd_if_all_reach_max_runtime"].(float64)-2*rate) > 1e-9 || p["est_is_upper_bound"] != true {
		t.Errorf("estimate = %v (rate %v)", p, rate)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "new")); !os.IsNotExist(err) {
		t.Errorf("a dry run created the collect directory (%v)", err)
	}
	h.requireNothingCreated(t)

	for name, args := range map[string]map[string]any{
		"misspelled dry_run": {"dryrun": true, "command": "user-command"},
		"dry_run as text":    {"dry_run": "true", "command": "user-command"},
		"no command":         {"count": 1},
		"too many":           {"command": "user-command", "count": 17},
		"zero":               {"command": "user-command", "count": 0},
		"empty items":        {"command": "user-command", "items": []string{}},
		"bad GPU":            {"command": "user-command", "gpu": "L4,V100"},
		"huge runtime":       {"command": "user-command", "max_runtime_secs": 1 << 40},
		"reserved tag":       {"command": "user-command", "tags": map[string]string{"modalbox_run": "x"}},
		"unknown source":     {"command": "user-command", "from": "nope"},
	} {
		if _, errText := h.call(t, toolNameRun, args); errText == "" {
			t.Errorf("%s: accepted", name)
		}
	}
	h.requireNothingCreated(t)
}

// The plan must agree with what a run then does: prepare first, reuse after.
func TestRunDryRunReportsRecipePreparation(t *testing.T) {
	h := newRunHarness(t)
	args := map[string]any{"recipe": "blender", "command": []string{"user-command"}, "collect_dir": h.dir}
	prepare := func(extra string, value any) map[string]any {
		t.Helper()
		a := map[string]any{"dry_run": true}
		for k, v := range args {
			a[k] = v
		}
		if extra != "" {
			a[extra] = value
		}
		p := h.mustCall(t, toolNameRun, a)
		if r := p["recipe"].(map[string]any); r["status"] != "untested" || !strings.Contains(r["licence"].(string), "GPL") {
			t.Errorf("recipe = %v", r)
		}
		prep, _ := p["prepare"].(map[string]any)
		return prep
	}
	prep := prepare("", nil)
	detail := prep["detail"].(string)
	if prep["needed"] != true || !strings.Contains(detail, "up to ~$") || strings.Contains(detail, "creating") || strings.Contains(detail, "Not yet brought up") {
		t.Errorf("before: %v", prep)
	}
	h.requireNothingCreated(t)

	close(h.release)
	id := h.start(t, args)
	st := h.waitDone(t, id)
	if st["state"] != runSucceeded || len(st["sandboxes"].([]any)) != 2 {
		t.Fatalf("status = %v", st)
	}
	created := h.created()
	if prep := prepare("", nil); prep["needed"] != false || !strings.Contains(prep["detail"].(string), "recipe-blender-") {
		t.Errorf("after: %v", prep)
	}
	if prep := prepare("rebuild", true); prep["needed"] != true {
		t.Errorf("rebuild: %v", prep)
	}
	if prep := prepare("skip_setup", true); prep != nil {
		t.Errorf("skip_setup: %v", prep)
	}
	if h.created() != created {
		t.Error("a dry run created a sandbox")
	}
}

func TestRunWithoutCredentialsOrOnHubClient(t *testing.T) {
	h := newRunHarness(t)
	h.srv.runs.cfg.Deps.Lifecycle = nil
	if _, errText := h.call(t, toolNameRun, map[string]any{"command": "x"}); !strings.Contains(errText, "credentials") {
		t.Errorf("error = %q", errText)
	}
	h.srv.runs.cfg.Unavailable = os.ErrPermission
	if _, errText := h.call(t, toolNameRun, map[string]any{"command": "x"}); errText != os.ErrPermission.Error() {
		t.Errorf("error = %q", errText)
	}
}

func TestRunLocalPathRules(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	h := newRunHarness(t)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(p string) string {
		t.Helper()
		if err := os.WriteFile(p, []byte("KEY=value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	secret := write(filepath.Join(outside, "secret"))
	secretRecipe := write(filepath.Join(outside, "r.toml"))
	inside := write(filepath.Join(h.dir, "in.txt"))
	link := filepath.Join(h.dir, "link")
	dirLink := filepath.Join(h.dir, "dirlink")
	dangling := filepath.Join(h.dir, "dangling")
	for from, to := range map[string]string{link: secret, dirLink: outside, dangling: filepath.Join(outside, "nothing")} {
		if err := os.Symlink(to, from); err != nil {
			t.Fatal(err)
		}
	}
	input := func(local, remote string) map[string]any {
		return map[string]any{"inputs": []map[string]any{{"local": local, "remote": remote}}}
	}

	for name, tc := range map[string]struct {
		args map[string]any
		want string // "" for accepted
	}{
		"input inside":                {input(inside, ""), ""},
		"input directory":             {input(h.dir, "/home/dev/in"), ""},
		"input outside":               {input(secret, ""), "outside the directories"},
		"input relative":              {input("in.txt", ""), "absolute"},
		"input ~":                     {input("~/in.txt", ""), "absolute"},
		"input with ..":               {input(h.dir+"/../"+filepath.Base(outside)+"/secret", ""), "outside the directories"},
		"input through file symlink":  {input(link, ""), "outside the directories"},
		"input through dir symlink":   {input(filepath.Join(dirLink, "secret"), ""), "outside the directories"},
		"input missing":               {input(filepath.Join(h.dir, "nope"), ""), "no such file"},
		"input missing outside":       {input(filepath.Join(outside, "nope"), ""), "outside the directories"},
		"input remote smuggles local": {input(inside, "/x:/home/dev/y"), "colon"},
		"input remote relative":       {input(inside, "y"), "must be absolute"},
		"env_file inside":             {map[string]any{"env_file": inside}, ""},
		"env_file outside":            {map[string]any{"env_file": secret}, "outside the directories"},
		"env_file directory":          {map[string]any{"env_file": h.dir}, "not a regular file"},
		"recipe outside":              {map[string]any{"recipe": secretRecipe}, "outside the directories"},
		"recipe not toml":             {map[string]any{"recipe": inside}, ".toml"},
		"recipe relative":             {map[string]any{"recipe": "./r.toml"}, "absolute"},
		"collect inside, new":         {map[string]any{"collect_dir": filepath.Join(h.dir, "a", "b")}, ""},
		"collect outside":             {map[string]any{"collect_dir": filepath.Join(outside, "a")}, "outside the directories"},
		"collect through symlink":     {map[string]any{"collect_dir": filepath.Join(dirLink, "a")}, "outside the directories"},
		"collect through dangling":    {map[string]any{"collect_dir": filepath.Join(dangling, "a")}, "no such file"},
		"collect on a file":           {map[string]any{"collect_dir": inside}, "not a directory"},
		"collect relative":            {map[string]any{"collect_dir": "out"}, "absolute"},
	} {
		tc.args["command"], tc.args["dry_run"] = "user-command", true
		_, errText := h.call(t, toolNameRun, tc.args)
		if (tc.want == "") != (errText == "") || !strings.Contains(errText, tc.want) {
			t.Errorf("%s: error %q, want %q", name, errText, tc.want)
		}
	}

	h.srv.runs.paths.dirs = nil
	args := input(inside, "")
	args["command"], args["dry_run"] = "user-command", true
	if _, errText := h.call(t, toolNameRun, args); !strings.Contains(errText, "--allow-dir") {
		t.Errorf("no allowed directory: %q", errText)
	}
}

// A run never writes into a directory that already exists.
func TestRunCollectAvoidsExistingRunDirectory(t *testing.T) {
	h := newRunHarness(t)
	close(h.release)
	if err := os.Mkdir(filepath.Join(h.dir, "taken"), 0o755); err != nil {
		t.Fatal(err)
	}
	ids := []string{"taken", "free"}
	h.srv.runs.cfg.Deps.NewRunID = func() (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}
	if id := h.start(t, map[string]any{"collect_dir": h.dir}); id != "free" {
		t.Errorf("run id = %q", id)
	}
	h.waitDone(t, "free")
	if entries, _ := os.ReadDir(filepath.Join(h.dir, "taken")); len(entries) != 0 {
		t.Errorf("wrote into an existing directory: %v", entries)
	}
}

func TestResolveAllowedDirs(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	project := filepath.Join(home, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for dir, want := range map[string]string{project: project, home: "", base: "", filepath.VolumeName(base) + string(filepath.Separator): ""} {
		t.Chdir(dir)
		got, err := ResolveAllowedDirs(nil)
		if err != nil || strings.Join(got, "|") != want {
			t.Errorf("started in %s: %v, %v; want %q", dir, got, err, want)
		}
	}
	if got, err := ResolveAllowedDirs([]string{home}); err != nil || len(got) != 1 || got[0] != home {
		t.Errorf("explicit home = %v, %v", got, err)
	}
	if _, err := ResolveAllowedDirs([]string{filepath.Join(home, "nope")}); err == nil {
		t.Error("a missing --allow-dir was accepted")
	}
	t.Chdir(base)
}

func TestRecipesTool(t *testing.T) {
	h := newRunHarness(t)
	res := h.srv.callTool(context.Background(), toolNameRecipes, nil)
	var infos []recipeInfo
	if err := json.Unmarshal([]byte(res.Content[0].Text), &infos); err != nil {
		t.Fatalf("%s: %v", res.Content[0].Text, err)
	}
	wantLicence := map[string]string{"blender": "GPL", "comfyui": "FLUX.1 [dev] is non-commercial", "hunyuan3d": "European Union", "trellis": "Treat this recipe as non-commercial"}
	seen := 0
	for _, r := range infos {
		if want, ok := wantLicence[r.Name]; ok {
			seen++
			if !strings.Contains(r.Licence, want) {
				t.Errorf("%s: licence = %q", r.Name, r.Licence)
			}
		}
		if r.Status == "" || r.StatusNote == "" || strings.Contains(r.Licence, "does not say") || r.TOML != "" {
			t.Errorf("recipe = %+v", r)
		}
	}
	if seen != len(wantLicence) {
		t.Errorf("recipes = %+v", infos)
	}
	if got := h.mustCall(t, toolNameRecipes, map[string]any{"name": "blender"}); !strings.Contains(got["toml"].(string), "[batch]") {
		t.Errorf("no recipe file in %v", got)
	}
	for _, name := range []string{"nope", "./blender.toml", "/etc/passwd"} {
		if _, errText := h.call(t, toolNameRecipes, map[string]any{"name": name}); errText == "" {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestCreateReportsUpperBoundEstimate(t *testing.T) {
	h := newRunHarness(t)
	for gpu, want := range map[string]any{"L4,A100": true, "L4": nil} {
		got := h.mustCall(t, "modalbox_create", map[string]any{"name": "b" + strings.ToLower(gpu[len(gpu)-1:]), "profile": "gpu", "gpu": gpu})
		if got["estimated_hourly_usd_is_upper_bound"] != want {
			t.Errorf("%s: %v", gpu, got)
		}
	}
}

func TestRunToolsAreListedWithBillingNotice(t *testing.T) {
	h := newRunHarness(t)
	resp, _ := h.srv.HandleRequest(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	var got struct{ Result toolsListResult }
	if err := json.Unmarshal(resp, &got); err != nil {
		t.Fatal(err)
	}
	found := map[string]toolDefinition{}
	for _, d := range got.Result.Tools {
		found[d.Name] = d
	}
	for _, name := range []string{toolNameRecipes, toolNameRun, toolNameRunStatus, toolNameRunCancel} {
		if found[name].InputSchema["additionalProperties"] != false {
			t.Errorf("%s: missing or lax schema", name)
		}
	}
	d := found[toolNameRun].Description
	for _, want := range []string{"billed", "dry_run", "client disconnects", "absolute", h.dir} {
		if !strings.Contains(d, want) {
			t.Errorf("description of modalbox_run does not mention %q", want)
		}
	}
	// Every argument the server understands is described, and vice versa.
	props := found[toolNameRun].InputSchema["properties"].(map[string]any)
	raw, _ := json.Marshal(runArgs{Command: json.RawMessage(`"x"`)})
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	for name := range fields {
		if props[name] == nil {
			t.Errorf("argument %s is not described", name)
		}
		delete(props, name)
	}
	if len(props) != 0 {
		t.Errorf("described but not understood: %v", props)
	}
}

// The recipe decides where an input without a remote path goes, and a recipe
// that cannot be read is an error, not a reason to guess.
func TestRunInputsFollowTheRecipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	h := newRunHarness(t)
	close(h.release)
	file, link, toml := filepath.Join(h.dir, "a:b.png"), filepath.Join(h.dir, "link.png"), filepath.Join(h.dir, "r.toml")
	write := func(p, text string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(file, "x")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	recipe := "name = \"r\"\ndescription = \"d\"\nstatus = \"untested\"\nstatus_note = \"n\"\n" +
		"[batch]\ncommand = \"user-command\"\noutput_dir = \"/srv/out\"\ninput_dir = \"/srv/in\"\n"
	write(toml, recipe)
	var mu sync.Mutex
	var uploads []string
	var env string
	exec := h.lc.execStreamF
	h.lc.execStreamF = func(ctx context.Context, box *types.Box, cmd []string, opts *types.ExecOpts) (*types.ExecPipes, error) {
		mu.Lock()
		if i := slices.Index(cmd, "modalbox-run-input"); i >= 0 {
			uploads = append(uploads, cmd[i+1])
		}
		if opts != nil && opts.Env["MODALBOX_INPUT"] != "" {
			env = opts.Env["MODALBOX_INPUT"]
		}
		mu.Unlock()
		return exec(ctx, box, cmd, opts)
	}
	args := map[string]any{"recipe": toml, "count": 1, "inputs": []map[string]any{{"local": link}, {"local": file, "remote": "/srv/other/x"}}}
	id := h.start(t, args)
	if st := h.waitDone(t, id); st["state"] != runSucceeded {
		t.Fatalf("status = %v", st)
	}
	if fmt.Sprint(uploads) != "[/srv/in /srv/other]" || env != "/srv/in" {
		t.Errorf("uploads to %v, MODALBOX_INPUT %q", uploads, env)
	}

	write(toml, recipe+"input_dri = \"/x\"\n")
	args["dry_run"] = true
	if _, errText := h.call(t, toolNameRun, args); !strings.Contains(errText, "input_dri") {
		t.Errorf("broken recipe: %q", errText)
	}
}
