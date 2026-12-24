package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
	"github.com/Sethu-madhav/modalbox/internal/userfile"
)

// ClientName identifies a supported local AI/editor client for one-command setup.
type ClientName string

const (
	ClientClaudeDesktop ClientName = "claude-desktop"
	ClientClaudeCode    ClientName = "claude-code"
	ClientCodex         ClientName = "codex"
	ClientCursor        ClientName = "cursor"
	ClientAll           ClientName = "all"
)

const (
	statusConfigured = "configured"
	statusRemoved    = "removed"
	statusDryRun     = "dry-run"
	statusSkipped    = "skipped"

	mcpServerName = "modalbox"
)

var individualClients = []ClientName{
	ClientClaudeDesktop,
	ClientClaudeCode,
	ClientCodex,
	ClientCursor,
}

// Options configures one-command client setup or uninstallation.
type Options struct {
	BinaryPath     string
	ConfigPath     string // optional override for JSON/TOML client config path (single client)
	SSHConfigPath  string // optional override for ~/.ssh/config (used by codex/cursor)
	IdentityFile   string
	KnownHostsPath string
	ControlPath    string
	ForwardAgent   bool
	// AllowDirs are absolute directories to register as `modalbox mcp
	// --allow-dir`. Empty keeps those of the client's existing registration.
	AllowDirs []string
	Uninstall bool
	DryRun    bool
	// Warn, if set, is told before a registration is replaced (or would be, in
	// a dry run) which settings of it are lost. It is never given their values,
	// which can be secrets.
	Warn func(client ClientName, text string)
	// Injectable command runner for tests (defaults to exec.CommandContext)
	CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)
	LookPath      func(file string) (string, error)
	GOOS          string // optional override for tests (defaults to runtime.GOOS)
	HomeDir       string // optional override for tests (defaults to os.UserHomeDir)
	AppDataDir    string // optional Windows %APPDATA% override for tests
}

// Result describes a single configuration action performed (or planned) for a client.
type Result struct {
	Client ClientName `json:"client"`
	Status string     `json:"status"` // "configured" | "removed" | "dry-run" | "skipped"
	Target string     `json:"target"` // file path or CLI command
	Detail string     `json:"detail"`
	// Registered is set when the action registers the MCP server, with
	// AllowDirs.
	Registered bool     `json:"registered,omitempty"`
	AllowDirs  []string `json:"allow_dirs,omitempty"`
	// Note is something the user should know about the registration.
	Note string `json:"note,omitempty"`
	// Snippet is a ready-to-paste configuration fragment when setup does not
	// apply the change automatically (for example, Codex when `codex` is not
	// on PATH or --config is set).
	Snippet string `json:"snippet,omitempty"`
}

// SupportedClients returns all supported client targets in canonical display order.
func SupportedClients() []ClientName {
	return []ClientName{
		ClientClaudeDesktop,
		ClientClaudeCode,
		ClientCodex,
		ClientCursor,
		ClientAll,
	}
}

// ParseClientName normalizes and validates a client name string.
func ParseClientName(raw string) (ClientName, error) {
	normalized := ClientName(strings.ToLower(strings.TrimSpace(raw)))
	switch normalized {
	case ClientClaudeDesktop, ClientClaudeCode, ClientCodex, ClientCursor, ClientAll:
		return normalized, nil
	default:
		names := make([]string, 0, len(SupportedClients()))
		for _, c := range SupportedClients() {
			names = append(names, string(c))
		}
		return "", fmt.Errorf("%w: unsupported client %q (supported: %s)", types.ErrInvalidConfig, raw, strings.Join(names, ", "))
	}
}

// DefaultClaudeDesktopConfigPath returns the platform-default path for
// Claude Desktop's claude_desktop_config.json.
func DefaultClaudeDesktopConfigPath(goos, homeDir, appDataDir string) string {
	g := strings.ToLower(strings.TrimSpace(goos))
	if g == "" {
		g = runtime.GOOS
	}
	home := strings.TrimSpace(homeDir)
	appData := strings.TrimSpace(appDataDir)

	switch g {
	case "darwin":
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		return joinOSPath("darwin", home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
	case "windows":
		base := appData
		if base == "" {
			if home != "" {
				base = joinOSPath("windows", home, "AppData", "Roaming")
			} else if envAppData := strings.TrimSpace(os.Getenv("APPDATA")); envAppData != "" {
				base = envAppData
			} else if h, err := os.UserHomeDir(); err == nil && h != "" {
				base = joinOSPath("windows", h, "AppData", "Roaming")
			}
		}
		if base == "" {
			return joinOSPath("windows", "Claude", "claude_desktop_config.json")
		}
		return joinOSPath("windows", base, "Claude", "claude_desktop_config.json")
	default:
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		return joinOSPath(g, home, ".config", "Claude", "claude_desktop_config.json")
	}
}

// Run configures (or removes) modalbox integration for the named client.
func Run(ctx context.Context, client ClientName, opts Options) ([]Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	parsed, err := ParseClientName(string(client))
	if err != nil {
		return nil, err
	}

	resolved, err := resolveOptions(opts)
	if err != nil {
		return nil, err
	}

	if parsed == ClientAll {
		if resolved.configPath != "" {
			return nil, fmt.Errorf("%w: --config cannot be used with client %q", types.ErrInvalidConfig, ClientAll)
		}
		var combined []Result
		for _, c := range individualClients {
			if err := ctx.Err(); err != nil {
				return combined, err
			}
			res, err := runSingle(ctx, c, resolved)
			if err != nil {
				return combined, fmt.Errorf("setup %s: %w", c, err)
			}
			combined = append(combined, res...)
		}
		return combined, nil
	}

	return runSingle(ctx, parsed, resolved)
}

type resolvedOptions struct {
	binaryPath     string
	configPath     string
	sshConfigPath  string
	identityFile   string
	knownHostsPath string
	controlPath    string
	forwardAgent   bool
	allowDirs      []string
	uninstall      bool
	dryRun         bool
	warn           func(client ClientName, text string)
	commandRunner  func(ctx context.Context, name string, args ...string) ([]byte, error)
	lookPath       func(file string) (string, error)
	goos           string
	homeDir        string
	appDataDir     string
	// claudeCodeConfig is where the claude CLI keeps user-scoped servers.
	claudeCodeConfig string
	// codexConfig is where the codex CLI keeps its configuration.
	codexConfig string
}

func resolveOptions(opts Options) (resolvedOptions, error) {
	g := strings.ToLower(strings.TrimSpace(opts.GOOS))
	if g == "" {
		g = runtime.GOOS
	}

	home := strings.TrimSpace(opts.HomeDir)
	homeExplicit := home != ""
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return resolvedOptions{}, fmt.Errorf("resolve home directory: %w", err)
		}
	}

	appData := strings.TrimSpace(opts.AppDataDir)
	if appData == "" && !homeExplicit && g == "windows" {
		appData = strings.TrimSpace(os.Getenv("APPDATA"))
	}

	claudeCodeConfig := joinOSPath(g, home, ".claude.json")
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" && !homeExplicit {
		claudeCodeConfig = joinOSPath(g, dir, ".claude.json")
	}

	codexConfig := joinOSPath(g, home, ".codex", "config.toml")
	if dir := strings.TrimSpace(os.Getenv("CODEX_HOME")); dir != "" && !homeExplicit {
		codexConfig = joinOSPath(g, dir, "config.toml")
	}

	binaryPath := strings.TrimSpace(opts.BinaryPath)
	if binaryPath == "" {
		binaryPath = "modalbox"
	}

	configPath := strings.TrimSpace(opts.ConfigPath)
	if configPath != "" {
		configPath = expandTildeWithHome(configPath, home, g)
	}

	sshConfigPath := strings.TrimSpace(opts.SSHConfigPath)
	if sshConfigPath == "" {
		sshConfigPath = joinOSPath(g, home, ".ssh", "config")
	} else {
		sshConfigPath = expandTildeWithHome(sshConfigPath, home, g)
	}

	runner := opts.CommandRunner
	if runner == nil {
		runner = defaultCommandRunner
	}
	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	return resolvedOptions{
		binaryPath:     binaryPath,
		configPath:     configPath,
		sshConfigPath:  sshConfigPath,
		identityFile:   strings.TrimSpace(opts.IdentityFile),
		knownHostsPath: strings.TrimSpace(opts.KnownHostsPath),
		controlPath:    strings.TrimSpace(opts.ControlPath),
		forwardAgent:   opts.ForwardAgent,
		allowDirs:      opts.AllowDirs,
		uninstall:      opts.Uninstall,
		dryRun:         opts.DryRun,
		warn:           opts.Warn,
		commandRunner:  runner,
		lookPath:       lookPath,
		goos:           g,
		homeDir:        home,
		appDataDir:     appData,

		claudeCodeConfig: claudeCodeConfig,
		codexConfig:      codexConfig,
	}, nil
}

func runSingle(ctx context.Context, client ClientName, opts resolvedOptions) ([]Result, error) {
	switch client {
	case ClientClaudeDesktop:
		return setupClaudeDesktop(opts)
	case ClientClaudeCode:
		return setupClaudeCode(ctx, opts)
	case ClientCodex:
		return setupCodex(ctx, opts)
	case ClientCursor:
		return setupCursor(opts)
	default:
		return nil, fmt.Errorf("%w: unsupported client %q", types.ErrInvalidConfig, client)
	}
}

// registration is how a client is told to start the MCP server.
type registration struct {
	args      []string // everything after the command, with the user's own arguments
	allowDirs []string
	note      string
	lost      []string // what cannot be kept of the existing entry, without values
}

const (
	lostUnread = "all of it, because it could not be read (it may have had an env block, --allow-dir or other arguments)"
	lostArgs   = "its arguments, which could not be read"
	lostOther  = "its command and arguments, because they do not start `modalbox mcp` directly"
	lostName   = "its command, which is not named modalbox"
)

// existingEntry is what a client's configuration has for modalbox.
type existingEntry struct {
	command string
	args    []string
	argsErr error
}

// register returns the registration to write in place of old, which is nil if
// there is none. Arguments that modalbox did not write are kept.
func (o resolvedOptions) register(old *existingEntry) registration {
	if old == nil {
		old = &existingEntry{}
	}
	var reg registration
	kept := old.args
	switch base := commandBase(old.command); {
	case old.argsErr != nil:
		reg.lost = append(reg.lost, lostArgs)
		kept = nil
	case !startsMCP(old.args):
		reg.lost = append(reg.lost, lostOther)
		kept = nil
	case base != "" && !strings.Contains(base, "modalbox") && base != commandBase(o.binaryPath):
		reg.lost = append(reg.lost, lostName)
	}

	reg.allowDirs = o.allowDirs
	if len(reg.allowDirs) == 0 {
		if reg.allowDirs = allowDirsIn(old.args); len(reg.allowDirs) > 0 {
			reg.note = "kept --allow-dir " + strings.Join(reg.allowDirs, ", ") + " from the existing registration; give --allow-dir to replace it, or run --uninstall first to drop it"
		}
		for _, d := range reg.allowDirs {
			if fi, err := os.Stat(d); filepath.IsAbs(d) && (err != nil || !fi.IsDir()) {
				reg.note += "; " + d + " is not a directory now, and the server does not start until it is"
			}
		}
	}

	// `mcp` and --allow-dir are modalbox's; everything else keeps its place.
	reg.args = append(reg.args, otherArgs(kept, true)...)
	reg.args = append(reg.args, mcpArgs(reg.allowDirs)...)
	reg.args = append(reg.args, otherArgs(kept, false)...)
	return reg
}

func mcpArgs(allowDirs []string) []string {
	args := []string{"mcp"}
	for _, d := range allowDirs {
		args = append(args, "--allow-dir", d)
	}
	return args
}

// commandBase is the lower-case file name of a command, whichever OS it is for.
func commandBase(command string) string {
	return strings.ToLower(command[strings.LastIndexAny(command, `/\`)+1:])
}

// mcpIndex is the position of the first argument that is not a flag, which is
// `mcp` in the arguments of `modalbox mcp`; len(args) if there is none.
func mcpIndex(args []string) int {
	for i, a := range args {
		if !strings.HasPrefix(a, "-") {
			return i
		}
	}
	return len(args)
}

// startsMCP is false for the arguments of another program that runs modalbox,
// such as `op run -- modalbox mcp`: given to modalbox they would mean something
// else, even a billed `modalbox run`.
func startsMCP(args []string) bool {
	i := mcpIndex(args)
	return i == len(args) || args[i] == "mcp"
}

// otherArgs returns the arguments before or after `mcp` without --allow-dir.
func otherArgs(args []string, before bool) []string {
	i := mcpIndex(args)
	if before {
		return args[:i]
	}
	if i == len(args) {
		return nil
	}
	_, other := splitAllowDirs(args[i+1:])
	return other
}

// allowDirsIn returns the --allow-dir values in the arguments of `modalbox mcp`.
func allowDirsIn(args []string) []string {
	dirs, _ := splitAllowDirs(args)
	return dirs
}

func splitAllowDirs(args []string) (dirs, other []string) {
	for i := 0; i < len(args); i++ {
		if d, ok := strings.CutPrefix(args[i], "--allow-dir="); ok {
			dirs = append(dirs, d)
		} else if args[i] != "--allow-dir" {
			other = append(other, args[i])
		} else if i+1 < len(args) {
			i++
			dirs = append(dirs, args[i])
		}
	}
	return dirs, other
}

// display renders name and args followed by the server's own arguments. It only
// counts the user's, which can hold secrets.
func (reg registration) display(name string, args ...string) string {
	own := mcpArgs(reg.allowDirs)
	text := formatCommand(name, append(args, own...))
	if n := len(reg.args) - len(own); n > 0 {
		text += fmt.Sprintf(" <%d more kept>", n)
	}
	return text
}

// warnLost says what is about to be lost of the existing registration.
func (o resolvedOptions) warnLost(client ClientName, reg registration) {
	if len(reg.lost) == 0 || o.warn == nil {
		return
	}
	verb := "replacing"
	if o.dryRun {
		verb = "would replace"
	}
	o.warn(client, verb+" the existing registration, which loses "+strings.Join(reg.lost, "; ")+". Add again what you still need")
}

// result describes registering the server at target; where names the entry.
func (o resolvedOptions) result(client ClientName, target, where string, reg registration) Result {
	res := Result{Client: client, Status: statusConfigured, Target: target, Registered: true, AllowDirs: reg.allowDirs, Note: reg.note}
	command := reg.display(o.binaryPath)
	if o.dryRun {
		res.Status = statusDryRun
		res.Detail = fmt.Sprintf("would configure %s in %s (%s)", where, target, command)
	} else {
		res.Detail = fmt.Sprintf("configured %s (%s)", where, command)
	}
	return res
}

func setupClaudeDesktop(opts resolvedOptions) ([]Result, error) {
	target := opts.configPath
	if target == "" {
		target = DefaultClaudeDesktopConfigPath(opts.goos, opts.homeDir, opts.appDataDir)
	}
	res, err := patchJSONMCPConfig(ClientClaudeDesktop, target, opts)
	if err != nil {
		return nil, err
	}
	return []Result{res}, nil
}

func setupClaudeCode(ctx context.Context, opts resolvedOptions) ([]Result, error) {
	if opts.configPath == "" {
		if claudeBin, err := opts.lookPath("claude"); err == nil {
			res, err := runClaudeCodeCLI(ctx, claudeBin, opts)
			if err != nil {
				return nil, err
			}
			return []Result{res}, nil
		}
	}

	target := opts.configPath
	if target == "" {
		target = joinOSPath(opts.goos, opts.homeDir, ".claude.json")
	}
	res, err := patchJSONMCPConfig(ClientClaudeCode, target, opts)
	if err != nil {
		return nil, err
	}
	return []Result{res}, nil
}

func runClaudeCodeCLI(ctx context.Context, claudeBin string, opts resolvedOptions) (Result, error) {
	execName := strings.TrimSpace(claudeBin)
	if execName == "" {
		execName = "claude"
	}

	if opts.uninstall {
		args := []string{"mcp", "remove", "--scope", "user", mcpServerName}
		cmdDisplay := formatCommand("claude", args)
		if opts.dryRun {
			return Result{
				Client: ClientClaudeCode,
				Status: statusDryRun,
				Target: cmdDisplay,
				Detail: "would run " + cmdDisplay,
			}, nil
		}

		out, err := opts.commandRunner(ctx, execName, args...)
		if err != nil {
			if isClaudeMCPNotFound(out, err) {
				return Result{
					Client: ClientClaudeCode,
					Status: statusSkipped,
					Target: cmdDisplay,
					Detail: "modalbox MCP server not registered in Claude Code",
				}, nil
			}
			return Result{}, fmt.Errorf("run %s: %w (%s)", cmdDisplay, err, strings.TrimSpace(string(out)))
		}
		return Result{
			Client: ClientClaudeCode,
			Status: statusRemoved,
			Target: cmdDisplay,
			Detail: "removed modalbox MCP server via Claude Code CLI",
		}, nil
	}

	entry, old, readErr := registeredWithClaudeCode(opts.claudeCodeConfig)
	reg := opts.register(old)
	add := []string{"mcp", "add", "--scope", "user", "--transport", "stdio", mcpServerName, "--", opts.binaryPath}
	cmdDisplay := reg.display("claude", add...)
	res := Result{Client: ClientClaudeCode, Status: statusConfigured, Target: cmdDisplay, Registered: true, AllowDirs: reg.allowDirs, Note: reg.note}
	if opts.dryRun {
		res.Status = statusDryRun
	}
	if old != nil && readErr == nil && old.argsErr == nil && old.command == opts.binaryPath && slices.Equal(old.args, reg.args) && isStdio(entry) {
		res.Detail = fmt.Sprintf("already registered (%s)", reg.display(opts.binaryPath))
		return res, nil
	}
	switch {
	case readErr != nil:
		reg.lost = []string{lostUnread}
	case old != nil:
		reg.lost = append(reg.lost, notCarriedOver(entry)...)
	}
	if opts.dryRun {
		opts.warnLost(ClientClaudeCode, reg)
		res.Detail = "would run " + cmdDisplay
		return res, nil
	}

	args := append(add, reg.args...)
	out, err := opts.commandRunner(ctx, execName, args...)
	if err != nil && isClaudeMCPAlreadyExists(out, err) {
		if old == nil {
			reg.lost = []string{lostUnread}
		}
		opts.warnLost(ClientClaudeCode, reg)
		// Re-run idempotently by replacing the existing user-scoped entry.
		removeArgs := []string{"mcp", "remove", "--scope", "user", mcpServerName}
		if _, rmErr := opts.commandRunner(ctx, execName, removeArgs...); rmErr == nil {
			out, err = opts.commandRunner(ctx, execName, args...)
		}
	}
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if len(reg.args) > len(mcpArgs(reg.allowDirs)) {
			detail = "its output is left out because it can repeat your own arguments"
		}
		return Result{}, fmt.Errorf("run %s: %w (%s)", cmdDisplay, err, detail)
	}
	res.Detail = fmt.Sprintf("registered modalbox MCP server (%s)", reg.display(opts.binaryPath))
	return res, nil
}

// notCarriedOver names the settings of entry that `claude mcp add` does not
// take over. It could be given env variables, but on its command line, where
// other users of the machine can read them.
func notCarriedOver(entry map[string]json.RawMessage) []string {
	var lost []string
	for _, key := range slices.Sorted(maps.Keys(entry)) {
		switch value := string(bytes.TrimSpace(entry[key])); {
		case key == "type" || key == "command" || key == "args":
		case value == "null" || value == "{}" || value == "[]" || value == `""`:
		case key == "env":
			var env map[string]json.RawMessage
			if json.Unmarshal(entry[key], &env) == nil {
				key += " (" + strings.Join(slices.Sorted(maps.Keys(env)), ", ") + ")"
			}
			lost = append(lost, key)
		default:
			lost = append(lost, key)
		}
	}
	return lost
}

func isStdio(entry map[string]json.RawMessage) bool {
	t := string(bytes.TrimSpace(entry["type"]))
	return t == "" || t == `"stdio"`
}

// registeredWithClaudeCode reads the entry in Claude Code's configuration file.
// `claude mcp get` is not used because it starts the server to check its health.
func registeredWithClaudeCode(file string) (map[string]json.RawMessage, *existingEntry, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return nil, nil, err
	}
	_, servers, err := parseJSONMCPDoc(file, data)
	if err != nil {
		return nil, nil, err
	}
	return jsonEntry(servers)
}

// jsonEntry returns the modalbox entry, as an empty map and nil if there is
// none or, with an error, if it is not an object.
func jsonEntry(servers map[string]json.RawMessage) (map[string]json.RawMessage, *existingEntry, error) {
	raw, ok := servers[mcpServerName]
	if !ok {
		return map[string]json.RawMessage{}, nil, nil
	}
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entry); err != nil {
		return map[string]json.RawMessage{}, nil, err
	}
	if entry == nil {
		entry = map[string]json.RawMessage{}
	}
	old := &existingEntry{}
	_ = json.Unmarshal(entry["command"], &old.command)
	if args, ok := entry["args"]; ok {
		old.argsErr = json.Unmarshal(args, &old.args)
	}
	return entry, old, nil
}

func setupCodex(ctx context.Context, opts resolvedOptions) ([]Result, error) {
	if opts.configPath == "" {
		if codexBin, err := opts.lookPath("codex"); err == nil {
			if opts.uninstall {
				res, err := runCodexCLI(ctx, codexBin, opts)
				if err != nil {
					return nil, err
				}
				return []Result{res}, nil
			}

			sshRes, err := updateSSHForClient(ClientCodex, opts, "codex app-server")
			if err != nil {
				return nil, err
			}
			mcpRes, err := runCodexCLI(ctx, codexBin, opts)
			if err != nil {
				return nil, err
			}
			return []Result{sshRes, mcpRes}, nil
		}
	}

	target := opts.configPath
	if target == "" {
		target = opts.codexConfig
	}

	if opts.uninstall {
		detail := fmt.Sprintf("codex CLI not found on PATH; remove [mcp_servers.%s] manually from %s", mcpServerName, target)
		if opts.configPath != "" {
			detail = fmt.Sprintf("Codex setup uses 'codex mcp remove' (not direct TOML editing); remove [mcp_servers.%s] manually from %s", mcpServerName, target)
		}
		return []Result{{
			Client: ClientCodex,
			Status: statusSkipped,
			Target: target,
			Detail: detail,
		}}, nil
	}

	sshRes, err := updateSSHForClient(ClientCodex, opts, "codex app-server")
	if err != nil {
		return nil, err
	}
	return []Result{sshRes, codexSnippetResult(target, opts)}, nil
}

func runCodexCLI(ctx context.Context, codexBin string, opts resolvedOptions) (Result, error) {
	execName := strings.TrimSpace(codexBin)
	if execName == "" {
		execName = "codex"
	}

	if opts.uninstall {
		args := []string{"mcp", "remove", mcpServerName}
		cmdDisplay := formatCommand("codex", args)
		if opts.dryRun {
			return Result{
				Client: ClientCodex,
				Status: statusDryRun,
				Target: cmdDisplay,
				Detail: "would run " + cmdDisplay,
			}, nil
		}

		out, err := opts.commandRunner(ctx, execName, args...)
		if err != nil {
			if isCodexMCPNotFound(out, err) {
				return Result{
					Client: ClientCodex,
					Status: statusSkipped,
					Target: cmdDisplay,
					Detail: "modalbox MCP server not registered in Codex",
				}, nil
			}
			return Result{}, fmt.Errorf("run %s: %w (%s)", cmdDisplay, err, strings.TrimSpace(string(out)))
		}
		if isCodexMCPNotFound(out, nil) {
			return Result{
				Client: ClientCodex,
				Status: statusSkipped,
				Target: cmdDisplay,
				Detail: "modalbox MCP server not registered in Codex",
			}, nil
		}
		return Result{
			Client: ClientCodex,
			Status: statusRemoved,
			Target: cmdDisplay,
			Detail: "removed modalbox MCP server via Codex CLI",
		}, nil
	}

	entry, old, readErr := registeredWithCodex(opts.codexConfig)
	reg := opts.register(old)
	add := []string{"mcp", "add", mcpServerName, "--", opts.binaryPath}
	cmdDisplay := reg.display("codex", add...)
	res := Result{Client: ClientCodex, Status: statusConfigured, Target: cmdDisplay, Registered: true, AllowDirs: reg.allowDirs, Note: reg.note}
	if opts.dryRun {
		res.Status = statusDryRun
	}
	if old != nil && readErr == nil && old.argsErr == nil && old.command == opts.binaryPath && slices.Equal(old.args, reg.args) && isCodexStdio(entry) {
		res.Detail = fmt.Sprintf("already registered (%s)", reg.display(opts.binaryPath))
		return res, nil
	}
	switch {
	case readErr != nil:
		reg.lost = []string{lostUnread}
	case old != nil:
		reg.lost = append(reg.lost, codexNotCarriedOver(entry)...)
	}
	if opts.dryRun {
		opts.warnLost(ClientCodex, reg)
		res.Detail = "would run " + cmdDisplay
		return res, nil
	}

	// Unlike `claude mcp add`, `codex mcp add` overwrites an existing entry
	// directly, so warn before invoking it whenever an existing entry (or an
	// unreadable config) may be replaced.
	warned := false
	if old != nil || readErr != nil {
		opts.warnLost(ClientCodex, reg)
		warned = true
	}

	args := append(add, reg.args...)
	out, err := opts.commandRunner(ctx, execName, args...)
	if err != nil && isCodexMCPAlreadyExists(out, err) {
		if !warned {
			reg.lost = []string{lostUnread}
			opts.warnLost(ClientCodex, reg)
		}
		// Re-run idempotently by removing and re-adding the existing entry.
		removeArgs := []string{"mcp", "remove", mcpServerName}
		if _, rmErr := opts.commandRunner(ctx, execName, removeArgs...); rmErr == nil {
			out, err = opts.commandRunner(ctx, execName, args...)
		}
	}
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if len(reg.args) > len(mcpArgs(reg.allowDirs)) {
			detail = "its output is left out because it can repeat your own arguments"
		}
		return Result{}, fmt.Errorf("run %s: %w (%s)", cmdDisplay, err, detail)
	}
	res.Detail = fmt.Sprintf("registered modalbox MCP server (%s)", reg.display(opts.binaryPath))
	return res, nil
}

// codexNotCarriedOver names the settings of entry that `codex mcp add` does not
// take over. It never includes values, which can be secrets.
func codexNotCarriedOver(entry map[string]any) []string {
	var lost []string
	for _, key := range slices.Sorted(maps.Keys(entry)) {
		val := entry[key]
		switch {
		case key == "command" || key == "args":
		case key == "type" && val == "stdio":
		case isEmptyTOMLValue(val):
		case key == "env":
			if env, ok := val.(map[string]any); ok {
				key += " (" + strings.Join(slices.Sorted(maps.Keys(env)), ", ") + ")"
			}
			lost = append(lost, key)
		default:
			lost = append(lost, key)
		}
	}
	return lost
}

func isEmptyTOMLValue(v any) bool {
	switch val := v.(type) {
	case nil:
		return true
	case string:
		return val == ""
	case []any:
		return len(val) == 0
	case map[string]any:
		return len(val) == 0
	default:
		return false
	}
}

func isCodexStdio(entry map[string]any) bool {
	if raw, ok := entry["url"]; ok && !isEmptyTOMLValue(raw) {
		return false
	}
	if raw, ok := entry["type"]; ok && !isEmptyTOMLValue(raw) {
		s, ok := raw.(string)
		return ok && s == "stdio"
	}
	return true
}

// registeredWithCodex reads the modalbox entry in Codex's config.toml read-only.
func registeredWithCodex(file string) (map[string]any, *existingEntry, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return nil, nil, err
	}
	_, servers, err := parseCodexTOMLDoc(file, data)
	if err != nil {
		return nil, nil, err
	}
	return tomlEntry(servers)
}

func codexSnippetResult(target string, opts resolvedOptions) Result {
	_, old, readErr := registeredWithCodex(target)
	if readErr != nil {
		old = nil
	}
	reg := opts.register(old)
	note := reg.note
	if extra := len(reg.args) - len(mcpArgs(reg.allowDirs)); extra > 0 {
		msg := fmt.Sprintf("existing entry has %d other argument(s) not included in the snippet; keep them if you still need them", extra)
		if note != "" {
			note += "; " + msg
		} else {
			note = msg
		}
	}

	detail := fmt.Sprintf("codex CLI not found on PATH; add [mcp_servers.%s] snippet to %s", mcpServerName, target)
	if opts.configPath != "" {
		detail = fmt.Sprintf("Codex setup uses 'codex mcp add' (not direct TOML editing); add [mcp_servers.%s] snippet to %s", mcpServerName, target)
	}
	return Result{
		Client:    ClientCodex,
		Status:    statusSkipped,
		Target:    target,
		Detail:    detail,
		AllowDirs: reg.allowDirs,
		Note:      note,
		Snippet:   formatCodexTOMLSnippet(opts.binaryPath, reg.allowDirs),
	}
}

func formatCodexTOMLSnippet(command string, allowDirs []string) string {
	cmdLine, _ := toml.Marshal(map[string]any{"command": command})
	argsLine, _ := toml.Marshal(map[string]any{"args": mcpArgs(allowDirs)})
	return fmt.Sprintf("[mcp_servers.%s]\n%s\n%s",
		mcpServerName,
		strings.TrimSpace(string(cmdLine)),
		strings.TrimSpace(string(argsLine)),
	)
}

func setupCursor(opts resolvedOptions) ([]Result, error) {
	target := opts.configPath
	if target == "" {
		target = joinOSPath(opts.goos, opts.homeDir, ".cursor", "mcp.json")
	}

	if opts.uninstall {
		res, err := patchJSONMCPConfig(ClientCursor, target, opts)
		if err != nil {
			return nil, err
		}
		return []Result{res}, nil
	}

	// Prepare and validate JSON changes before mutating SSH config so a malformed
	// mcp.json never leaves partial writes behind.
	preparedJSON, reg, err := prepareJSONMCPInstall(ClientCursor, target, opts)
	if err != nil {
		return nil, err
	}

	var results []Result
	sshRes, err := updateSSHForClient(ClientCursor, opts, "Cursor Remote-SSH")
	if err != nil {
		return nil, err
	}
	results = append(results, sshRes)

	if !opts.dryRun {
		if err := writeConfigFile(target, preparedJSON); err != nil {
			return nil, err
		}
	}
	return append(results, opts.result(ClientCursor, target, "mcpServers."+mcpServerName, reg)), nil
}

func updateSSHForClient(client ClientName, opts resolvedOptions, purpose string) (Result, error) {
	if opts.dryRun {
		return Result{
			Client: client,
			Status: statusDryRun,
			Target: opts.sshConfigPath,
			Detail: fmt.Sprintf("would update managed modalbox-* SSH config block for %s in %s", purpose, opts.sshConfigPath),
		}, nil
	}

	blockOpts := ssh.ConfigBlockOptions{
		BinaryPath:     opts.binaryPath,
		IdentityFile:   opts.identityFile,
		KnownHostsPath: opts.knownHostsPath,
		ControlPath:    opts.controlPath,
		ForwardAgent:   opts.forwardAgent,
	}
	if err := ssh.UpdateSSHConfig(opts.sshConfigPath, blockOpts); err != nil {
		return Result{}, fmt.Errorf("update ssh config %s: %w", opts.sshConfigPath, err)
	}
	return Result{
		Client: client,
		Status: statusConfigured,
		Target: opts.sshConfigPath,
		Detail: fmt.Sprintf("updated managed modalbox-* SSH config block for %s", purpose),
	}, nil
}

// patchJSONMCPConfig adds or removes the modalbox entry in the mcpServers of the
// JSON file target.
func patchJSONMCPConfig(client ClientName, target string, opts resolvedOptions) (Result, error) {
	if opts.uninstall {
		data, err := os.ReadFile(target)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return Result{
					Client: client,
					Status: statusSkipped,
					Target: target,
					Detail: "config file does not exist",
				}, nil
			}
			return Result{}, fmt.Errorf("read %s: %w", target, err)
		}

		root, servers, err := parseJSONMCPDoc(target, data)
		if err != nil {
			return Result{}, err
		}
		if _, exists := servers[mcpServerName]; !exists {
			return Result{
				Client: client,
				Status: statusSkipped,
				Target: target,
				Detail: fmt.Sprintf("mcpServers.%s entry not found", mcpServerName),
			}, nil
		}

		delete(servers, mcpServerName)
		updated, err := encodeJSONMCPDoc(root, servers)
		if err != nil {
			return Result{}, fmt.Errorf("encode %s: %w", target, err)
		}

		if opts.dryRun {
			return Result{
				Client: client,
				Status: statusDryRun,
				Target: target,
				Detail: fmt.Sprintf("would remove mcpServers.%s from %s", mcpServerName, target),
			}, nil
		}

		if err := writeConfigFile(target, updated); err != nil {
			return Result{}, err
		}
		return Result{
			Client: client,
			Status: statusRemoved,
			Target: target,
			Detail: fmt.Sprintf("removed mcpServers.%s from %s", mcpServerName, target),
		}, nil
	}

	updated, reg, err := prepareJSONMCPInstall(client, target, opts)
	if err != nil {
		return Result{}, err
	}
	if !opts.dryRun {
		if err := writeConfigFile(target, updated); err != nil {
			return Result{}, err
		}
	}
	return opts.result(client, target, "mcpServers."+mcpServerName, reg), nil
}

func prepareJSONMCPInstall(client ClientName, target string, opts resolvedOptions) ([]byte, registration, error) {
	data, err := userfile.Read(target)
	if err != nil {
		return nil, registration{}, err
	}

	root, servers, err := parseJSONMCPDoc(target, data)
	if err != nil {
		return nil, registration{}, err
	}

	entry, old, readErr := jsonEntry(servers)
	reg := opts.register(old)
	if readErr != nil {
		reg.lost = []string{lostUnread}
	}
	opts.warnLost(client, reg)
	set := map[string]any{"command": opts.binaryPath, "args": reg.args}
	if client == ClientClaudeCode {
		set["type"] = "stdio"
	}
	for key, value := range set {
		if entry[key], err = marshalJSONCompact(value); err != nil {
			return nil, registration{}, fmt.Errorf("encode modalbox MCP entry: %w", err)
		}
	}
	entryBytes, err := marshalJSONCompact(entry)
	if err != nil {
		return nil, registration{}, fmt.Errorf("encode modalbox MCP entry: %w", err)
	}
	servers[mcpServerName] = json.RawMessage(entryBytes)

	updated, err := encodeJSONMCPDoc(root, servers)
	if err != nil {
		return nil, registration{}, fmt.Errorf("encode %s: %w", target, err)
	}
	return updated, reg, nil
}

func parseJSONMCPDoc(target string, data []byte) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]json.RawMessage{}, map[string]json.RawMessage{}, nil
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return nil, nil, fmt.Errorf("parse JSON config %s: %w", target, err)
	}
	if root == nil {
		root = map[string]json.RawMessage{}
	}

	servers := map[string]json.RawMessage{}
	if rawServers, ok := root["mcpServers"]; ok {
		st := bytes.TrimSpace(rawServers)
		if len(st) > 0 && !bytes.Equal(st, []byte("null")) {
			if err := json.Unmarshal(st, &servers); err != nil {
				return nil, nil, fmt.Errorf("parse mcpServers in %s: %w", target, err)
			}
			if servers == nil {
				servers = map[string]json.RawMessage{}
			}
		}
	}
	return root, servers, nil
}

func encodeJSONMCPDoc(root map[string]json.RawMessage, servers map[string]json.RawMessage) ([]byte, error) {
	serversRaw, err := marshalJSONCompact(servers)
	if err != nil {
		return nil, err
	}
	root["mcpServers"] = json.RawMessage(serversRaw)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func marshalJSONCompact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// tomlEntry is jsonEntry for Codex's configuration.
func tomlEntry(servers map[string]any) (map[string]any, *existingEntry, error) {
	raw, ok := servers[mcpServerName]
	if !ok {
		return map[string]any{}, nil, nil
	}
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil, nil, errors.New("it is not a table")
	}
	old := &existingEntry{}
	old.command, _ = entry["command"].(string)
	if args, ok := entry["args"]; ok {
		list, ok := args.([]any)
		if !ok {
			old.argsErr = errors.New("args is not an array")
		}
		for _, v := range list {
			arg, ok := v.(string)
			if !ok {
				old.argsErr = errors.New("args holds something other than strings")
			}
			old.args = append(old.args, arg)
		}
	}
	return entry, old, nil
}

func parseCodexTOMLDoc(target string, data []byte) (map[string]any, map[string]any, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := toml.Unmarshal(data, &doc); err != nil {
			return nil, nil, fmt.Errorf("parse TOML config %s: %w", target, err)
		}
		if doc == nil {
			doc = map[string]any{}
		}
	}

	servers := map[string]any{}
	if rawServers, exists := doc["mcp_servers"]; exists && rawServers != nil {
		m, ok := rawServers.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("parse mcp_servers in %s: expected TOML table", target)
		}
		servers = m
	}
	return doc, servers, nil
}

// writeConfigFile replaces the content of target and makes it private, since
// such files often hold API keys. A file that has this content already is left
// as it is.
func writeConfigFile(target string, data []byte) error {
	if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, data) {
		return nil
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}
	return userfile.Write(target, data)
}

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader("")
	return cmd.CombinedOutput()
}

func formatCommand(name string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, quoteDisplayArg(name))
	for _, a := range args {
		parts = append(parts, quoteDisplayArg(a))
	}
	return strings.Join(parts, " ")
}

func quoteDisplayArg(arg string) string {
	if arg == "" || strings.ContainsAny(arg, " \t\n\"'") {
		return fmt.Sprintf("%q", arg)
	}
	return arg
}

func isClaudeMCPAlreadyExists(out []byte, err error) bool {
	text := strings.ToLower(string(out) + " " + err.Error())
	return strings.Contains(text, "already exists")
}

func isClaudeMCPNotFound(out []byte, err error) bool {
	text := strings.ToLower(string(out) + " " + err.Error())
	for _, needle := range []string{"not found", "does not exist", "no mcp server"} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

func isCodexMCPAlreadyExists(out []byte, err error) bool {
	text := string(out)
	if err != nil {
		text += " " + err.Error()
	}
	return strings.Contains(strings.ToLower(text), "already exists")
}

func isCodexMCPNotFound(out []byte, err error) bool {
	text := string(out)
	if err != nil {
		text += " " + err.Error()
	}
	text = strings.ToLower(text)
	for _, needle := range []string{"not found", "does not exist", "no mcp server"} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

func expandTildeWithHome(p, homeDir, goos string) string {
	if p == "~" {
		return homeDir
	}
	if strings.HasPrefix(p, "~/") {
		return joinOSPath(goos, homeDir, p[2:])
	}
	if goos == "windows" && strings.HasPrefix(p, `~\`) {
		return joinOSPath(goos, homeDir, p[2:])
	}
	return p
}

func joinOSPath(goos string, elems ...string) string {
	if len(elems) == 0 {
		return ""
	}
	first := elems[0]
	if goos == "windows" {
		if runtime.GOOS == "windows" {
			return filepath.Join(elems...)
		}
		if strings.Contains(first, `\`) || (len(first) >= 2 && first[1] == ':') {
			cleaned := make([]string, 0, len(elems))
			for i, e := range elems {
				if e == "" {
					continue
				}
				if i == 0 {
					cleaned = append(cleaned, strings.TrimRight(e, `\/`))
				} else {
					cleaned = append(cleaned, strings.Trim(e, `\/`))
				}
			}
			return strings.Join(cleaned, `\`)
		}
		return filepath.Join(elems...)
	}

	if runtime.GOOS != "windows" {
		return filepath.Join(elems...)
	}
	if strings.HasPrefix(first, "/") && !strings.Contains(first, `\`) {
		return path.Join(elems...)
	}
	return filepath.Join(elems...)
}
