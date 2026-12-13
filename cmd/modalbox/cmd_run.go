package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// runMaxCount caps sandboxes per run: every one is a separately billed
	// sandbox (a GPU each with --gpu).
	runMaxCount = 16
	// runDefaultItemWorkers is the -n used with items when -n is not given
	// (never more than the number of items).
	runDefaultItemWorkers = 4
	runDefaultParallel    = 4
	runMaxRetries         = 10

	// runDefaultMaxRuntime is the hard lifetime every sandbox is created with
	// (the Modal session timeout), so Modal ends it even if this process dies.
	runDefaultMaxRuntime = time.Hour
	runMinMaxRuntime     = time.Minute
	runMaxMaxRuntime     = 24 * time.Hour

	runDefaultBaseName = "run"
	runDefaultOutput   = "/home/dev/outputs"
	runDefaultInputDir = "/home/dev/inputs"
	runIDLength        = 6

	// runInterruptGrace is how long creates already in flight at Ctrl-C may
	// finish, so their sandboxes are recorded and removed instead of
	// orphaned.
	runInterruptGrace  = 3 * time.Minute
	runPrepareTimeout  = 2 * time.Minute
	runTransferTimeout = 30 * time.Minute
	runProbeTimeout    = 30 * time.Second
)

// Work distribution modes.
const (
	runModePerSandbox = "per-sandbox"
	runModeItems      = "items"
)

// runPrepareScript creates the output directory $1 if needed and empties it.
const runPrepareScript = `set -eu
out="$1"
mkdir -p -- "$out"
find "$out" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +`

// runUploadScript unpacks a tar stream from stdin into $1 (created if needed).
const runUploadScript = `set -eu
mkdir -p -- "$1"
exec tar -x -f - -C "$1"`

// runCollectScript writes the contents of $1 to stdout as a tar stream. A
// missing directory exits 3 so it is not confused with GNU tar's exit 1
// ("some files changed while being read").
const runCollectScript = `set -eu
cd -- "$1" 2>/dev/null || { echo "output directory $1 does not exist" >&2; exit 3; }
exec tar -c -f - .`

func newRunCmd() *cobra.Command {
	var opts runOptions

	cmd := &cobra.Command{
		Use:   "run [flags] -- command [args...]",
		Short: "Create N short-lived sandboxes, run a command in each, collect outputs, and remove them",
		Long: "Creates -n sandboxes in parallel, runs the command after `--` in each (as user dev, in --workdir), " +
			"optionally copies --input files in first and fetches --output from each into --collect DIR, and then " +
			"removes the sandboxes (--after rm, the default) whether the commands succeeded, failed, timed out, or were " +
			"interrupted with Ctrl-C.\n\n" +
			"Without items, the command runs once per sandbox with MODALBOX_RUN_INDEX (0..N-1), MODALBOX_RUN_COUNT, " +
			"MODALBOX_RUN_NAME, MODALBOX_RUN_ID, and MODALBOX_OUTPUT set, for static sharding (e.g. a frame range per sandbox). " +
			"With --items FILE or --item X, the sandboxes are workers pulling from one shared queue: the command runs once per " +
			"item with the item in MODALBOX_ITEM (index in MODALBOX_ITEM_INDEX) and every `{}` in the arguments replaced by it.\n\n" +
			"Every sandbox is created with a hard lifetime (--max-runtime) so Modal ends it even if this process dies, and is " +
			"recorded in local state while it exists, so `modalbox ls` shows it and `modalbox rm --force` removes it.",
		Example: "  # Set a box up once, snapshot it, fan out from the snapshot\n" +
			"  modalbox snapshot ml --name render-base\n" +
			"  modalbox run --from render-base --gpu L4 -n 4 --collect ./renders -- \\\n" +
			"    sh -c 'blender -b scene.blend -o \"$MODALBOX_OUTPUT/f_####\" -s $((MODALBOX_RUN_INDEX*25+1)) -e $((MODALBOX_RUN_INDEX*25+25)) -a'\n\n" +
			"  # One shared queue of inputs over 3 GPU workers, each failure retried once on another worker\n" +
			"  modalbox run --from hunyuan-base --gpu A10G -n 3 --items images.txt --retries 1 \\\n" +
			"    --input ./images:/home/dev/images --collect ./meshes -- python gen.py --image {} --out /home/dev/outputs",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			dash := cmd.ArgsLenAtDash()
			switch {
			case dash < 0 && len(args) > 0:
				return fmt.Errorf("%w: put the command to run after `--` (modalbox run [flags] -- %s)", types.ErrInvalidConfig, strings.Join(args, " "))
			case dash > 0:
				return fmt.Errorf("%w: run takes no arguments before `--` (got %q); put the command after `--`", types.ErrInvalidConfig, args[:dash])
			case dash == 0:
				opts.Command = args
			}
			if err := opts.normalize(); err != nil {
				return err
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.HubURL) != "" {
				return fmt.Errorf("`modalbox run` needs local Modal credentials, but this CLI is configured as a secondary hub client (%s); run it on the hub host", cfg.HubURL)
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			pubKey, _, err := ensureOrReadPublicKey(cfg)
			if err != nil {
				return fmt.Errorf("resolve SSH public key: %w", err)
			}

			lifecycle, err := newLifecycleClient(cfg, st)
			if err != nil {
				return err
			}
			defer lifecycle.Close()

			deps := runDeps{
				Store:     st,
				Lifecycle: lifecycle,
				BaseOpts: types.CreateOpts{
					AppName:          cfg.AppName,
					SSHPubKey:        pubKey,
					Image:            cfg.DefaultImage,
					InitScript:       image.InitScript,
					DockerLazyScript: image.DockerLazyScript,
				},
				Out:    cmd.OutOrStdout(),
				ErrOut: cmd.ErrOrStderr(),
				Pause: func(ctx context.Context, b *types.Box) (*types.Box, error) {
					_ = ssh.CloseControlMaster(ctx, b.SSHHost())
					return pauseLocalBox(ctx, b, st, lifecycle)
				},
				Remove: func(ctx context.Context, b *types.Box, errOut io.Writer) error {
					_ = ssh.CloseControlMaster(ctx, b.SSHHost())
					return removeLocalBox(ctx, b, st, lifecycle, false, errOut)
				},
			}
			return runRun(ctx, deps, opts)
		},
	}

	f := cmd.Flags()
	f.IntVarP(&opts.Count, "count", "n", 0, fmt.Sprintf("Number of sandboxes (1-%d; default 1, or min(items, %d) with items)", runMaxCount, runDefaultItemWorkers))
	f.StringVar(&opts.BaseName, "name", runDefaultBaseName, "Base name for sandboxes: <base>-<run id>-<index>")
	f.StringVar(&opts.From, "from", "", "Start every sandbox from a box (snapshotted once), a saved snapshot, or a Modal image ID (im-...)")
	f.StringVar(&opts.Image, "image", "", "Container image ref or Modal image ID (im-...) instead of the default image")
	f.StringVarP(&opts.Profile, "profile", "p", "", "Machine profile: dev, lite, or gpu (default dev, or gpu with --gpu)")
	f.StringVar(&opts.GPU, "gpu", "", "GPU per sandbox (e.g. T4, L4, A10G, A100, H100); implies --profile gpu")
	f.StringVar(&opts.Idle, "idle", "", "Idle timeout (gpu profile: 5m-10m, default 10m). UNVERIFIED: whether a long-running command counts as activity "+
		"for Modal's idle timer has not been confirmed; if it does not, a gpu sandbox can be stopped mid-command after this long")
	f.StringArrayVar(&opts.Secrets, "secret", nil, "Modal named secret to attach (repeatable)")
	f.StringArrayVar(&opts.Volumes, "volume", nil, "Mount a Modal Volume as <name>:</abs/path> (repeatable); the place for large inputs such as model weights")
	f.StringVar(&opts.EnvFile, "env-file", "", "Path to a .env file whose variables are injected into every sandbox")
	f.StringSliceVar(&opts.Ports, "port", nil, "Expose extra encrypted preview port(s) (repeatable or comma-separated)")
	f.IntVar(&opts.Parallel, "parallel", runDefaultParallel, "Maximum concurrent sandbox creates")
	f.StringVar(&opts.ItemsFile, "items", "", "File with one work item per line (blank lines and # comments skipped); sandboxes pull items from one queue")
	f.StringArrayVar(&opts.Items, "item", nil, "A work item (repeatable; added after --items)")
	f.IntVar(&opts.Retries, "retries", 0, fmt.Sprintf("Re-queue a failed item up to K times, preferably onto another sandbox (0-%d; needs items)", runMaxRetries))
	f.StringArrayVar(&opts.Inputs, "input", nil, "Copy LOCAL[:REMOTE] (file or directory) into every sandbox before work starts (default REMOTE: "+runDefaultInputDir+"/<name>). "+
		"Sent as a tar stream over the exec channel, which is slow for big data: put large inputs on a Modal Volume (--volume) instead")
	f.StringVar(&opts.CollectDir, "collect", "", "Fetch --output from each sandbox (or after each item) into DIR/<run id>/<sandbox or item>/")
	f.StringVar(&opts.OutputPath, "output", runDefaultOutput, "Output directory inside each sandbox (MODALBOX_OUTPUT). modalbox owns it: it is emptied before work starts and before each item")
	f.StringVar(&opts.Workdir, "workdir", core.WorkspaceDir, "Directory the command runs in")
	f.StringVar(&opts.After, "after", fanout.AfterRm, "What to do with each sandbox when its work is done, failed, or interrupted: rm, pause, or keep")
	f.DurationVar(&opts.Timeout, "timeout", 0, "Time limit per command run (per item with items), e.g. 30m; default none")
	f.DurationVar(&opts.MaxRuntime, "max-runtime", runDefaultMaxRuntime, "Hard lifetime of each sandbox (its Modal session timeout), enforced by Modal even if this process dies (1m-24h)")
	f.BoolVar(&opts.JSON, "json", false, "Print the summary as JSON on stdout (live output and progress go to stderr)")
	return cmd
}

// runOptions are the user-facing knobs of `modalbox run`.
type runOptions struct {
	// RunID names this invocation; generated when empty.
	RunID      string
	Count      int // 0 = default
	BaseName   string
	From       string
	Image      string
	Profile    string
	GPU        string
	Idle       string
	Secrets    []string
	Volumes    []string
	EnvFile    string
	Ports      []string
	Parallel   int
	ItemsFile  string
	Items      []string
	Retries    int
	Inputs     []string
	CollectDir string
	OutputPath string
	Workdir    string
	After      string
	Timeout    time.Duration
	MaxRuntime time.Duration
	JSON       bool
	Command    []string

	// Tags are intended for the sandboxes' Modal tags (run id, recipe) for
	// cost reporting. Not applied yet: types.CreateOpts has no tags field,
	// and SDK v0.12.0 rejects Tags on persistent (dev/lite) sandboxes. They
	// are carried into the JSON result.
	Tags map[string]string
	// DefaultCommand runs when no command follows `--` (seam for --recipe).
	DefaultCommand []string

	// Filled by normalize.
	items     []string // nil: per-sandbox mode
	inputs    []runInput
	volumes   []types.VolumeMount
	ports     []int
	idleSecs  int
	countNote string
}

// runInput is one --input: a local file or directory and where it goes.
type runInput struct {
	Local  string `json:"local"`
	Remote string `json:"remote"`
	isDir  bool
}

func (o *runOptions) mode() string {
	if o.items != nil {
		return runModeItems
	}
	return runModePerSandbox
}

var runIDPattern = regexp.MustCompile(`^[a-z0-9]{1,12}$`)

func (o *runOptions) normalize() error {
	if len(o.Command) == 0 {
		o.Command = append([]string(nil), o.DefaultCommand...)
	}
	if len(o.Command) == 0 {
		return fmt.Errorf("%w: run needs a command after `--` (modalbox run [flags] -- command args...)", types.ErrInvalidConfig)
	}

	o.After = strings.ToLower(strings.TrimSpace(o.After))
	switch o.After {
	case "":
		o.After = fanout.AfterRm
	case fanout.AfterRm, fanout.AfterPause, fanout.AfterKeep:
	default:
		return fmt.Errorf("%w: --after must be rm, pause, or keep (got %q)", types.ErrInvalidConfig, o.After)
	}
	if o.Parallel < 1 {
		return fmt.Errorf("%w: --parallel must be at least 1 (got %d)", types.ErrInvalidConfig, o.Parallel)
	}
	if o.Timeout < 0 {
		return fmt.Errorf("%w: --timeout must not be negative", types.ErrInvalidConfig)
	}
	if o.MaxRuntime == 0 {
		o.MaxRuntime = runDefaultMaxRuntime
	}
	if o.MaxRuntime < runMinMaxRuntime || o.MaxRuntime > runMaxMaxRuntime || o.MaxRuntime%time.Second != 0 {
		return fmt.Errorf("%w: --max-runtime must be whole seconds between %s and %s (got %s)", types.ErrInvalidConfig, runMinMaxRuntime, runMaxMaxRuntime, o.MaxRuntime)
	}
	if o.Timeout > o.MaxRuntime {
		return fmt.Errorf("%w: --timeout %s is longer than --max-runtime %s; Modal would end the sandbox first", types.ErrInvalidConfig, o.Timeout, o.MaxRuntime)
	}

	// Items.
	var items []string
	itemsGiven := strings.TrimSpace(o.ItemsFile) != "" || len(o.Items) > 0
	if f := strings.TrimSpace(o.ItemsFile); f != "" {
		fileItems, err := readRunItems(f)
		if err != nil {
			return err
		}
		items = append(items, fileItems...)
	}
	for _, it := range o.Items {
		if strings.TrimSpace(it) == "" || strings.ContainsAny(it, "\n\r\x00") {
			return fmt.Errorf("%w: --item must be a non-empty single line (got %q)", types.ErrInvalidConfig, it)
		}
		items = append(items, it)
	}
	if itemsGiven && len(items) == 0 {
		return fmt.Errorf("%w: --items %s has no items (blank lines and # comments are skipped)", types.ErrInvalidConfig, o.ItemsFile)
	}
	if itemsGiven {
		o.items = items
	}
	if o.Retries < 0 || o.Retries > runMaxRetries {
		return fmt.Errorf("%w: --retries must be between 0 and %d (got %d)", types.ErrInvalidConfig, runMaxRetries, o.Retries)
	}
	if o.Retries > 0 && o.items == nil {
		return fmt.Errorf("%w: --retries needs work items (--items FILE or --item X); without items each sandbox runs the command once", types.ErrInvalidConfig)
	}

	// Count.
	switch {
	case o.Count < 0:
		return fmt.Errorf("%w: -n must be at least 1 (got %d)", types.ErrInvalidConfig, o.Count)
	case o.Count == 0 && o.items != nil:
		o.Count = min(len(o.items), runDefaultItemWorkers)
	case o.Count == 0:
		o.Count = 1
	case o.items != nil && o.Count > len(o.items):
		o.countNote = fmt.Sprintf("-n %d reduced to %d: there are only %d items", o.Count, len(o.items), len(o.items))
		o.Count = len(o.items)
	}
	if o.Count > runMaxCount {
		return fmt.Errorf("%w: -n %d exceeds the maximum of %d sandboxes per run; every sandbox is separately billed", types.ErrInvalidConfig, o.Count, runMaxCount)
	}

	// Names.
	o.RunID = strings.TrimSpace(o.RunID)
	if o.RunID != "" && !runIDPattern.MatchString(o.RunID) {
		return fmt.Errorf("%w: run id %q must be 1-12 lowercase letters or digits", types.ErrInvalidConfig, o.RunID)
	}
	o.BaseName = types.NormalizeBoxName(firstNonEmpty(o.BaseName, runDefaultBaseName))
	if err := types.ValidateBoxName(o.BaseName); err != nil {
		return fmt.Errorf("--name: %w", err)
	}
	if longest := runSandboxName(o.BaseName, strings.Repeat("x", max(len(o.RunID), runIDLength)), o.Count-1); types.ValidateBoxName(longest) != nil {
		return fmt.Errorf("%w: sandbox names like %q are longer than 63 characters; pass a shorter --name", types.ErrInvalidConfig, longest)
	}

	// Machine.
	o.From, o.Image = strings.TrimSpace(o.From), strings.TrimSpace(o.Image)
	if o.From != "" && o.Image != "" {
		return fmt.Errorf("%w: cannot combine --from and --image", types.ErrInvalidConfig)
	}
	o.GPU = strings.TrimSpace(o.GPU)
	o.Profile = strings.ToLower(strings.TrimSpace(o.Profile))
	if o.Profile == "" {
		o.Profile = string(types.ProfileDev)
		if o.GPU != "" {
			o.Profile = string(types.ProfileGPU)
		}
	}
	idle, err := parseIdleDuration(o.Idle)
	if err != nil {
		return err
	}
	o.idleSecs = idle
	o.volumes = nil
	for _, spec := range o.Volumes {
		vm, err := types.ParseVolumeMount(spec)
		if err != nil {
			return err
		}
		o.volumes = append(o.volumes, vm)
	}
	if o.ports, err = parsePortSpecs(o.Ports); err != nil {
		return err
	}

	// Paths inside the sandbox.
	o.Workdir = strings.TrimSpace(firstNonEmpty(o.Workdir, core.WorkspaceDir))
	if !path.IsAbs(o.Workdir) {
		return fmt.Errorf("%w: --workdir must be an absolute path inside the sandbox (got %q)", types.ErrInvalidConfig, o.Workdir)
	}
	o.Workdir = path.Clean(o.Workdir)
	o.OutputPath = strings.TrimSpace(firstNonEmpty(o.OutputPath, runDefaultOutput))
	if err := validateRunOutputPath(o.OutputPath, o.Workdir, o.volumes); err != nil {
		return err
	}
	o.OutputPath = path.Clean(o.OutputPath)
	o.CollectDir = strings.TrimSpace(o.CollectDir)

	o.inputs = nil
	seen := map[string]string{}
	for _, spec := range o.Inputs {
		in, err := parseRunInput(spec)
		if err != nil {
			return err
		}
		if in.Remote == o.OutputPath || strings.HasPrefix(in.Remote, o.OutputPath+"/") {
			return fmt.Errorf("%w: --input %s would land in --output %s, which is emptied before work starts", types.ErrInvalidConfig, spec, o.OutputPath)
		}
		if prev, dup := seen[in.Remote]; dup {
			return fmt.Errorf("%w: --input %s and %s both target %s", types.ErrInvalidConfig, prev, spec, in.Remote)
		}
		seen[in.Remote] = spec
		o.inputs = append(o.inputs, in)
	}
	return nil
}

// readRunItems reads one item per line, skipping blank lines and # comments.
func readRunItems(file string) ([]string, error) {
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

// runProtectedPaths may never be used as --output, which modalbox empties.
var runProtectedPaths = map[string]bool{
	"/": true, "/home": true, "/home/dev": true, "/root": true, "/tmp": true, "/etc": true, "/usr": true,
	"/var": true, "/opt": true, "/bin": true, "/sbin": true, "/lib": true, "/lib64": true, "/srv": true,
	"/mnt": true, "/media": true, "/proc": true, "/sys": true, "/dev": true, "/run": true, "/boot": true,
	"/home/dev/.ssh": true, "/home/dev/.local": true, "/home/dev/.cache": true, "/home/dev/.config": true,
}

// validateRunOutputPath rejects output directories that are unsafe to empty:
// system and home directories, anything containing the work directory, and
// anything on or above a Modal Volume (shared by every sandbox, so one
// sandbox emptying it would delete the others' results).
func validateRunOutputPath(out, workdir string, volumes []types.VolumeMount) error {
	if !path.IsAbs(out) {
		return fmt.Errorf("%w: --output must be an absolute path inside the sandbox (got %q)", types.ErrInvalidConfig, out)
	}
	clean := path.Clean(out)
	within := func(p, dir string) bool { return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") }
	if runProtectedPaths[clean] {
		return fmt.Errorf("%w: --output %s cannot be used: modalbox empties the output directory, so it must be a directory of its own (e.g. %s)", types.ErrInvalidConfig, clean, runDefaultOutput)
	}
	if within(workdir, clean) {
		return fmt.Errorf("%w: --output %s contains the work directory %s, and modalbox empties the output directory", types.ErrInvalidConfig, clean, workdir)
	}
	for _, v := range volumes {
		mount := path.Clean(v.MountPath)
		if within(clean, mount) || within(mount, clean) {
			return fmt.Errorf("%w: --output %s is on Modal Volume %s (%s); a volume is shared by every sandbox, so emptying it per sandbox would delete other sandboxes' results. Use a local directory such as %s", types.ErrInvalidConfig, clean, v.Name, mount, runDefaultOutput)
		}
	}
	return nil
}

// parseRunInput parses LOCAL[:REMOTE]. The remote part is recognized only
// after the last ':' and only when it is an absolute path, so Windows paths
// such as C:\data work.
func parseRunInput(spec string) (runInput, error) {
	local, remote := spec, ""
	if i := strings.LastIndex(spec, ":"); i > 0 && strings.HasPrefix(spec[i+1:], "/") {
		local, remote = spec[:i], spec[i+1:]
	}
	local = strings.TrimSpace(local)
	if local == "" {
		return runInput{}, fmt.Errorf("%w: --input %q has no local path", types.ErrInvalidConfig, spec)
	}
	fi, err := os.Stat(local)
	if err != nil {
		return runInput{}, fmt.Errorf("--input %s: %w", spec, err)
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return runInput{}, fmt.Errorf("%w: --input %s is neither a file nor a directory", types.ErrInvalidConfig, local)
	}
	if remote == "" {
		base := filepath.Base(filepath.Clean(local))
		if base == "." || base == ".." || base == string(filepath.Separator) || base == "" {
			return runInput{}, fmt.Errorf("%w: --input %s needs an explicit remote path (LOCAL:/abs/remote/path)", types.ErrInvalidConfig, spec)
		}
		remote = runDefaultInputDir + "/" + base
	}
	remote = path.Clean(remote)
	if !path.IsAbs(remote) || remote == "/" || strings.ContainsAny(remote, "\x00\n") {
		return runInput{}, fmt.Errorf("%w: --input remote path %q must be an absolute path other than /", types.ErrInvalidConfig, remote)
	}
	return runInput{Local: local, Remote: remote, isDir: fi.IsDir()}, nil
}

func runSandboxName(base, runID string, index int) string {
	return fmt.Sprintf("%s-%s-%d", base, runID, index)
}

// newRunID returns a short random lowercase id.
func newRunID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, runIDLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	for i, b := range buf {
		buf[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(buf), nil
}

// runDeps are the collaborators runRun needs; tests substitute fakes.
type runDeps struct {
	Store     types.Store
	Lifecycle types.LifecycleClient
	// BaseOpts supplies AppName, SSHPubKey, the init scripts, and the default
	// Image (config default_image) shared by every sandbox.
	BaseOpts types.CreateOpts
	Out      io.Writer
	ErrOut   io.Writer
	Pause    func(ctx context.Context, box *types.Box) (*types.Box, error)
	Remove   func(ctx context.Context, box *types.Box, errOut io.Writer) error
	// AfterTimeout bounds teardown of each sandbox (default 5m).
	AfterTimeout time.Duration
	// NewRunID generates run ids (default newRunID).
	NewRunID func() (string, error)
	// InterruptGrace overrides runInterruptGrace (tests).
	InterruptGrace time.Duration
}

func (d *runDeps) fillDefaults() {
	if d.Out == nil {
		d.Out = io.Discard
	}
	if d.ErrOut == nil {
		d.ErrOut = io.Discard
	}
	if d.Pause == nil {
		d.Pause = func(ctx context.Context, b *types.Box) (*types.Box, error) {
			return pauseLocalBox(ctx, b, d.Store, d.Lifecycle)
		}
	}
	if d.Remove == nil {
		d.Remove = func(ctx context.Context, b *types.Box, errOut io.Writer) error {
			return removeLocalBox(ctx, b, d.Store, d.Lifecycle, false, errOut)
		}
	}
	if d.NewRunID == nil {
		d.NewRunID = newRunID
	}
	if d.InterruptGrace <= 0 {
		d.InterruptGrace = runInterruptGrace
	}
}

// runSandbox tracks one sandbox through create, prepare, work, collect, and
// --after. Create and --after state lives in the embedded fanout.Member.
type runSandbox struct {
	*fanout.Member

	PrepareError string
	// Per-sandbox mode.
	ExitCode     *int
	CommandError string
	DurationMS   int64
	ran          bool
	// Items mode.
	ItemsDone   int
	ItemsFailed int
	// Retired is set when the sandbox stopped taking items because it could
	// no longer run commands.
	Retired string

	Output       string
	CollectNote  string
	CollectError string
}

func (s *runSandbox) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Index        int    `json:"index"`
		Name         string `json:"name"`
		SandboxID    string `json:"sandbox_id,omitempty"`
		Status       string `json:"status"`
		CreateError  string `json:"create_error,omitempty"`
		PrepareError string `json:"prepare_error,omitempty"`
		ExitCode     *int   `json:"exit_code,omitempty"`
		CommandError string `json:"command_error,omitempty"`
		DurationMS   int64  `json:"duration_ms,omitempty"`
		ItemsDone    int    `json:"items_done,omitempty"`
		ItemsFailed  int    `json:"items_failed,omitempty"`
		Retired      string `json:"retired,omitempty"`
		Output       string `json:"output,omitempty"`
		CollectNote  string `json:"collect_note,omitempty"`
		CollectError string `json:"collect_error,omitempty"`
		AfterError   string `json:"after_error,omitempty"`
	}{
		s.Index, s.Name, s.SandboxID, s.Status, s.CreateError, s.PrepareError, s.ExitCode, s.CommandError,
		s.DurationMS, s.ItemsDone, s.ItemsFailed, s.Retired, s.Output, s.CollectNote, s.CollectError, s.AfterError,
	})
}

// runResult is the summary rendered as a table or JSON.
type runResult struct {
	RunID          string            `json:"run_id"`
	Mode           string            `json:"mode"`
	Command        []string          `json:"command"`
	From           string            `json:"from,omitempty"`
	Image          string            `json:"image,omitempty"`
	Profile        string            `json:"profile"`
	GPU            string            `json:"gpu,omitempty"`
	Count          int               `json:"count"`
	After          string            `json:"after"`
	MaxRuntimeSecs int               `json:"max_runtime_secs"`
	TimeoutSecs    int               `json:"timeout_secs,omitempty"`
	Retries        int               `json:"retries,omitempty"`
	OutputPath     string            `json:"output_path"`
	CollectDir     string            `json:"collect_dir,omitempty"`
	Inputs         []runInput        `json:"inputs,omitempty"`
	Tags           map[string]string `json:"tags,omitempty"`
	EstHourlyUSD   float64           `json:"est_hourly_usd"`
	Interrupted    bool              `json:"interrupted"`
	OK             bool              `json:"ok"`
	Problems       []string          `json:"problems,omitempty"`
	Sandboxes      []*runSandbox     `json:"sandboxes"`
	Items          []*fanout.Item    `json:"items,omitempty"`
}

// runner holds the state of one `modalbox run` invocation.
type runner struct {
	deps    runDeps
	opts    runOptions
	console *fanout.Console
	fleet   *fanout.Fleet
	queue   *fanout.Queue
	res     *runResult
	// collectRoot is CollectDir/<run id> ("" without --collect).
	collectRoot string
}

// runRun creates the sandboxes, runs the work, collects outputs, applies
// --after to each sandbox as soon as its work is over, and renders the
// summary. It returns a non-nil error unless every sandbox was created, every
// command or item succeeded, and collection and teardown worked.
func runRun(ctx context.Context, deps runDeps, opts runOptions) error {
	if err := opts.normalize(); err != nil {
		return err
	}
	deps.fillDefaults()
	st, lc := deps.Store, deps.Lifecycle

	var envVars map[string]string
	if f := strings.TrimSpace(opts.EnvFile); f != "" {
		var err error
		if envVars, err = core.ParseEnvFile(f); err != nil {
			return err
		}
	}

	runID, names, err := allocateRunNames(ctx, st, deps.NewRunID, opts)
	if err != nil {
		return err
	}
	opts.RunID = runID

	template := types.CreateOpts{
		Profile:          types.ProfileName(opts.Profile),
		GPU:              opts.GPU,
		IdleSecs:         opts.idleSecs,
		SessionSecs:      int(opts.MaxRuntime / time.Second),
		ExtraPorts:       opts.ports,
		Secrets:          opts.Secrets,
		Volumes:          opts.volumes,
		EnvVars:          envVars,
		Image:            firstNonEmpty(opts.Image, deps.BaseOpts.Image),
		AppName:          deps.BaseOpts.AppName,
		SSHPubKey:        deps.BaseOpts.SSHPubKey,
		InitScript:       deps.BaseOpts.InitScript,
		DockerLazyScript: deps.BaseOpts.DockerLazyScript,
	}
	members := make([]*fanout.Member, 0, len(names))
	sandboxes := make([]*runSandbox, 0, len(names))
	var hourly float64
	for i, name := range names {
		o := template
		o.Name = name
		resolved, _, err := core.ResolveCreateOpts(o)
		if err != nil {
			return err
		}
		hourly += types.EstimateHourlyRate(&types.Box{Status: types.StatusRunning, Profile: resolved.Profile, GPU: resolved.GPU})
		m := fanout.NewMember(i, name, resolved)
		members = append(members, m)
		sandboxes = append(sandboxes, &runSandbox{Member: m})
	}
	first := members[0].Opts

	console := fanout.NewConsole(deps.Out, deps.ErrOut, opts.JSON)
	r := &runner{deps: deps, opts: opts, console: console}
	if opts.items != nil {
		r.queue = fanout.NewQueue(opts.items, opts.Retries)
	}

	work := "command once per sandbox"
	if opts.items != nil {
		work = fmt.Sprintf("%s over %s, retries=%d", fanout.Plural(len(opts.items), "item", "items"), fanout.Plural(len(names), "worker", "workers"), opts.Retries)
	}
	gpu := ""
	if first.GPU != "" {
		gpu = " gpu=" + first.GPU
	}
	console.Progressf("Plan: run %s: %s [%s] profile=%s%s parallel=%d after=%s max-runtime=%s (%s; command: %s); est. ~$%.2f/hr combined while running",
		runID, fanout.Plural(len(names), "sandbox", "sandboxes"), strings.Join(names, ", "), first.Profile, gpu, opts.Parallel, opts.After,
		opts.MaxRuntime, work, runCommandSummary(opts.Command), hourly)
	if opts.countNote != "" {
		console.Progressf("Note: %s.", opts.countNote)
	}
	if first.Profile == types.ProfileGPU {
		console.Progressf("Note: gpu sandboxes have a %s idle timeout. Whether a running command counts as activity for it is unverified; if a long command is cut off early, this is the first suspect.", formatDurationShort(first.IdleSecs))
	}

	imageID, imageLabel, err := runSourceImage(ctx, st, lc, opts, first.Image, len(names), console)
	if err != nil {
		return err
	}
	for _, m := range members {
		m.Opts.Image = imageID
	}

	r.res = &runResult{
		RunID:          runID,
		Mode:           opts.mode(),
		Command:        opts.Command,
		From:           opts.From,
		Image:          imageID,
		Profile:        string(first.Profile),
		GPU:            first.GPU,
		Count:          len(names),
		After:          opts.After,
		MaxRuntimeSecs: int(opts.MaxRuntime / time.Second),
		TimeoutSecs:    int(opts.Timeout / time.Second),
		Retries:        opts.Retries,
		OutputPath:     opts.OutputPath,
		Inputs:         opts.inputs,
		Tags:           opts.Tags,
		EstHourlyUSD:   hourly,
		Sandboxes:      sandboxes,
	}
	if opts.CollectDir != "" {
		r.collectRoot = filepath.Join(opts.CollectDir, runID)
		r.res.CollectDir = r.collectRoot
		if err := os.MkdirAll(r.collectRoot, 0o755); err != nil {
			return fmt.Errorf("create collect directory: %w", err)
		}
	}

	r.fleet = &fanout.Fleet{
		Deps: fanout.Deps{
			Store:     st,
			Lifecycle: lc,
			Persist: func(ctx context.Context, box *types.Box, detail string, errOut io.Writer) error {
				return persistCreatedBox(ctx, st, lc, box, detail, errOut)
			},
			Pause:        deps.Pause,
			Remove:       deps.Remove,
			AfterTimeout: deps.AfterTimeout,
		},
		Console:      console,
		Members:      members,
		Parallel:     opts.Parallel,
		Noun:         "Sandboxes",
		CreatingNote: imageLabel,
		CreateDetail: func(_ *fanout.Member, box *types.Box) string {
			detail := fmt.Sprintf("run %s profile=%s runtime=%s sandbox=%s max-runtime=%s", runID, box.Profile, box.Runtime, box.SandboxID, opts.MaxRuntime)
			if box.GPU != "" {
				detail += " gpu=" + box.GPU
			}
			if imageID != "" {
				detail += " image=" + imageID
			}
			return detail
		},
		InterruptGrace: deps.InterruptGrace,
		OrphanHint:     fmt.Sprintf(" Modal ends such a sandbox by itself after --max-runtime (%s).", opts.MaxRuntime),
		ReportKept:     true,
	}

	stopNotice := context.AfterFunc(ctx, func() {
		console.Progressf("Interrupted: stopping commands, letting in-flight creates finish (up to %s), and applying --after=%s to every sandbox...", deps.InterruptGrace, opts.After)
		if r.queue != nil {
			r.queue.Stop()
		}
	})
	defer stopNotice()

	bySandbox := make(map[*fanout.Member]*runSandbox, len(sandboxes))
	for _, s := range sandboxes {
		bySandbox[s.Member] = s
	}
	r.fleet.Create(ctx, func(m *fanout.Member) {
		r.work(ctx, bySandbox[m])
		r.fleet.ApplyAfterOne(ctx, m, opts.After)
	})
	// Anything not torn down yet (e.g. a work goroutine that bailed out).
	r.fleet.ApplyAfter(ctx, opts.After)

	if r.queue != nil {
		r.queue.Close()
		r.res.Items = r.queue.Items()
	}
	r.res.Interrupted = ctx.Err() != nil
	problems := r.problems()
	r.res.OK = len(problems) == 0
	r.res.Problems = problems
	r.fleet.ReportLeftovers(r.res.Interrupted, opts.After)

	if opts.JSON {
		enc := json.NewEncoder(deps.Out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r.res); err != nil {
			return err
		}
	} else {
		renderRunSummary(deps.Out, r.res)
	}
	if len(problems) > 0 {
		return fmt.Errorf("run %s finished with %d problem(s): %s", runID, len(problems), strings.Join(problems, "; "))
	}
	return nil
}

// allocateRunNames picks a run id whose sandbox names are all free (a
// generated id is regenerated on the unlikely collision).
func allocateRunNames(ctx context.Context, st types.Store, gen func() (string, error), opts runOptions) (string, []string, error) {
	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("list boxes: %w", err)
	}
	existing := make(map[string]bool, len(boxes))
	for _, b := range boxes {
		if b != nil {
			existing[b.Name] = true
		}
	}
	for attempt := 0; attempt < 5; attempt++ {
		runID := opts.RunID
		if runID == "" {
			if runID, err = gen(); err != nil {
				return "", nil, fmt.Errorf("generate run id: %w", err)
			}
		}
		names := make([]string, opts.Count)
		free := true
		for i := range names {
			names[i] = runSandboxName(opts.BaseName, runID, i)
			if err := types.ValidateBoxName(names[i]); err != nil {
				return "", nil, fmt.Errorf("sandbox name %q: %w", names[i], err)
			}
			free = free && !existing[names[i]]
		}
		if free {
			return runID, names, nil
		}
		if opts.RunID != "" {
			return "", nil, fmt.Errorf("%w: sandboxes of run %s already exist (see `modalbox ls`)", types.ErrBoxExists, runID)
		}
	}
	return "", nil, fmt.Errorf("could not find a free run id after 5 attempts")
}

// runSourceImage resolves what every sandbox starts from: --from (taking one
// snapshot of a running box, like `up --from` and fork), --image, the
// configured default image, or the built-in image. It returns the image (""
// for the built-in one) and a label for progress lines.
func runSourceImage(ctx context.Context, st types.Store, lc types.LifecycleClient, opts runOptions, fallback string, count int, console *fanout.Console) (string, string, error) {
	if opts.From == "" {
		if fallback == "" {
			return "", "from the default image", nil
		}
		return fallback, "from image " + fallback, nil
	}
	imageID, box, err := resolveFromSource(ctx, opts.From, st)
	if err != nil {
		return "", "", err
	}
	if box != nil {
		console.Progressf("Snapshotting source box %q once for all %d sandbox(es)...", box.Name, count)
		imageID, err = snapshotSourceBox(ctx, lc, box)
		if err != nil {
			_ = st.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("run snapshot failed: %v", err))
			return "", "", err
		}
		_ = st.LogEvent(ctx, box.Name, types.EventSnapshot, fmt.Sprintf("image=%s run sandboxes=%d", imageID, count))
	} else {
		console.Progressf("Using %s for --from %s.", imageID, opts.From)
	}
	return imageID, "from snapshot " + imageID, nil
}

// work runs everything a created sandbox has to do before --after.
func (r *runner) work(ctx context.Context, s *runSandbox) {
	if ctx.Err() != nil {
		if r.queue == nil {
			s.CommandError = fanout.ErrInterrupted
		}
		return
	}
	if err := r.prepare(ctx, s); err != nil {
		if ctx.Err() != nil {
			s.PrepareError = fanout.ErrInterrupted
		} else {
			s.PrepareError = err.Error()
		}
		r.console.Progressf("[%s] prepare failed: %s", s.Name, s.PrepareError)
		return
	}
	if r.queue == nil {
		r.runOnce(ctx, s)
		return
	}
	r.runWorker(ctx, s)
}

// prepare empties the output directory and copies the inputs in.
func (r *runner) prepare(ctx context.Context, s *runSandbox) error {
	if err := r.cleanOutput(ctx, s); err != nil {
		return err
	}
	for _, in := range r.opts.inputs {
		start := time.Now()
		res, err := r.upload(ctx, s, in)
		if err != nil {
			return fmt.Errorf("--input %s: %w", in.Local, err)
		}
		note := ""
		if res.Skipped > 0 {
			note = fmt.Sprintf(" (skipped %d special file(s): %s)", res.Skipped, strings.Join(res.Notes, "; "))
		}
		r.console.Progressf("[%s] copied %s to %s: %d file(s), %d bytes in %s%s", s.Name, in.Local, in.Remote, res.Files, res.Bytes, fanout.FormatDuration(time.Since(start)), note)
	}
	return nil
}

func (r *runner) cleanOutput(ctx context.Context, s *runSandbox) error {
	pctx, cancel := context.WithTimeout(ctx, runPrepareTimeout)
	defer cancel()
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", runPrepareScript, "modalbox-run-prepare", r.opts.OutputPath})
	code, stderr, err := fanout.ExecCapture(pctx, r.deps.Lifecycle, s.Box, argv, nil, runPrepareTimeout, io.Discard)
	if err != nil {
		return fmt.Errorf("prepare output directory %s: %w", r.opts.OutputPath, err)
	}
	if code != 0 {
		return fmt.Errorf("prepare output directory %s: %w", r.opts.OutputPath, fanout.ExitErrorWithStderr(code, stderr))
	}
	return nil
}

// upload streams one input into the sandbox as a tar archive on stdin.
func (r *runner) upload(ctx context.Context, s *runSandbox, in runInput) (fanout.TarResult, error) {
	destDir, fileName := in.Remote, ""
	if !in.isDir {
		destDir, fileName = path.Dir(in.Remote), path.Base(in.Remote)
	}
	pr, pw := io.Pipe()
	resC := make(chan fanout.TarResult, 1)
	go func() {
		res, err := fanout.WriteTar(pw, in.Local, fileName)
		resC <- res
		_ = pw.CloseWithError(err)
	}()

	uctx, cancel := context.WithTimeout(ctx, runTransferTimeout)
	defer cancel()
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", runUploadScript, "modalbox-run-input", destDir})
	code, stderr, err := fanout.ExecWithStdin(uctx, r.deps.Lifecycle, s.Box, argv, nil, runTransferTimeout, pr, io.Discard)
	_ = pr.CloseWithError(io.ErrClosedPipe) // unblock the archiver if the exec ended early
	res := <-resC
	if err != nil {
		return res, err
	}
	if code != 0 {
		return res, fanout.ExitErrorWithStderr(code, stderr)
	}
	return res, nil
}

// baseEnv is the environment every command run sees.
func (r *runner) baseEnv(s *runSandbox) map[string]string {
	return map[string]string{
		"MODALBOX_RUN_ID":    r.opts.RunID,
		"MODALBOX_RUN_INDEX": fmt.Sprint(s.Index),
		"MODALBOX_RUN_COUNT": fmt.Sprint(r.res.Count),
		"MODALBOX_RUN_NAME":  s.Name,
		"MODALBOX_OUTPUT":    r.opts.OutputPath,
	}
}

// runOnce is per-sandbox mode: the command runs once, then the output is
// collected into <collect>/<run id>/<sandbox name>.
func (r *runner) runOnce(ctx context.Context, s *runSandbox) {
	r.console.Progressf("[%s] running in %s", s.Name, r.opts.Workdir)
	start := time.Now()
	code, started, err := fanout.StreamCommand(ctx, r.deps.Lifecycle, s.Box, core.DevArgv(r.opts.Workdir, r.opts.Command),
		r.baseEnv(s), r.opts.Timeout, r.console.LiveWriter(s.Name), r.console.StderrWriter(s.Name))
	s.ran = started
	s.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		s.CommandError = err.Error()
		r.console.Progressf("[%s] %s", s.Name, s.CommandError)
	} else {
		s.ExitCode = &code
		r.console.Progressf("[%s] exited %d after %s", s.Name, code, fanout.FormatDuration(time.Duration(s.DurationMS)*time.Millisecond))
	}
	if r.collectRoot == "" || !started || ctx.Err() != nil {
		return
	}
	s.Output, s.CollectNote, s.CollectError = r.collect(ctx, s, s.Name)
}

// runWorker is items mode: take items from the shared queue until none is
// left for this sandbox.
func (r *runner) runWorker(ctx context.Context, s *runSandbox) {
	q := r.queue
	q.Join(s.Name)
	defer q.Leave(s.Name)
	width := len(fmt.Sprint(len(q.Items()) - 1))

	for first := true; ; first = false {
		it, ok := q.Next(ctx, s.Name)
		if !ok {
			return
		}
		label := fmt.Sprintf("%s #%d", s.Name, it.Index)
		att := fanout.Attempt{Sandbox: s.Name}
		start := time.Now()

		var code int
		var started bool
		var err error
		if !first {
			err = r.cleanOutput(ctx, s)
		}
		if err == nil {
			env := r.baseEnv(s)
			env["MODALBOX_ITEM"] = it.Value
			env["MODALBOX_ITEM_INDEX"] = fmt.Sprint(it.Index)
			argv := make([]string, len(r.opts.Command))
			for i, a := range r.opts.Command {
				argv[i] = strings.ReplaceAll(a, "{}", it.Value)
			}
			r.console.Progressf("[%s] item %q", label, it.Value)
			code, started, err = fanout.StreamCommand(ctx, r.deps.Lifecycle, s.Box, core.DevArgv(r.opts.Workdir, argv),
				env, r.opts.Timeout, r.console.LiveWriter(label), r.console.StderrWriter(label))
		}
		att.DurationMS = time.Since(start).Milliseconds()

		switch {
		case ctx.Err() != nil:
			att.Error = fanout.ErrInterrupted
			q.Interrupt(it, att)
			return
		case !started && !r.healthy(ctx, s):
			// The sandbox cannot run commands any more (ended, idled out,
			// hit --max-runtime): hand the item back without using a retry.
			att.Error = err.Error()
			q.Release(it, att)
			s.Retired = err.Error()
			r.console.Progressf("[%s] cannot run commands (%v); this sandbox stops taking items and item #%d goes back to the queue", s.Name, err, it.Index)
			return
		}

		if err != nil {
			att.Error = err.Error()
		} else {
			att.ExitCode = &code
		}
		ok = err == nil && code == 0
		final := q.Finish(it, att, ok)
		dur := fanout.FormatDuration(time.Duration(att.DurationMS) * time.Millisecond)
		switch {
		case ok:
			s.ItemsDone++
			r.console.Progressf("[%s] done after %s", label, dur)
		default:
			s.ItemsFailed++
			what := att.Error
			if what == "" {
				what = fmt.Sprintf("exit %d", code)
			}
			if final {
				r.console.Progressf("[%s] failed (%s) after %s; no retries left", label, what, dur)
			} else {
				r.console.Progressf("[%s] failed (%s) after %s; re-queued", label, what, dur)
			}
		}
		if final && started && r.collectRoot != "" {
			it.Output, it.CollectNote, it.CollectError = r.collect(ctx, s, runItemLabel(it, width))
		}
	}
}

// healthy reports whether the sandbox can still run a trivial command, to
// tell a broken sandbox from a command that could not start.
func (r *runner) healthy(ctx context.Context, s *runSandbox) bool {
	pctx, cancel := context.WithTimeout(ctx, runProbeTimeout)
	defer cancel()
	code, _, err := fanout.ExecCapture(pctx, r.deps.Lifecycle, s.Box, []string{"true"}, nil, runProbeTimeout, io.Discard)
	return err == nil && code == 0
}

var runSlugUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// runItemLabel is the collect directory name of an item: item-<index>-<slug>.
func runItemLabel(it *fanout.Item, width int) string {
	slug := runSlugUnsafe.ReplaceAllString(it.Value, "_")
	slug = strings.Trim(slug, "._-")
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "._-")
	}
	label := fmt.Sprintf("item-%0*d", width, it.Index)
	if slug != "" {
		label += "-" + slug
	}
	return label
}

// collect fetches the output directory as a tar stream and extracts it
// safely into <collect root>/<label>. Extraction goes to a temporary
// directory first; on failure whatever arrived is kept as <label>.partial.
func (r *runner) collect(ctx context.Context, s *runSandbox, label string) (output, note, errText string) {
	dest := filepath.Join(r.collectRoot, label)
	fail := func(err error) (string, string, string) {
		r.console.Progressf("[%s] collect failed: %v", s.Name, err)
		return "", "", err.Error()
	}
	if _, err := os.Lstat(dest); err == nil {
		return fail(fmt.Errorf("%s already exists", dest))
	}
	tmp, err := os.MkdirTemp(r.collectRoot, "."+label+".tmp-*")
	if err != nil {
		return fail(fmt.Errorf("create %s: %w", r.collectRoot, err))
	}

	pr, pw := io.Pipe()
	type extracted struct {
		res fanout.TarResult
		err error
	}
	done := make(chan extracted, 1)
	go func() {
		res, err := fanout.ExtractTar(pr, tmp)
		_, _ = io.Copy(io.Discard, pr) // keep the remote stream flowing after an error
		done <- extracted{res, err}
	}()
	cctx, cancel := context.WithTimeout(ctx, runTransferTimeout)
	defer cancel()
	argv := core.DevArgv("/", []string{"/bin/bash", "-c", runCollectScript, "modalbox-run-collect", r.opts.OutputPath})
	code, stderr, execErr := fanout.ExecCapture(cctx, r.deps.Lifecycle, s.Box, argv, nil, runTransferTimeout, pw)
	_ = pw.Close()
	x := <-done

	var problem error
	switch {
	case execErr != nil:
		problem = execErr
	case code != 0 && code != 1:
		problem = fanout.ExitErrorWithStderr(code, stderr)
	case x.err != nil:
		problem = x.err
	}
	got := x.res.Files + x.res.Links + x.res.Dirs
	if problem != nil {
		if got == 0 {
			_ = os.RemoveAll(tmp)
			return fail(problem)
		}
		partial := dest + ".partial"
		if err := os.Rename(tmp, partial); err != nil {
			return fail(fmt.Errorf("%v (and keeping the partial output failed: %v)", problem, err))
		}
		return fail(fmt.Errorf("%v (partial output kept in %s)", problem, partial))
	}
	if got == 0 {
		_ = os.RemoveAll(tmp)
		r.console.Progressf("[%s] %s is empty; nothing collected", s.Name, r.opts.OutputPath)
		return "", "no output files", ""
	}
	if err := os.Rename(tmp, dest); err != nil {
		return fail(fmt.Errorf("save output: %w", err))
	}
	var notes []string
	if code == 1 {
		notes = append(notes, "tar reported files that changed while being read")
	}
	if x.res.Skipped > 0 {
		notes = append(notes, fmt.Sprintf("skipped %d unsafe or special entries: %s", x.res.Skipped, strings.Join(x.res.Notes, "; ")))
	}
	r.console.Progressf("[%s] collected %d file(s), %d bytes into %s", s.Name, x.res.Files, x.res.Bytes, dest)
	for _, n := range notes {
		r.console.Progressf("[%s] note: %s", s.Name, n)
	}
	return dest, strings.Join(notes, "; "), ""
}

// problems lists everything that makes the run exit non-zero.
func (r *runner) problems() []string {
	res := r.res
	var problems []string
	if res.Interrupted {
		problems = append(problems, "interrupted")
	}
	for _, s := range res.Sandboxes {
		if s.CreateError != "" {
			problems = append(problems, fmt.Sprintf("%s: create failed (%s)", s.Name, s.CreateError))
			continue
		}
		switch {
		case s.PrepareError != "":
			problems = append(problems, fmt.Sprintf("%s: prepare failed (%s)", s.Name, s.PrepareError))
		case s.CommandError != "":
			problems = append(problems, fmt.Sprintf("%s: %s", s.Name, s.CommandError))
		case s.ExitCode != nil && *s.ExitCode != 0:
			problems = append(problems, fmt.Sprintf("%s: exit %d", s.Name, *s.ExitCode))
		}
		if s.Retired != "" {
			problems = append(problems, fmt.Sprintf("%s: stopped taking items (%s)", s.Name, s.Retired))
		}
		if s.CollectError != "" {
			problems = append(problems, fmt.Sprintf("%s: collect failed (%s)", s.Name, s.CollectError))
		}
		if s.AfterError != "" {
			problems = append(problems, fmt.Sprintf("%s: --after %s failed (%s)", s.Name, res.After, s.AfterError))
		}
	}
	for _, it := range res.Items {
		switch it.Status {
		case fanout.ItemFailed:
			what := "failed"
			if a := it.LastAttempt(); a != nil && a.ExitCode != nil {
				what = fmt.Sprintf("exit %d", *a.ExitCode)
			} else if a != nil && a.Error != "" {
				what = a.Error
			}
			problems = append(problems, fmt.Sprintf("item #%d %q: %s after %s", it.Index, it.Value, what, fanout.Plural(len(it.Attempts), "attempt", "attempts")))
		case fanout.ItemNotRun:
			problems = append(problems, fmt.Sprintf("item #%d %q: not run (no sandbox left to run it)", it.Index, it.Value))
		}
		if it.CollectError != "" {
			problems = append(problems, fmt.Sprintf("item #%d: collect failed (%s)", it.Index, it.CollectError))
		}
	}
	return problems
}

func renderRunSummary(w io.Writer, res *runResult) {
	from := "the default image"
	if res.Image != "" {
		from = res.Image
	}
	fmt.Fprintf(w, "Run %s: %s from %s (after=%s)\n\n", res.RunID, fanout.Plural(res.Count, "sandbox", "sandboxes"), from, res.After)

	tw := newSummaryTable(w)
	if res.Mode == runModeItems {
		fmt.Fprintln(tw, "NAME\tSANDBOX\tSTATUS\tITEMS")
		for _, s := range res.Sandboxes {
			items := "-"
			if s.Created() || s.ItemsDone+s.ItemsFailed > 0 {
				items = fmt.Sprintf("%d done, %d failed", s.ItemsDone, s.ItemsFailed)
				if s.PrepareError != "" {
					items = "prepare failed"
				} else if s.Retired != "" {
					items += " (stopped: sandbox unusable)"
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, dashIfEmpty(s.SandboxID), s.Status, items)
		}
		_ = tw.Flush()

		fmt.Fprintln(w)
		tw = newSummaryTable(w)
		fmt.Fprintln(tw, "#\tITEM\tSTATUS\tEXIT\tTRIES\tSANDBOX\tDURATION\tOUTPUT")
		for _, it := range res.Items {
			exit, sandbox, dur := "-", "-", "-"
			if a := it.LastAttempt(); a != nil {
				sandbox = a.Sandbox
				dur = fanout.FormatDuration(time.Duration(a.DurationMS) * time.Millisecond)
				switch {
				case a.ExitCode != nil:
					exit = fmt.Sprint(*a.ExitCode)
				case strings.HasPrefix(a.Error, "timed out"):
					exit = "timeout"
				case a.Error == fanout.ErrInterrupted:
					exit = "interrupted"
				case a.Error != "":
					exit = "error"
				}
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", it.Index, runTruncate(it.Value, 40), it.Status, exit, len(it.Attempts), sandbox, dur, runOutputColumn(it.Output, it.CollectNote, it.CollectError))
		}
		_ = tw.Flush()
	} else {
		fmt.Fprintln(tw, "NAME\tSANDBOX\tSTATUS\tEXIT\tDURATION\tOUTPUT")
		for _, s := range res.Sandboxes {
			dur := "-"
			if s.ran {
				dur = fanout.FormatDuration(time.Duration(s.DurationMS) * time.Millisecond)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, dashIfEmpty(s.SandboxID), s.Status, runExitColumn(s), dur, runOutputColumn(s.Output, s.CollectNote, s.CollectError))
		}
		_ = tw.Flush()
	}
	if res.CollectDir != "" {
		fmt.Fprintf(w, "\nOutputs collected under %s\n", res.CollectDir)
	}
}

func runExitColumn(s *runSandbox) string {
	switch {
	case s.ExitCode != nil:
		return fmt.Sprint(*s.ExitCode)
	case s.PrepareError != "":
		return "prepare failed"
	case s.CommandError == fanout.ErrInterrupted:
		return "interrupted"
	case strings.HasPrefix(s.CommandError, "timed out"):
		return "timeout"
	case s.CommandError != "":
		return "error"
	default:
		return "-"
	}
}

func runOutputColumn(output, note, errText string) string {
	switch {
	case errText != "":
		return "(collect failed)"
	case output != "":
		return output
	case note != "":
		return "(" + note + ")"
	default:
		return "-"
	}
}

func newSummaryTable(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
}

// runCommandSummary renders argv on one line for progress output.
func runCommandSummary(argv []string) string {
	return runTruncate(strings.Join(strings.Fields(strings.Join(argv, " ")), " "), 120)
}

func runTruncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
