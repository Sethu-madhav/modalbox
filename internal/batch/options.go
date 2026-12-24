// Package batch creates short-lived sandboxes, runs a command in each (once
// per sandbox, or over a shared queue of items), collects the outputs, and
// tears the sandboxes down. With a recipe it first makes sure the recipe's
// setup has been done once and saved as a snapshot, and starts from that. Fork
// does the same with clones of an existing box, and collects git patches.
//
// Run, Fork and Prepare are the entry points: plain options in, a result out.
// They know nothing about command-line parsing; `modalbox run`, `modalbox fork`
// and `modalbox recipe prepare` only fill the options and print what comes back.
package batch

import (
	"bufio"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// MaxCount caps sandboxes per run: every one is a separately billed
	// sandbox (a GPU each with GPU set).
	MaxCount = 16
	// DefaultItemWorkers is the Count used with items when it is 0 (never
	// more than the number of items).
	DefaultItemWorkers = 4
	DefaultParallel    = 4
	MaxRetries         = 10

	// DefaultMaxRuntime is the hard lifetime every sandbox is created with
	// (the Modal session timeout), so Modal ends it even if this process dies.
	DefaultMaxRuntime = time.Hour
	minMaxRuntime     = time.Minute
	maxMaxRuntime     = 24 * time.Hour

	DefaultBaseName = "run"
	DefaultInputDir = fanout.DefaultInputDir

	runIDLen = 6 // fanout.NewRunID
)

// Work distribution modes (Result.Mode).
const (
	ModePerSandbox = "per-sandbox"
	ModeItems      = "items"
)

// Options describe one run. The zero value of a field means "not given": with
// a Recipe the recipe's value is used, otherwise the documented default.
// Fields correspond to the flags of `modalbox run`, whose help is the
// reference for their meaning.
type Options struct {
	// RunID names this run; generated when empty.
	RunID string
	// Resume is the id of a run on record that this one continues: what succeeded
	// there is not run again. Everything comes from that run, except for what is
	// set of Count, BaseName, GPU, Idle, Parallel, Retries, After, Timeout,
	// MaxRuntime and JSON. The other fields are ignored.
	Resume string
	// NoRetries and NoTimeout say, with Resume, that a zero Retries or Timeout is
	// meant as such.
	NoRetries, NoTimeout bool

	Count    int    // default 1, or min(items, DefaultItemWorkers)
	BaseName string // default DefaultBaseName

	// Recipe is a built-in recipe name or a recipe file path. The recipe
	// supplies the machine, image, volumes, secrets, env and ports, and its
	// [batch] section the default Command, Workdir and OutputPath. Its setup
	// is done once per machine and reused as a snapshot (see Prepare).
	Recipe string
	// Rebuild prepares the recipe again even if a saved snapshot exists.
	Rebuild bool
	// SkipSetup starts from the recipe's image (or From/Image) as it is,
	// without preparing.
	SkipSetup bool

	From    string // box, saved snapshot, or im-...
	Image   string
	Profile string
	GPU     string // one type or a comma-separated preference list
	Idle    string
	Secrets []string
	Volumes []string // <name>:</abs/path>
	EnvFile string
	Ports   []string
	// Tags are put on every sandbox next to modalbox_run=<run id> (and
	// modalbox_recipe=<name>), which modalbox sets itself.
	Tags map[string]string

	Parallel   int // concurrent creates; default DefaultParallel
	ItemsFile  string
	Items      []string
	Retries    int
	Inputs     []string      // LOCAL[:REMOTE]
	InputFiles []Input       // more inputs, already split
	CollectDir string        // local directory; "" collects nothing
	OutputPath string        // default fanout.DefaultOutputDir
	Workdir    string        // default core.WorkspaceDir
	After      string        // fanout.AfterRm (default), AfterPause or AfterKeep
	Timeout    time.Duration // whole seconds; 0 for none
	MaxRuntime time.Duration // default DefaultMaxRuntime
	Command    []string      // argv; required unless the recipe has [batch]

	// JSON sends the commands' live stdout to Deps.ErrOut instead of
	// Deps.Out, so the caller can print the Result as JSON there.
	JSON bool

	cont *continuation // with Resume, filled by Run

	// Filled by Normalize.
	normalized   bool
	recipe       *recipe.Recipe
	batchCommand bool     // Command is the recipe's
	items        []string // nil: per-sandbox mode
	inputs       []Input
	inputDir     string           // MODALBOX_INPUT
	create       types.CreateOpts // the machine, recipe applied
	countNote    string
	warnings     []string
}

// Input is one --input: a local file or directory and where it goes. In
// Options, a relative Remote is below the run's input directory.
type Input struct {
	Local  string `json:"local"`
	Remote string `json:"remote"`
	isDir  bool
}

func (o *Options) mode() string {
	if o.items != nil {
		return ModeItems
	}
	return ModePerSandbox
}

var runIDPattern = regexp.MustCompile(`^[a-z0-9]{1,12}$`)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{types.ErrInvalidConfig}, args...)...)
}

// Normalize validates o, loads the recipe and the files it names, and fills
// in defaults, without contacting Modal. Run calls it; calling it earlier
// reports mistakes before anything is opened, except with Resume, which needs the
// run history. A second call does nothing.
func (o *Options) Normalize() error {
	if o.normalized {
		return nil
	}
	if o.Resume != "" && o.cont == nil {
		return invalid("the options of a run that continues another one are only known to Run")
	}
	if err := o.normalizeMachine(); err != nil {
		return err
	}
	if err := o.normalizeCommand(); err != nil {
		return err
	}

	o.After = strings.ToLower(strings.TrimSpace(o.After))
	switch o.After {
	case "":
		o.After = fanout.AfterRm
	case fanout.AfterRm, fanout.AfterPause, fanout.AfterKeep:
	default:
		return invalid("--after must be rm, pause, or keep (got %q)", o.After)
	}
	if o.Parallel == 0 {
		o.Parallel = DefaultParallel
	}
	if o.Parallel < 1 {
		return invalid("--parallel must be at least 1 (got %d)", o.Parallel)
	}
	if err := fanout.CheckTimeout(o.Timeout); err != nil {
		return err
	}
	if o.MaxRuntime == 0 {
		o.MaxRuntime = DefaultMaxRuntime
	}
	if o.MaxRuntime < minMaxRuntime || o.MaxRuntime > maxMaxRuntime || o.MaxRuntime%time.Second != 0 {
		return invalid("--max-runtime must be whole seconds between %s and %s (got %s)", minMaxRuntime, maxMaxRuntime, o.MaxRuntime)
	}
	if o.Timeout > o.MaxRuntime {
		return invalid("--timeout %s is longer than --max-runtime %s; Modal would end the sandbox first", o.Timeout, o.MaxRuntime)
	}
	o.create.SessionSecs = int(o.MaxRuntime / time.Second)

	if err := o.normalizeItems(); err != nil {
		return err
	}

	// Names.
	o.RunID = strings.TrimSpace(o.RunID)
	if o.RunID != "" && !runIDPattern.MatchString(o.RunID) {
		return invalid("run id %q must be 1-12 lowercase letters or digits", o.RunID)
	}
	o.BaseName = types.NormalizeBoxName(firstNonEmpty(o.BaseName, DefaultBaseName))
	if err := types.ValidateBoxName(o.BaseName); err != nil {
		return fmt.Errorf("--name: %w", err)
	}
	if longest := sandboxName(o.BaseName, strings.Repeat("x", max(len(o.RunID), runIDLen)), o.Count-1); types.ValidateBoxName(longest) != nil {
		return invalid("sandbox names like %q are longer than 63 characters; pass a shorter --name", longest)
	}

	if err := o.normalizePaths(); err != nil {
		return err
	}
	o.addWarnings()
	o.normalized = true
	return nil
}

// normalizeMachine loads the recipe and builds o.create: everything about the
// sandboxes except their names, lifetime, run id and final image.
func (o *Options) normalizeMachine() error {
	o.Recipe = strings.TrimSpace(o.Recipe)
	if o.Recipe == "" && (o.SkipSetup || o.Rebuild) {
		return invalid("--skip-setup and --rebuild require --recipe")
	}
	if o.SkipSetup && o.Rebuild {
		return invalid("cannot combine --skip-setup and --rebuild")
	}
	o.recipe = nil
	if o.Recipe != "" {
		r, err := recipe.Load(o.Recipe)
		if err != nil {
			return err
		}
		o.recipe = r
	}

	o.From, o.Image = strings.TrimSpace(o.From), strings.TrimSpace(o.Image)
	if o.From != "" && o.Image != "" {
		return invalid("cannot combine --from and --image")
	}
	o.GPU = strings.TrimSpace(o.GPU)
	o.Profile = strings.ToLower(strings.TrimSpace(o.Profile))
	o.Idle = strings.TrimSpace(o.Idle)

	c := types.CreateOpts{Profile: types.ProfileName(o.Profile), GPU: o.GPU, Image: o.Image, Secrets: append([]string(nil), o.Secrets...)}
	if o.Profile == "" {
		c.Profile = types.ProfileDev
		if o.GPU != "" {
			c.Profile = types.ProfileGPU
		}
	}
	if o.Idle != "" {
		secs, err := recipe.ParseDuration(o.Idle)
		if err != nil {
			return fmt.Errorf("--idle: %w", err)
		}
		c.IdleSecs = secs
	}
	for _, spec := range o.Volumes {
		vm, err := types.ParseVolumeMount(spec)
		if err != nil {
			return err
		}
		c.Volumes = append(c.Volumes, vm)
	}
	var err error
	if c.ExtraPorts, err = boxops.ParsePorts(o.Ports); err != nil {
		return err
	}
	if f := strings.TrimSpace(o.EnvFile); f != "" {
		if c.EnvVars, err = core.ParseEnvFile(f); err != nil {
			return err
		}
	}

	c.Tags = make(map[string]string, len(o.Tags)+2)
	for k, v := range o.Tags {
		if k = strings.TrimSpace(k); strings.EqualFold(k, fanout.TagRun) || strings.EqualFold(k, fanout.TagRecipe) {
			return invalid("tag %q is set by modalbox itself", k)
		}
		c.Tags[k] = v
	}

	if o.recipe != nil {
		userPorts := c.ExtraPorts
		o.recipe.Apply(&c, func(flag string) bool {
			switch flag {
			case "profile":
				return o.Profile != ""
			case "gpu":
				return o.GPU != ""
			case "idle":
				return o.Idle != ""
			case "image":
				return o.Image != ""
			case "from":
				return o.From != ""
			}
			return false
		})
		// The recipe's service is for interactive boxes. Batch sandboxes run
		// the batch command instead; starting the service as well would load
		// its models onto the same GPU. The recipe's ports lead to that service,
		// so only those from --port are opened.
		c.Services, c.ExtraPorts = nil, userPorts
		c.Tags[fanout.TagRecipe] = o.recipe.Name
	}

	// That also goes for a service that the source of --from has on record.
	c.NoServices = true

	// Check the machine now, with a stand-in name and the run tag that will
	// be added, so mistakes surface before anything is created.
	check := withRunTag(c, "check")
	check.Name = "check"
	resolved, _, err := core.ResolveCreateOpts(check)
	if err != nil {
		if o.recipe != nil {
			return fmt.Errorf("recipe %s: %w", o.recipe.Name, err)
		}
		return err
	}
	o.create = c
	o.create.Volumes = resolved.Volumes
	o.Profile, o.GPU = string(resolved.Profile), resolved.GPU
	return nil
}

func (o *Options) normalizeCommand() error {
	if len(o.Command) > 0 {
		return nil
	}
	if o.recipe == nil {
		return invalid("run needs a command after `--` (modalbox run [flags] -- command args...)")
	}
	if o.recipe.Batch == nil {
		return invalid("run needs a command after `--`: recipe %s has no [batch] section to take one from", o.recipe.Name)
	}
	o.Command = o.recipe.Batch.Argv()
	o.batchCommand = true
	return nil
}

func (o *Options) normalizeItems() error {
	var items []string
	itemsGiven := strings.TrimSpace(o.ItemsFile) != "" || len(o.Items) > 0
	if f := strings.TrimSpace(o.ItemsFile); f != "" {
		fileItems, err := readItems(f)
		if err != nil {
			return err
		}
		items = append(items, fileItems...)
	}
	for _, it := range o.Items {
		if strings.TrimSpace(it) == "" || strings.ContainsAny(it, "\n\r\x00") {
			return invalid("--item must be a non-empty single line (got %q)", it)
		}
		items = append(items, it)
	}
	if itemsGiven && len(items) == 0 {
		return invalid("--items %s has no items (blank lines and # comments are skipped)", o.ItemsFile)
	}
	if itemsGiven {
		o.items = items
	}
	left := len(items)
	if o.cont != nil {
		left = o.cont.left()
		if spec := o.cont.parent.Spec; spec.Mode == ModeItems {
			o.items = spec.Items
		}
	}
	if o.items != nil && o.batchCommand && o.cont == nil && !strings.Contains(o.recipe.Batch.Command, "MODALBOX_ITEM") {
		return invalid("the batch command of recipe %s does not use MODALBOX_ITEM, so every item would do the same work; put a command after `--`", o.recipe.Name)
	}
	if o.Retries < 0 || o.Retries > MaxRetries {
		return invalid("--retries must be between 0 and %d (got %d)", MaxRetries, o.Retries)
	}
	if o.Retries > 0 && o.items == nil {
		return invalid("--retries needs work items (--items FILE or --item X); without items each sandbox runs the command once")
	}

	switch {
	case o.Count < 0:
		return invalid("-n must be at least 1 (got %d)", o.Count)
	case o.Count == 0 && o.items != nil:
		o.Count = min(len(o.items), DefaultItemWorkers)
	case o.Count == 0:
		o.Count = 1
	case o.items != nil && o.Count > left:
		o.countNote = fmt.Sprintf("-n %d reduced to %d: there are only %d items", o.Count, left, left)
		if o.cont != nil {
			o.countNote = fmt.Sprintf("-n %d reduced to %d: only %s left", o.Count, left, fanout.Plural(left, "item is", "items are"))
		}
		o.Count = left
	}
	if o.Count > MaxCount {
		return invalid("-n %d exceeds the maximum of %d sandboxes per run; every sandbox is separately billed", o.Count, MaxCount)
	}
	return nil
}

func (o *Options) normalizePaths() error {
	batchWorkdir, batchOutput := "", ""
	o.inputDir = DefaultInputDir
	if o.recipe != nil && o.recipe.Batch != nil {
		batchWorkdir, batchOutput = o.recipe.Batch.Workdir, o.recipe.Batch.OutputDir
		o.inputDir = o.recipe.Batch.InputDir
	}
	o.Workdir = firstNonEmpty(o.Workdir, batchWorkdir, core.WorkspaceDir)
	if !path.IsAbs(o.Workdir) {
		return invalid("--workdir must be an absolute path inside the sandbox (got %q)", o.Workdir)
	}
	o.Workdir = path.Clean(o.Workdir)
	o.OutputPath = firstNonEmpty(o.OutputPath, batchOutput, fanout.DefaultOutputDir)
	if err := fanout.ValidateOutputDir("--output", o.OutputPath, o.Workdir, o.create.Volumes); err != nil {
		return err
	}
	o.OutputPath = path.Clean(o.OutputPath)
	if fanout.Overlap(o.OutputPath, o.inputDir) {
		return invalid("--output %s overlaps the input directory %s (MODALBOX_INPUT), and modalbox empties the output directory", o.OutputPath, o.inputDir)
	}
	o.CollectDir = strings.TrimSpace(o.CollectDir)

	o.inputs = nil
	seen := map[string]string{}
	add := func(spec string, in Input) error {
		in, err := o.resolveInput(spec, in)
		if err != nil {
			return err
		}
		if prev, dup := seen[in.Remote]; dup {
			return invalid("--input %s and %s both target %s", prev, spec, in.Remote)
		}
		seen[in.Remote] = spec
		o.inputs = append(o.inputs, in)
		return nil
	}
	for _, spec := range o.Inputs {
		in, err := splitInput(spec)
		if err != nil {
			return err
		}
		if err := add(spec, in); err != nil {
			return err
		}
	}
	for _, in := range o.InputFiles {
		if err := add(in.Local, in); err != nil {
			return err
		}
	}
	return nil
}

// addWarnings notes combinations that would spend money for little.
func (o *Options) addWarnings() {
	if !o.batchCommand || o.cont != nil {
		return // the run that is continued had them
	}
	script := o.recipe.Batch.Command
	if o.CollectDir == "" && o.After == fanout.AfterRm {
		o.warnings = append(o.warnings, fmt.Sprintf("without --collect DIR, everything the batch command writes to %s is deleted with its sandbox", o.OutputPath))
	}
	if o.OutputPath != o.recipe.Batch.OutputDir && !strings.Contains(script, "MODALBOX_OUTPUT") {
		o.warnings = append(o.warnings, fmt.Sprintf("--output is %s, but the batch command of recipe %s does not use MODALBOX_OUTPUT and probably still writes to %s", o.OutputPath, o.recipe.Name, o.recipe.Batch.OutputDir))
	}
	if o.Count > 1 && o.items == nil && !strings.Contains(script, "MODALBOX_RUN_INDEX") {
		o.warnings = append(o.warnings, fmt.Sprintf("the batch command of recipe %s does not use MODALBOX_RUN_INDEX, so all %d sandboxes do the same work", o.recipe.Name, o.Count))
	}
}

// readItems reads one item per line, skipping blank lines and # comments.
func readItems(file string) ([]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("--items: %w", err)
	}
	defer f.Close()
	var items []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.ContainsRune(line, 0) {
			return nil, fmt.Errorf("--items %s: NUL byte in an item", file)
		}
		items = append(items, line)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("--items %s: %w", file, err)
	}
	return items, nil
}

// splitInput parses LOCAL[:REMOTE]. The remote part is recognized only after
// the last ':' and only when it is an absolute path, so Windows paths such as
// C:\data work. Without it Remote is the local name.
func splitInput(spec string) (Input, error) {
	local, remote := spec, ""
	if i := strings.LastIndex(spec, ":"); i > 0 && strings.HasPrefix(spec[i+1:], "/") {
		local, remote = spec[:i], spec[i+1:]
	}
	if local = strings.TrimSpace(local); local == "" {
		return Input{}, invalid("--input %q has no local path", spec)
	}
	if remote == "" {
		remote = filepath.Base(filepath.Clean(local))
		if remote == "." || remote == ".." || remote == string(filepath.Separator) {
			return Input{}, invalid("--input %s needs an explicit remote path (LOCAL:/abs/remote/path)", spec)
		}
	}
	return Input{Local: local, Remote: remote}, nil
}

// resolveInput checks in, given as spec, and completes it.
func (o *Options) resolveInput(spec string, in Input) (Input, error) {
	fi, err := os.Stat(in.Local)
	if err != nil {
		return in, fmt.Errorf("--input %s: %w", spec, err)
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return in, invalid("--input %s is neither a file nor a directory", in.Local)
	}
	in.isDir = fi.IsDir()
	if in.Remote != "" && !path.IsAbs(in.Remote) {
		in.Remote = o.inputDir + "/" + in.Remote
	}
	in.Remote = path.Clean(in.Remote)
	if !path.IsAbs(in.Remote) || in.Remote == "/" || strings.ContainsAny(in.Remote, "\x00\n") {
		return in, invalid("--input remote path %q must be an absolute path other than /", in.Remote)
	}
	if !fanout.Overlap(in.Remote, o.OutputPath) {
		return in, nil
	}
	inOutput, ok := strings.CutPrefix(o.OutputPath, in.Remote+"/")
	if !ok {
		return in, invalid("--input %s would land in --output %s, which is emptied before work starts", spec, o.OutputPath)
	}
	// The output directory is below the input. That only does harm if the input
	// brings something there: it would be taken for output, and deleted before
	// the next item.
	if _, err := os.Lstat(filepath.Join(in.Local, filepath.FromSlash(inOutput))); !in.isDir || err == nil {
		return in, invalid("--input %s would put files into --output %s, which is emptied before each item and collected", spec, o.OutputPath)
	}
	return in, nil
}

func sandboxName(base, runID string, index int) string {
	return fmt.Sprintf("%s-%s-%d", base, runID, index)
}

// withRunTag returns c with its own copy of the tags plus the run id.
func withRunTag(c types.CreateOpts, runID string) types.CreateOpts {
	tags := make(map[string]string, len(c.Tags)+1)
	for k, v := range c.Tags {
		tags[k] = v
	}
	tags[fanout.TagRun] = runID
	c.Tags = tags
	return c
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
