package batch

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
)

func TestRunOptionsNormalize(t *testing.T) {
	dir := t.TempDir()
	itemsFile := filepath.Join(dir, "items.txt")
	if err := os.WriteFile(itemsFile, []byte("# frames\nf1\n\n  f2  \n#f3\nf4\r\nf5\nf6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, []byte("# nothing\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, "project")
	if err := os.MkdirAll(filepath.Join(project, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := []string{"true"}
	base := func() Options { return Options{Parallel: 4, Command: cmd} }

	cases := []struct {
		name    string
		mut     func(o *Options)
		wantErr string
		check   func(t *testing.T, o Options)
	}{
		{name: "no command", mut: func(o *Options) { o.Command = nil }, wantErr: "needs a command"},
		{name: "defaults", check: func(t *testing.T, o Options) {
			if o.After != "rm" || o.Count != 1 || o.MaxRuntime != time.Hour || o.Profile != "dev" || o.OutputPath != "/home/dev/outputs" ||
				o.Workdir != "/home/dev/workspace" || o.BaseName != "run" || o.mode() != ModePerSandbox {
				t.Errorf("defaults = %+v", o)
			}
		}},
		{name: "gpu implies profile", mut: func(o *Options) { o.GPU = "L4" }, check: func(t *testing.T, o Options) {
			if o.Profile != "gpu" {
				t.Errorf("Profile = %q", o.Profile)
			}
		}},
		{name: "bad after", mut: func(o *Options) { o.After = "nuke" }, wantErr: "--after"},
		{name: "too many", mut: func(o *Options) { o.Count = MaxCount + 1 }, wantErr: "maximum of 16"},
		{name: "retries need items", mut: func(o *Options) { o.Retries = 1 }, wantErr: "--retries needs work items"},
		{name: "timeout not whole seconds", mut: func(o *Options) { o.Timeout = 1500 * time.Millisecond }, wantErr: "whole seconds (got 1.5s)"},
		{name: "negative timeout", mut: func(o *Options) { o.Timeout = -time.Second }, wantErr: "negative"},
		{name: "timeout beyond lifetime", mut: func(o *Options) { o.Timeout = 2 * time.Hour }, wantErr: "longer than --max-runtime"},
		{name: "lifetime too long", mut: func(o *Options) { o.MaxRuntime = 25 * time.Hour }, wantErr: "--max-runtime"},
		{name: "lifetime too short", mut: func(o *Options) { o.MaxRuntime = time.Second }, wantErr: "--max-runtime"},
		{name: "from and image", mut: func(o *Options) { o.From = "base"; o.Image = "ubuntu" }, wantErr: "cannot combine"},
		{name: "items file default workers", mut: func(o *Options) { o.ItemsFile = itemsFile }, check: func(t *testing.T, o Options) {
			if fmt.Sprint(o.items) != "[f1 f2 f4 f5 f6]" || o.Count != DefaultItemWorkers || o.mode() != ModeItems {
				t.Errorf("items=%q count=%d", o.items, o.Count)
			}
		}},
		{name: "items and item flags", mut: func(o *Options) { o.ItemsFile = itemsFile; o.Items = []string{"x y"}; o.Count = 9 }, check: func(t *testing.T, o Options) {
			if len(o.items) != 6 || o.items[5] != "x y" || o.Count != 6 || o.countNote == "" {
				t.Errorf("items=%q count=%d note=%q", o.items, o.Count, o.countNote)
			}
		}},
		{name: "few items", mut: func(o *Options) { o.Items = []string{"a", "b"} }, check: func(t *testing.T, o Options) {
			if o.Count != 2 {
				t.Errorf("Count = %d, want one worker per item", o.Count)
			}
		}},
		{name: "empty items file", mut: func(o *Options) { o.ItemsFile = empty }, wantErr: "has no items"},
		{name: "blank item", mut: func(o *Options) { o.Items = []string{" "} }, wantErr: "--item"},
		{name: "output is home", mut: func(o *Options) { o.OutputPath = "/home/dev" }, wantErr: "directory of its own"},
		{name: "output is root", mut: func(o *Options) { o.OutputPath = "/" }, wantErr: "directory of its own"},
		{name: "output relative", mut: func(o *Options) { o.OutputPath = "out" }, wantErr: "absolute"},
		{name: "output contains workdir", mut: func(o *Options) { o.OutputPath = "/srv/app"; o.Workdir = "/srv/app/src" }, wantErr: "contains the work directory"},
		{name: "output on volume", mut: func(o *Options) { o.Volumes = []string{"cache:/cache"}; o.OutputPath = "/cache/out" }, wantErr: "Modal Volume"},
		{name: "output above volume", mut: func(o *Options) { o.Volumes = []string{"cache:/home/dev/outputs/cache"} }, wantErr: "Modal Volume"},
		{name: "input into output", mut: func(o *Options) { o.Inputs = []string{dir + ":/home/dev/outputs/in"} }, wantErr: "would land in --output"},
		{name: "input holds output", mut: func(o *Options) { o.Inputs = []string{project + ":/srv/p"}; o.OutputPath = "/srv/p/out" }, wantErr: "would put files into --output"},
		{name: "output elsewhere in input", mut: func(o *Options) { o.Inputs = []string{project + ":/srv/p"}; o.OutputPath = "/srv/p/new" }},
		{name: "output is input directory", mut: func(o *Options) { o.OutputPath = DefaultInputDir }, wantErr: "overlaps the input directory"},
		{name: "output in input directory", mut: func(o *Options) { o.OutputPath = DefaultInputDir + "/out" }, wantErr: "overlaps the input directory"},
		{name: "long base name", mut: func(o *Options) { o.BaseName = strings.Repeat("b", 57) }, wantErr: "longer than 63"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := base()
			if tc.mut != nil {
				tc.mut(&o)
			}
			err := o.Normalize()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Normalize() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize() error = %v", err)
			}
			if tc.check != nil {
				tc.check(t, o)
			}
		})
	}
}

func TestParseInput(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "scene.blend")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	parse := func(spec string) (Input, error) {
		o := Options{Inputs: []string{spec}, Command: []string{"true"}}
		if err := o.Normalize(); err != nil {
			return Input{}, err
		}
		return o.inputs[0], nil
	}
	in, err := parse(file)
	if err != nil || in.Remote != "/home/dev/inputs/scene.blend" || in.isDir {
		t.Fatalf("file default = %+v, %v", in, err)
	}
	in, err = parse(dir + ":/data/assets/")
	if err != nil || in.Remote != "/data/assets" || !in.isDir || in.Local != dir {
		t.Fatalf("dir:remote = %+v, %v", in, err)
	}
	// A ':' not followed by an absolute path is part of the local name (C:\data on Windows).
	if _, err := parse(`C:\definitely\missing`); err == nil || !strings.Contains(err.Error(), `C:\definitely\missing`) {
		t.Fatalf("windows-style path should be treated as local: %v", err)
	}
	if _, err := parse(filepath.Join(dir, "missing") + ":/x"); err == nil {
		t.Fatal("missing local input must fail")
	}
}

func TestItemLabel(t *testing.T) {
	for _, tc := range []struct {
		value string
		width int
		want  string
	}{
		{"frame_0001.exr", 3, "item-007-frame_0001.exr"},
		{"../../etc/passwd", 1, "item-7-etc_passwd"},
		{"https://example.com/a b?c=d", 2, "item-07-https_example.com_a_b_c_d"},
		{"///", 1, "item-7"},
		{strings.Repeat("x", 100), 1, "item-7-" + strings.Repeat("x", 40)},
	} {
		if got := itemLabel(&fanout.Item{Index: 7, Value: tc.value}, tc.width); got != tc.want {
			t.Errorf("itemLabel(%q) = %q, want %q", tc.value, got, tc.want)
		}
	}
}

// The recipe's ports lead to its service, which batch sandboxes do not start.
func TestRecipePortsAreNotOpened(t *testing.T) {
	file := filepath.Join(t.TempDir(), "job.toml")
	write := func(service string) {
		text := "name = \"job\"\n[box]\nports = [8188]\n[setup]\ncommands = [\"true\"]\n[service]\ncommand = \"" + service + "\"\nport = 8188\n"
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	normalized := func(ports ...string) *Options {
		o := &Options{Recipe: file, Ports: ports, Command: []string{"true"}}
		if err := o.Normalize(); err != nil {
			t.Fatal(err)
		}
		return o
	}
	write("one")
	if o := normalized(); len(o.create.ExtraPorts) != 0 {
		t.Errorf("ports = %v, want none", o.create.ExtraPorts)
	}
	if o := normalized("9000", "8188"); fmt.Sprint(o.create.ExtraPorts) != "[8188 9000]" {
		t.Errorf("ports = %v, want those of --port", o.create.ExtraPorts)
	}

	// Nor does another service need another setup.
	before := normalized()
	key := snapshotKey(before, before.create, "")
	write("two")
	if after := normalized(); snapshotKey(after, after.create, "") != key {
		t.Error("editing the service changed the snapshot key")
	}
}
