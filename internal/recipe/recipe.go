// Package recipe loads and validates workload recipes: TOML files that
// describe everything `modalbox up --recipe` needs to bring a workload up in
// one command (box shape, image layers, one-time setup, an optional
// long-running service) and the default batch job a later `modalbox run
// --recipe` uses.
//
// Loading is strict: unknown keys are errors that name the key, and every
// value is checked with the same rules the equivalent `modalbox up` flag uses
// (core.ResolveCreateOpts for profile, GPU, idle, ports, volumes and env).
package recipe

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
	"github.com/Sethu-madhav/modalbox/recipes"
)

// Status values. A built-in recipe is "untested" until someone has brought it up
// on Modal and recorded where and when in StatusNote. Other recipes need neither.
const (
	StatusUntested  = "untested"
	StatusValidated = "validated"
)

// Defaults and limits.
const (
	DefaultSetupTimeout = 60 * time.Minute
	// MaxSetupTimeout stays well inside the 24h sandbox session limit.
	MaxSetupTimeout = 12 * time.Hour
	// DefaultWorkdir is where setup, the service and the batch command run
	// unless the recipe says otherwise.
	DefaultWorkdir = "/home/dev"
	maxFileBytes   = 256 << 10
)

// Recipe is a parsed and validated recipe file.
type Recipe struct {
	Name        string            `toml:"name"`
	Description string            `toml:"description"`
	Status      string            `toml:"status"`
	StatusNote  string            `toml:"status_note"`
	Licence     string            `toml:"licence"`
	Box         Box               `toml:"box"`
	Env         map[string]string `toml:"env"`
	Image       Image             `toml:"image"`
	Setup       Setup             `toml:"setup"`
	Service     *Service          `toml:"service"`
	Batch       *Batch            `toml:"batch"`

	// Source is "builtin:<name>" or the file path the recipe was read from.
	Source string `toml:"-"`
	// Raw is the recipe file exactly as read.
	Raw []byte `toml:"-"`
	// IdleSecs is Box.Idle parsed (0 = profile default).
	IdleSecs int `toml:"-"`
	// VolumeMounts is Box.Volumes parsed.
	VolumeMounts []types.VolumeMount `toml:"-"`
	// SetupTimeout is Setup.Timeout parsed (DefaultSetupTimeout if unset).
	SetupTimeout time.Duration `toml:"-"`
}

// Box describes the sandbox, mirroring `modalbox up` flags.
type Box struct {
	Profile string `toml:"profile"`
	Runtime string `toml:"runtime"`
	// GPU is an ordered preference list, sent to Modal as one ranked list
	// (see GPUSpec).
	GPU     []string `toml:"gpu"`
	Idle    string   `toml:"idle"`
	Ports   []int    `toml:"ports"`
	Secrets []string `toml:"secrets"`
	// Volumes are "<modal-volume-name>:</abs/mount/path>", as for --volume.
	Volumes []string `toml:"volumes"`
}

// Image layers Dockerfile commands on top of the modalbox layer.
type Image struct {
	// Base is a registry image (default ubuntu:24.04). It must be Ubuntu
	// 22.04 or 24.04 based; the build checks /etc/os-release.
	Base string `toml:"base"`
	// Commands are RUN, ENV or WORKDIR instructions, each built and cached
	// as its own layer after the modalbox layer.
	Commands []string `toml:"commands"`
}

// Setup runs once, after the first boot, as dev in a login shell.
type Setup struct {
	Commands []string `toml:"commands"`
	Timeout  string   `toml:"timeout"`
}

// Service is a long-running process started by the box's PID 1
// (modalbox-init) after setup succeeds, and again after every wake.
type Service struct {
	Command string `toml:"command"`
	Workdir string `toml:"workdir"`
	Port    int    `toml:"port"`
}

// Batch is the default non-interactive job for `modalbox run --recipe`.
//
// Command is a bash script run as dev. It writes its results to
// $MODALBOX_OUTPUT. It can be run on several sandboxes at once: with
// MODALBOX_ITEM set it should process that one item, otherwise its share of
// the work given by MODALBOX_RUN_INDEX (from 0) and MODALBOX_RUN_COUNT.
type Batch struct {
	Command string `toml:"command"`
	Workdir string `toml:"workdir"`
	// InputDir is MODALBOX_INPUT, where `modalbox run --input LOCAL` puts
	// files (default fanout.DefaultInputDir). It must not overlap OutputDir.
	InputDir string `toml:"input_dir"`
	// OutputDir is the default MODALBOX_OUTPUT. As with `run --output`,
	// modalbox owns the directory and empties it before the command runs, so
	// it must be on the sandbox's own disk, not on a Volume
	// (fanout.ValidateOutputDir).
	OutputDir string `toml:"output_dir"`
}

// Heading introduces the recipe in progress output: its name, and its status and
// status note as far as it has them.
func (r *Recipe) Heading() string {
	s := fmt.Sprintf("Recipe %q", r.Name)
	if r.Status != "" {
		s += " (" + r.Status + ")"
	}
	if note := strings.TrimSpace(r.StatusNote); note != "" {
		s += ": " + note
	}
	return s
}

// LicenceNote returns Licence, which says under what licences the recipe's
// software and models may be used. Only built-in recipes must have one; for a
// recipe without it, the note says that.
func (r *Recipe) LicenceNote() string {
	if r.Licence == "" {
		return "The recipe does not say. Check the licences of what it installs."
	}
	return r.Licence
}

// IsBuiltinRef reports whether ref names a built-in recipe rather than a
// file: built-in names contain no path separator and no .toml suffix. Use
// ./name to load a local file called name.
func IsBuiltinRef(ref string) bool {
	ref = strings.TrimSpace(ref)
	return !strings.ContainsAny(ref, `/\`) && !strings.HasSuffix(strings.ToLower(ref), ".toml")
}

// Load resolves ref as a built-in recipe name or a file path (see
// IsBuiltinRef) and returns the validated recipe.
func Load(ref string) (*Recipe, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("%w: recipe name or path is empty", types.ErrInvalidConfig)
	}
	if IsBuiltinRef(ref) {
		return LoadBuiltin(ref)
	}
	return LoadFile(ref)
}

// LoadFile reads and validates the recipe file at p.
func LoadFile(p string) (*Recipe, error) {
	info, err := os.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("read recipe %s: %w", p, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%w: recipe %s is a directory", types.ErrInvalidConfig, p)
	}
	if info.Size() > maxFileBytes {
		return nil, fmt.Errorf("%w: recipe %s is larger than %d KiB", types.ErrInvalidConfig, p, maxFileBytes>>10)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("read recipe %s: %w", p, err)
	}
	return Parse(data, p)
}

// LoadBuiltin returns the built-in recipe called name.
func LoadBuiltin(name string) (*Recipe, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	data, err := fs.ReadFile(recipes.FS, name+".toml")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: no built-in recipe %q (built-in: %s; use a path such as ./%s.toml for a file)",
				types.ErrInvalidConfig, name, strings.Join(BuiltinNames(), ", "), name)
		}
		return nil, err
	}
	r, err := Parse(data, "builtin:"+name)
	if err != nil {
		return nil, err
	}
	if err := r.validateBuiltin(name); err != nil {
		return nil, err
	}
	return r, nil
}

// validateBuiltin checks what only the built-in recipe in file name.toml has to
// say about itself.
func (r *Recipe) validateBuiltin(name string) error {
	if r.Name != name {
		return invalid("built-in recipe file %s.toml declares name %q", name, r.Name)
	}
	if strings.TrimSpace(r.Description) == "" {
		return invalid("built-in recipe %s has no description", name)
	}
	if r.Status == "" {
		return invalid("built-in recipe %s has no status (%q or %q)", name, StatusUntested, StatusValidated)
	}
	if strings.TrimSpace(r.StatusNote) == "" {
		return invalid("built-in recipe %s has no status_note: say on what GPU and when the recipe was last brought up, or that it has not been", name)
	}
	if r.Licence == "" {
		return invalid("built-in recipe %s has no licence", name)
	}
	return nil
}

// BuiltinNames lists the built-in recipes, sorted.
func BuiltinNames() []string {
	entries, err := fs.ReadDir(recipes.FS, ".")
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".toml") {
			names = append(names, strings.TrimSuffix(e.Name(), ".toml"))
		}
	}
	sort.Strings(names)
	return names
}

// Builtins loads every built-in recipe.
func Builtins() ([]*Recipe, error) {
	names := BuiltinNames()
	out := make([]*Recipe, 0, len(names))
	for _, n := range names {
		r, err := LoadBuiltin(n)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Parse decodes and validates recipe TOML. source names it in errors.
func Parse(data []byte, source string) (*Recipe, error) {
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var r Recipe
	if err := dec.Decode(&r); err != nil {
		return nil, decodeError(source, data, err)
	}
	r.Source = source
	r.Raw = append([]byte(nil), data...)
	if err := r.validate(); err != nil {
		return nil, fmt.Errorf("recipe %s: %w", source, err)
	}
	return &r, nil
}

func decodeError(source string, data []byte, err error) error {
	var strict *toml.StrictMissingError
	if errors.As(err, &strict) && len(strict.Errors) > 0 {
		msgs := make([]string, 0, len(strict.Errors))
		for i := range strict.Errors {
			de := &strict.Errors[i]
			row, _ := de.Position()
			msgs = append(msgs, fmt.Sprintf("unknown key %q (line %d)", strings.Join(de.Key(), "."), row))
		}
		return fmt.Errorf("%w: recipe %s: %s", types.ErrInvalidConfig, source, strings.Join(msgs, "; "))
	}
	var de *toml.DecodeError
	if errors.As(err, &de) {
		row, _ := de.Position()
		key := strings.Join(de.Key(), ".")
		if key == "" {
			key = keyAtLine(data, row)
		}
		if key != "" {
			return fmt.Errorf("%w: recipe %s: key %q (line %d): %s", types.ErrInvalidConfig, source, key, row, de.Error())
		}
		return fmt.Errorf("%w: recipe %s: line %d: %s", types.ErrInvalidConfig, source, row, de.Error())
	}
	return fmt.Errorf("%w: recipe %s: %v", types.ErrInvalidConfig, source, err)
}

// keyAtLine names the dotted key assigned on line row (1-based) of a TOML
// document, for decode errors that carry only a position. It understands
// [table] headers and `key = value` lines, which is all recipes use.
func keyAtLine(data []byte, row int) string {
	lines := strings.Split(string(data), "\n")
	if row < 1 || row > len(lines) {
		return ""
	}
	key := strings.TrimSpace(lines[row-1])
	eq := strings.IndexByte(key, '=')
	if eq <= 0 {
		return ""
	}
	key = strings.Trim(strings.TrimSpace(key[:eq]), `"'`)
	for i := row - 2; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") && !strings.HasPrefix(l, "[[") {
			return strings.TrimSpace(strings.Trim(l, "[]")) + "." + key
		}
	}
	return key
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{types.ErrInvalidConfig}, args...)...)
}

var (
	// registryRefRegexp accepts registry references such as ubuntu:24.04,
	// nvidia/cuda:12.4.1-devel-ubuntu22.04 or ghcr.io/org/img@sha256:...
	registryRefRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@+-]{0,254}$`)
	// imageInstructions are the Dockerfile instructions a recipe may use.
	// COPY/ADD need a build context (the Go SDK rejects local COPY); FROM,
	// USER, ENTRYPOINT and CMD would replace or bypass the modalbox layer
	// (Modal ignores USER and always builds and runs as root).
	imageInstructions = map[string]bool{"RUN": true, "ENV": true, "WORKDIR": true}
)

func (r *Recipe) validate() error {
	if err := types.ValidateBoxName(r.Name); err != nil {
		return invalid("name: recipe name %q must match ^[a-z0-9][a-z0-9-]{0,62}$ and not end with '-'", r.Name)
	}
	switch r.Status {
	case "", StatusUntested, StatusValidated:
	default:
		return invalid("status %q must be %q or %q", r.Status, StatusUntested, StatusValidated)
	}

	r.Licence = strings.TrimSpace(r.Licence)

	if err := r.validateBox(); err != nil {
		return err
	}
	if err := r.validateImage(); err != nil {
		return err
	}
	if err := r.validateSetup(); err != nil {
		return err
	}
	if r.Service != nil {
		if err := r.validateService(); err != nil {
			return err
		}
	}
	if r.Batch != nil {
		if err := r.validateBatch(); err != nil {
			return err
		}
	}
	return nil
}

func (r *Recipe) validateBox() error {
	b := &r.Box
	b.Profile = strings.ToLower(strings.TrimSpace(b.Profile))
	if b.Profile == "" {
		b.Profile = string(types.ProfileDev)
	}
	b.Runtime = strings.ToLower(strings.TrimSpace(b.Runtime))

	if strings.TrimSpace(b.Idle) != "" {
		secs, err := ParseDuration(b.Idle)
		if err != nil {
			return invalid("box.idle: %v", err)
		}
		r.IdleSecs = secs
	}

	seenPort := map[int]bool{}
	for _, p := range b.Ports {
		if p < 1 || p > 65535 {
			return invalid("box.ports: %d must be an integer between 1 and 65535", p)
		}
		if seenPort[p] {
			return invalid("box.ports: %d is listed twice", p)
		}
		seenPort[p] = true
	}

	r.VolumeMounts = nil
	for _, spec := range b.Volumes {
		vm, err := types.ParseVolumeMount(spec)
		if err != nil {
			return fmt.Errorf("box.volumes: %w", err)
		}
		r.VolumeMounts = append(r.VolumeMounts, vm)
	}
	for _, s := range b.Secrets {
		if strings.TrimSpace(s) == "" || strings.ContainsAny(s, " \t\r\n\x00") {
			return invalid("box.secrets: %q is not a Modal secret name", s)
		}
	}

	// Validate the combination exactly as `modalbox up` will, once per GPU
	// choice (or once without a GPU).
	gpus := b.GPU
	if len(gpus) == 0 {
		gpus = []string{""}
	}
	seenGPU := map[string]bool{}
	for i, g := range gpus {
		key := strings.ToUpper(strings.TrimSpace(g))
		if len(b.GPU) > 0 && seenGPU[key] {
			return invalid("box.gpu: %q is listed twice", g)
		}
		seenGPU[key] = true
		if _, _, err := core.ResolveCreateOpts(r.CheckOpts(g)); err != nil {
			if len(b.GPU) > 0 {
				return fmt.Errorf("box (gpu %q, choice %d): %w", g, i+1, err)
			}
			return fmt.Errorf("box: %w", err)
		}
	}
	// And the list as a whole, which is what is sent to Modal.
	if len(b.GPU) > 1 {
		if _, _, err := core.ResolveCreateOpts(r.CheckOpts(r.GPUSpec())); err != nil {
			return fmt.Errorf("box.gpu: %w", err)
		}
	}
	return nil
}

// CheckOpts returns the create options this recipe implies with gpu, for
// validation with core.ResolveCreateOpts.
func (r *Recipe) CheckOpts(gpu string) types.CreateOpts {
	return types.CreateOpts{
		Name:       "recipe-check",
		Profile:    types.ProfileName(r.Box.Profile),
		Runtime:    types.Runtime(r.Box.Runtime),
		GPU:        gpu,
		IdleSecs:   r.IdleSecs,
		ExtraPorts: append([]int(nil), r.Box.Ports...),
		Secrets:    append([]string(nil), r.Box.Secrets...),
		Volumes:    append([]types.VolumeMount(nil), r.VolumeMounts...),
		EnvVars:    r.Env,
	}
}

func (r *Recipe) validateImage() error {
	base := strings.TrimSpace(r.Image.Base)
	if base != "" {
		if strings.HasPrefix(base, "im-") {
			return invalid("image.base: %q is a Modal image ID; a recipe base must be a registry image (use `modalbox up --image %s` to start from a Modal image)", base, base)
		}
		if !registryRefRegexp.MatchString(base) {
			return invalid("image.base: %q is not a registry image reference", base)
		}
		r.Image.Base = base
	}
	for i, c := range r.Image.Commands {
		if strings.ContainsRune(c, '\x00') {
			return invalid("image.commands[%d]: contains a NUL byte", i)
		}
		fields := strings.Fields(c)
		if len(fields) < 2 {
			return invalid("image.commands[%d]: %q must be a Dockerfile instruction with arguments (RUN, ENV or WORKDIR)", i, c)
		}
		instr := strings.ToUpper(fields[0])
		if !imageInstructions[instr] {
			return invalid("image.commands[%d]: %s is not allowed; use RUN, ENV or WORKDIR (COPY/ADD need a build context, and FROM/USER/ENTRYPOINT/CMD would bypass the modalbox layer)", i, fields[0])
		}
	}
	return nil
}

func (r *Recipe) validateSetup() error {
	for i, c := range r.Setup.Commands {
		if strings.TrimSpace(c) == "" {
			return invalid("setup.commands[%d]: is empty", i)
		}
		if strings.ContainsRune(c, '\x00') {
			return invalid("setup.commands[%d]: contains a NUL byte", i)
		}
	}
	r.SetupTimeout = DefaultSetupTimeout
	if strings.TrimSpace(r.Setup.Timeout) != "" {
		secs, err := ParseDuration(r.Setup.Timeout)
		if err != nil {
			return invalid("setup.timeout: %v", err)
		}
		d := time.Duration(secs) * time.Second
		if d > MaxSetupTimeout {
			return invalid("setup.timeout: %s exceeds the %s maximum", r.Setup.Timeout, MaxSetupTimeout)
		}
		r.SetupTimeout = d
	}
	return nil
}

func (r *Recipe) validateService() error {
	s := r.Service
	if strings.TrimSpace(s.Command) == "" {
		return invalid("service.command is required when [service] is present")
	}
	if strings.ContainsRune(s.Command, '\x00') {
		return invalid("service.command contains a NUL byte")
	}
	wd, err := absDir("service.workdir", s.Workdir)
	if err != nil {
		return err
	}
	s.Workdir = wd
	if s.Port == 0 {
		return invalid("service.port is required (the port the service listens on)")
	}
	found := false
	for _, p := range r.Box.Ports {
		if p == s.Port {
			found = true
		}
	}
	if !found {
		return invalid("service.port %d must also be listed in box.ports so it gets a preview URL", s.Port)
	}
	return nil
}

func (r *Recipe) validateBatch() error {
	b := r.Batch
	if strings.TrimSpace(b.Command) == "" {
		return invalid("batch.command is required when [batch] is present")
	}
	if strings.ContainsRune(b.Command, '\x00') {
		return invalid("batch.command contains a NUL byte")
	}
	wd, err := absDir("batch.workdir", b.Workdir)
	if err != nil {
		return err
	}
	b.Workdir = wd
	if strings.TrimSpace(b.OutputDir) == "" {
		return invalid("batch.output_dir is required when [batch] is present")
	}
	out, err := absDir("batch.output_dir", b.OutputDir)
	if err != nil {
		return err
	}
	if err := fanout.ValidateOutputDir("batch.output_dir", out, b.Workdir, r.VolumeMounts); err != nil {
		return err
	}
	b.OutputDir = out
	if strings.TrimSpace(b.InputDir) == "" {
		b.InputDir = fanout.DefaultInputDir
	}
	if b.InputDir, err = absDir("batch.input_dir", b.InputDir); err != nil {
		return err
	}
	if fanout.Overlap(b.InputDir, out) {
		return invalid("batch.input_dir %s and batch.output_dir %s overlap, and modalbox empties the output directory", b.InputDir, out)
	}
	return nil
}

func absDir(field, dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return DefaultWorkdir, nil
	}
	if !strings.HasPrefix(dir, "/") || strings.ContainsAny(dir, "\x00\r\n") {
		return "", invalid("%s: %q must be an absolute path inside the box", field, dir)
	}
	return path.Clean(dir), nil
}

// ParseDuration parses a duration such as 10m or 1h into whole seconds, with
// the same rules as the --idle flag: positive and at least 1s.
func ParseDuration(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %v (examples: 10m, 30m, 1h)", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid duration %q: must be positive", raw)
	}
	secs := int(d.Seconds())
	if secs < 1 {
		return 0, fmt.Errorf("invalid duration %q: must be at least 1s", raw)
	}
	return secs, nil
}
