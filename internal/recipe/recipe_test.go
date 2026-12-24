package recipe

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const minimalRecipe = `
name = "demo"
description = "a demo"
status = "untested"
status_note = "never run"
`

const fullRecipe = `
name = "demo"
description = "a demo"
status = "validated"
status_note = "L4, 2026-12-01"

[box]
profile = "gpu"
gpu = ["L4", "A100-80GB"]
idle = "8m"
ports = [8188, 9000]
secrets = ["hf"]
volumes = ["models:/models/"]

[env]
HF_HOME = "/models/hf"

[image]
base = "nvidia/cuda:12.4.1-devel-ubuntu22.04"
commands = ["RUN echo hi", "ENV A=1", "WORKDIR /tmp"]

[setup]
commands = ["echo one", "echo two"]
timeout = "15m"

[service]
command = "exec python -m http.server 8188"
workdir = "/home/dev/app/"
port = 8188

[batch]
command = "echo batch"
output_dir = "/home/dev/out"
`

func TestBuiltinRecipesLoadAndAreUntested(t *testing.T) {
	names := BuiltinNames()
	want := []string{"blender", "comfyui", "hunyuan3d", "trellis"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("BuiltinNames = %v, want %v", names, want)
	}
	rs, err := Builtins()
	if err != nil {
		t.Fatalf("Builtins: %v", err)
	}
	for _, r := range rs {
		if r.Status != StatusUntested {
			t.Errorf("%s: status %q; built-in recipes have not been run on Modal and must say untested", r.Name, r.Status)
		}
		if r.Source != "builtin:"+r.Name || len(r.Raw) == 0 {
			t.Errorf("%s: source %q raw %d bytes", r.Name, r.Source, len(r.Raw))
		}
		if r.Box.Profile != "gpu" || len(r.Box.GPU) == 0 || len(r.VolumeMounts) == 0 {
			t.Errorf("%s: want a gpu profile with GPU choices and a Volume, got %+v", r.Name, r.Box)
		}
		if r.Batch == nil {
			t.Errorf("%s: no [batch]", r.Name)
		}
		if !strings.Contains(string(r.Raw), "Sources") || r.Licence == "" || r.LicenceNote() != r.Licence {
			t.Errorf("%s: recipe must cite its sources and licences (%q)", r.Name, r.Licence)
		}
	}
	for _, name := range []string{"comfyui", "trellis", "hunyuan3d"} {
		r, _ := LoadBuiltin(name)
		if r.Service == nil {
			t.Errorf("%s: interactive recipe without a service", name)
		}
	}
}

func TestParseFullRecipe(t *testing.T) {
	r, err := Parse([]byte(fullRecipe), "test.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.IdleSecs != 480 || r.SetupTimeout != 15*time.Minute {
		t.Errorf("idle %d timeout %s", r.IdleSecs, r.SetupTimeout)
	}
	if len(r.VolumeMounts) != 1 || r.VolumeMounts[0] != (types.VolumeMount{Name: "models", MountPath: "/models"}) {
		t.Errorf("volumes = %+v", r.VolumeMounts)
	}
	if r.Service.Workdir != "/home/dev/app" || r.Batch.Workdir != DefaultWorkdir || r.Batch.OutputDir != "/home/dev/out" || r.Batch.InputDir != "/home/dev/inputs" {
		t.Errorf("service %+v batch %+v", r.Service, r.Batch)
	}
	m, err := Parse([]byte(minimalRecipe), "m.toml")
	if err != nil {
		t.Fatalf("minimal: %v", err)
	}
	if m.Licence != "" || !strings.Contains(m.LicenceNote(), "does not say") {
		t.Errorf("minimal licence: %q, %q", m.Licence, m.LicenceNote())
	}
	if m.Box.Profile != "dev" || m.SetupTimeout != DefaultSetupTimeout || m.HasSetup() {
		t.Errorf("minimal defaults: %+v", m)
	}
}

func TestParseRejectsUnknownKeysByName(t *testing.T) {
	cases := map[string]string{
		"top":    minimalRecipe + "colour = \"red\"\n",
		"nested": minimalRecipe + "[box]\ngpus = [\"L4\"]\n",
		"table":  minimalRecipe + "[sevice]\ncommand = \"x\"\n",
	}
	wantKey := map[string]string{"top": `"colour"`, "nested": `"box.gpus"`, "table": `"sevice"`}
	for name, src := range cases {
		_, err := Parse([]byte(src), "x.toml")
		if err == nil || !errors.Is(err, types.ErrInvalidConfig) {
			t.Fatalf("%s: err = %v, want ErrInvalidConfig", name, err)
		}
		if !strings.Contains(err.Error(), "unknown key "+wantKey[name]) {
			t.Errorf("%s: error %q does not name the key %s", name, err, wantKey[name])
		}
	}
	_, err := Parse([]byte(minimalRecipe+"[box]\nports = [\"8188\"]\n"), "x.toml")
	if err == nil || !strings.Contains(err.Error(), "box.ports") {
		t.Errorf("wrong type: err = %v, want it to name box.ports", err)
	}
}

func TestParseValidatesValuesLikeFlags(t *testing.T) {
	gpuBox := "[box]\nprofile = \"gpu\"\ngpu = [\"L4\"]\n"
	cases := []struct {
		name, src, want string
	}{
		{"bad name", strings.Replace(minimalRecipe, `"demo"`, `"Demo_1"`, 1), "name"},
		{"bad status", strings.Replace(minimalRecipe, `"untested"`, `"works"`, 1), "status"},
		{"unsupported gpu", minimalRecipe + "[box]\nprofile = \"gpu\"\ngpu = [\"L4\", \"RTX9090\"]\n", `gpu "RTX9090"`},
		{"duplicate gpu", minimalRecipe + "[box]\nprofile = \"gpu\"\ngpu = [\"L4\", \"l4\"]\n", "listed twice"},
		{"gpu needs gpu profile", minimalRecipe + "[box]\ngpu = [\"L4\"]\n", "only allowed with --profile gpu"},
		{"gpu profile needs gpu", minimalRecipe + "[box]\nprofile = \"gpu\"\n", "--gpu is required"},
		{"gpu idle too long", minimalRecipe + gpuBox + "idle = \"30m\"\n", "between 300s and 600s"},
		{"bad idle", minimalRecipe + "[box]\nidle = \"soon\"\n", "box.idle"},
		{"bad runtime", minimalRecipe + "[box]\nruntime = \"kvm\"\n", "runtime"},
		{"port range", minimalRecipe + "[box]\nports = [70000]\n", "box.ports"},
		{"bad volume", minimalRecipe + "[box]\nvolumes = [\"models\"]\n", "box.volumes"},
		{"reserved mount", minimalRecipe + "[box]\nvolumes = [\"m:/usr\"]\n", "reserved"},
		{"reserved env", minimalRecipe + "[env]\nMODALBOX_PORT = \"1\"\n", "MODALBOX_"},
		{"bad env key", minimalRecipe + "[env]\n\"A-B\" = \"1\"\n", "A-B"},
		{"im base", minimalRecipe + "[image]\nbase = \"im-123\"\n", "Modal image ID"},
		{"bad base", minimalRecipe + "[image]\nbase = \"ubuntu 24.04\"\n", "image.base"},
		{"copy", minimalRecipe + "[image]\ncommands = [\"COPY . /app\"]\n", "COPY is not allowed"},
		{"user", minimalRecipe + "[image]\ncommands = [\"USER dev\"]\n", "USER is not allowed"},
		{"entrypoint", minimalRecipe + "[image]\ncommands = [\"ENTRYPOINT [\\\"x\\\"]\"]\n", "ENTRYPOINT is not allowed"},
		{"bare instruction", minimalRecipe + "[image]\ncommands = [\"RUN\"]\n", "image.commands[0]"},
		{"empty setup", minimalRecipe + "[setup]\ncommands = [\"echo\", \"  \"]\n", "setup.commands[1]"},
		{"setup timeout", minimalRecipe + "[setup]\ntimeout = \"13h\"\n", "setup.timeout"},
		{"service no command", minimalRecipe + "[box]\nports = [80]\n[service]\nport = 80\n", "service.command"},
		{"service no port", minimalRecipe + "[service]\ncommand = \"x\"\n", "service.port is required"},
		{"service port unlisted", minimalRecipe + "[box]\nports = [80]\n[service]\ncommand = \"x\"\nport = 81\n", "box.ports"},
		{"service relative workdir", minimalRecipe + "[box]\nports = [80]\n[service]\ncommand = \"x\"\nport = 80\nworkdir = \"app\"\n", "service.workdir"},
		{"batch no output", minimalRecipe + "[batch]\ncommand = \"x\"\n", "batch.output_dir"},
		{"batch relative input", minimalRecipe + "[batch]\ncommand = \"x\"\noutput_dir = \"/srv/a\"\ninput_dir = \"in\"\n", "batch.input_dir"},
		{"batch input is output", minimalRecipe + "[batch]\ncommand = \"x\"\noutput_dir = \"/srv/a\"\ninput_dir = \"/srv/b/../a/\"\n", "overlap"},
		{"batch input in output", minimalRecipe + "[batch]\ncommand = \"x\"\noutput_dir = \"/srv/a\"\ninput_dir = \"/srv/a/in\"\n", "overlap"},
		{"batch output in input", minimalRecipe + "[batch]\ncommand = \"x\"\noutput_dir = \"/srv/a/out\"\ninput_dir = \"/srv/a\"\n", "overlap"},
		{"batch output in default input", minimalRecipe + "[batch]\ncommand = \"x\"\noutput_dir = \"/home/dev/inputs/out\"\n", "overlap"},
		{"batch input is root", minimalRecipe + "[batch]\ncommand = \"x\"\noutput_dir = \"/srv/a\"\ninput_dir = \"/\"\n", "overlap"},
		{"batch relative output", minimalRecipe + "[batch]\ncommand = \"x\"\noutput_dir = \"out\"\n", "batch.output_dir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.src), "x.toml")
			if err == nil {
				t.Fatalf("Parse accepted invalid recipe")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadResolvesBuiltinsAndFiles(t *testing.T) {
	if !IsBuiltinRef("comfyui") || IsBuiltinRef("./comfyui") || IsBuiltinRef("my.toml") || IsBuiltinRef(`dir\x`) {
		t.Fatal("IsBuiltinRef misclassifies")
	}
	if r, err := Load(" ComfyUI "); err != nil || r.Name != "comfyui" {
		t.Fatalf("Load builtin: %v", err)
	}
	_, err := Load("nosuch")
	if err == nil || !strings.Contains(err.Error(), "comfyui") || !strings.Contains(err.Error(), "./nosuch.toml") {
		t.Fatalf("unknown builtin error should list built-ins and how to load a file: %v", err)
	}
	p := filepath.Join(t.TempDir(), "demo.toml")
	if err := os.WriteFile(p, []byte(fullRecipe), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Load(p)
	if err != nil || r.Source != p || r.Name != "demo" {
		t.Fatalf("Load file: %v %+v", err, r)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.toml")); err == nil {
		t.Fatal("missing file loaded")
	}
	if _, err := Load(""); err == nil {
		t.Fatal("empty ref loaded")
	}
}

// Status and description are for the list of built-in recipes.
func TestOnlyBuiltinRecipesMustDescribeThemselves(t *testing.T) {
	r, err := Parse([]byte("name = \"my-job\"\n"), "my-job.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Heading(); got != `Recipe "my-job"` {
		t.Errorf("heading = %s", got)
	}

	builtin := minimalRecipe + "licence = \"MIT\"\n"
	for missing, src := range map[string]string{
		"":              builtin,
		"declares name": strings.Replace(builtin, `"demo"`, `"other"`, 1),
		"description":   strings.Replace(builtin, `"a demo"`, `" "`, 1),
		"status":        strings.Replace(builtin, `"untested"`, `""`, 1),
		"status_note":   strings.Replace(builtin, `"never run"`, `" "`, 1),
		"licence":       minimalRecipe,
	} {
		r, err := Parse([]byte(src), "builtin:demo")
		if err != nil {
			t.Fatalf("%s: %v", missing, err)
		}
		err = r.validateBuiltin("demo")
		if missing == "" && err != nil || missing != "" && (err == nil || !strings.Contains(err.Error(), missing)) {
			t.Errorf("without %q: err = %v", missing, err)
		}
	}
}

func TestHeading(t *testing.T) {
	for want, r := range map[string]Recipe{
		`Recipe "a" (untested): not run`: {Name: "a", Status: "untested", StatusNote: "not run"},
		`Recipe "a" (validated)`:         {Name: "a", Status: "validated"},
		`Recipe "a": slow`:               {Name: "a", StatusNote: " slow "},
	} {
		if got := r.Heading(); got != want {
			t.Errorf("heading = %s, want %s", got, want)
		}
	}
}
