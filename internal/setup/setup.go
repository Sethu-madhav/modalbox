package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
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
	// MCPArgs are the arguments the client will start modalbox with, nil when
	// the action does not register the MCP server.
	MCPArgs []string `json:"mcp_args,omitempty"`
	// Note is something the user should know about the registration.
	Note string `json:"note,omitempty"`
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
	commandRunner  func(ctx context.Context, name string, args ...string) ([]byte, error)
	lookPath       func(file string) (string, error)
	goos           string
	homeDir        string
	appDataDir     string
	// claudeCodeConfig is where the claude CLI keeps user-scoped servers.
	claudeCodeConfig string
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
		commandRunner:  runner,
		lookPath:       lookPath,
		goos:           g,
		homeDir:        home,
		appDataDir:     appData,

		claudeCodeConfig: claudeCodeConfig,
	}, nil
}

func runSingle(ctx context.Context, client ClientName, opts resolvedOptions) ([]Result, error) {
	switch client {
	case ClientClaudeDesktop:
		return setupClaudeDesktop(opts)
	case ClientClaudeCode:
		return setupClaudeCode(ctx, opts)
	case ClientCodex:
		return setupCodex(opts)
	case ClientCursor:
		return setupCursor(opts)
	default:
		return nil, fmt.Errorf("%w: unsupported client %q", types.ErrInvalidConfig, client)
	}
}

// registration is how a client is told to start the MCP server.
type registration struct {
	args []string
	note string
}

const unreadNote = "the existing registration could not be read; if it had --allow-dir, run this again with it"

// register returns the registration to write. existing are the arguments of the
// one it replaces, nil if there is none; readErr says that they are unknown.
func (o resolvedOptions) register(existing []string, readErr error) registration {
	reg := registration{args: []string{"mcp"}}
	dirs := o.allowDirs
	if len(dirs) == 0 && readErr != nil {
		reg.note = unreadNote
	} else if len(dirs) == 0 {
		if dirs = allowDirsIn(existing); len(dirs) > 0 {
			reg.note = "kept --allow-dir " + strings.Join(dirs, ", ") + " from the existing registration; give --allow-dir to replace it, or run --uninstall first to drop it"
		}
		for _, d := range dirs {
			if fi, err := os.Stat(d); filepath.IsAbs(d) && (err != nil || !fi.IsDir()) {
				reg.note += "; " + d + " is not a directory now, and the server does not start until it is"
			}
		}
	}
	for _, d := range dirs {
		reg.args = append(reg.args, "--allow-dir", d)
	}
	return reg
}

// allowDirsIn returns the --allow-dir values in the arguments of `modalbox mcp`.
func allowDirsIn(args []string) []string {
	var dirs []string
	for i := 0; i < len(args); i++ {
		if d, ok := strings.CutPrefix(args[i], "--allow-dir="); ok {
			dirs = append(dirs, d)
		} else if args[i] == "--allow-dir" && i+1 < len(args) {
			i++
			dirs = append(dirs, args[i])
		}
	}
	return dirs
}

// result describes registering the server at target; where names the entry.
func (o resolvedOptions) result(client ClientName, target, where string, reg registration) Result {
	res := Result{Client: client, Status: statusConfigured, Target: target, MCPArgs: reg.args, Note: reg.note}
	command := formatCommand(o.binaryPath, reg.args)
	if o.dryRun {
		res.Status = statusDryRun
		res.Detail = fmt.Sprintf("would configure %s in %s (%s)", where, target, command)
	} else {
		res.Detail = fmt.Sprintf("configured %s (%s)", where, command)
	}
	return res
}

type standardMCPEntry struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func (o resolvedOptions) standardEntry(args []string) any {
	return standardMCPEntry{Command: o.binaryPath, Args: args}
}

type claudeCodeMCPEntry struct {
	Type    string   `json:"type"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func setupClaudeDesktop(opts resolvedOptions) ([]Result, error) {
	target := opts.configPath
	if target == "" {
		target = DefaultClaudeDesktopConfigPath(opts.goos, opts.homeDir, opts.appDataDir)
	}
	res, err := patchJSONMCPConfig(ClientClaudeDesktop, target, opts, opts.standardEntry)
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
	res, err := patchJSONMCPConfig(ClientClaudeCode, target, opts, func(args []string) any {
		return claudeCodeMCPEntry{Type: "stdio", Command: opts.binaryPath, Args: args}
	})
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

	existing, found, readErr := registeredWithClaudeCode(opts.claudeCodeConfig)
	reg := opts.register(existing, readErr)
	args := append([]string{"mcp", "add", "--scope", "user", "--transport", "stdio", mcpServerName, "--", opts.binaryPath}, reg.args...)
	cmdDisplay := formatCommand("claude", args)
	if opts.dryRun {
		return Result{
			Client: ClientClaudeCode,
			Status: statusDryRun,
			Target: cmdDisplay,
			Detail: "would run " + cmdDisplay,

			MCPArgs: reg.args,
			Note:    reg.note,
		}, nil
	}

	out, err := opts.commandRunner(ctx, execName, args...)
	if err != nil && isClaudeMCPAlreadyExists(out, err) {
		if !found && len(opts.allowDirs) == 0 {
			reg.note = unreadNote
		}
		// Re-run idempotently by replacing the existing user-scoped entry.
		removeArgs := []string{"mcp", "remove", "--scope", "user", mcpServerName}
		if _, rmErr := opts.commandRunner(ctx, execName, removeArgs...); rmErr == nil {
			out, err = opts.commandRunner(ctx, execName, args...)
		}
	}
	if err != nil {
		return Result{}, fmt.Errorf("run %s: %w (%s)", cmdDisplay, err, strings.TrimSpace(string(out)))
	}

	return Result{
		Client: ClientClaudeCode,
		Status: statusConfigured,
		Target: cmdDisplay,
		Detail: fmt.Sprintf("registered modalbox MCP server (%s)", formatCommand(opts.binaryPath, reg.args)),

		MCPArgs: reg.args,
		Note:    reg.note,
	}, nil
}

// registeredWithClaudeCode reads the arguments of the server registered in
// Claude Code's configuration file. `claude mcp get` is not used because it
// starts the server to check its health.
func registeredWithClaudeCode(file string) (args []string, found bool, err error) {
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return nil, false, err
	}
	_, servers, err := parseJSONMCPDoc(file, data)
	if err != nil {
		return nil, false, err
	}
	_, found = servers[mcpServerName]
	args, err = jsonServerArgs(servers)
	return args, found, err
}

// jsonServerArgs returns the arguments of the modalbox entry, nil without one.
func jsonServerArgs(servers map[string]json.RawMessage) ([]string, error) {
	raw, ok := servers[mcpServerName]
	if !ok {
		return nil, nil
	}
	var entry struct {
		Args []string `json:"args"`
	}
	err := json.Unmarshal(raw, &entry)
	return entry.Args, err
}

func setupCodex(opts resolvedOptions) ([]Result, error) {
	target := opts.configPath
	if target == "" {
		target = joinOSPath(opts.goos, opts.homeDir, ".codex", "config.toml")
	}

	if opts.uninstall {
		res, err := uninstallCodexTOML(target, opts.dryRun)
		if err != nil {
			return nil, err
		}
		return []Result{res}, nil
	}

	// Prepare and validate TOML changes before mutating SSH config so a malformed
	// config.toml never leaves partial writes behind.
	preparedTOML, reg, err := prepareCodexTOMLInstall(target, opts)
	if err != nil {
		return nil, err
	}

	var results []Result
	sshRes, err := updateSSHForClient(ClientCodex, opts, "codex app-server")
	if err != nil {
		return nil, err
	}
	results = append(results, sshRes)

	if !opts.dryRun {
		if err := writeConfigFileAtomic(target, preparedTOML); err != nil {
			return nil, err
		}
	}
	return append(results, opts.result(ClientCodex, target, "[mcp_servers."+mcpServerName+"]", reg)), nil
}

func setupCursor(opts resolvedOptions) ([]Result, error) {
	target := opts.configPath
	if target == "" {
		target = joinOSPath(opts.goos, opts.homeDir, ".cursor", "mcp.json")
	}

	if opts.uninstall {
		res, err := patchJSONMCPConfig(ClientCursor, target, opts, nil)
		if err != nil {
			return nil, err
		}
		return []Result{res}, nil
	}

	// Prepare and validate JSON changes before mutating SSH config so a malformed
	// mcp.json never leaves partial writes behind.
	preparedJSON, reg, err := prepareJSONMCPInstall(target, opts, opts.standardEntry)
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
		if err := writeConfigFileAtomic(target, preparedJSON); err != nil {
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
// JSON file target. newEntry builds the entry for the given server arguments.
func patchJSONMCPConfig(client ClientName, target string, opts resolvedOptions, newEntry func(args []string) any) (Result, error) {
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

		if err := writeConfigFileAtomic(target, updated); err != nil {
			return Result{}, err
		}
		return Result{
			Client: client,
			Status: statusRemoved,
			Target: target,
			Detail: fmt.Sprintf("removed mcpServers.%s from %s", mcpServerName, target),
		}, nil
	}

	updated, reg, err := prepareJSONMCPInstall(target, opts, newEntry)
	if err != nil {
		return Result{}, err
	}
	if !opts.dryRun {
		if err := writeConfigFileAtomic(target, updated); err != nil {
			return Result{}, err
		}
	}
	return opts.result(client, target, "mcpServers."+mcpServerName, reg), nil
}

func prepareJSONMCPInstall(target string, opts resolvedOptions, newEntry func(args []string) any) ([]byte, registration, error) {
	var data []byte
	raw, err := os.ReadFile(target)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, registration{}, fmt.Errorf("read %s: %w", target, err)
		}
	} else {
		data = raw
	}

	root, servers, err := parseJSONMCPDoc(target, data)
	if err != nil {
		return nil, registration{}, err
	}

	reg := opts.register(jsonServerArgs(servers))
	entryBytes, err := marshalJSONCompact(newEntry(reg.args))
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

func prepareCodexTOMLInstall(target string, opts resolvedOptions) ([]byte, registration, error) {
	var data []byte
	raw, err := os.ReadFile(target)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, registration{}, fmt.Errorf("read %s: %w", target, err)
		}
	} else {
		data = raw
	}

	doc, servers, err := parseCodexTOMLDoc(target, data)
	if err != nil {
		return nil, registration{}, err
	}

	reg := opts.register(tomlServerArgs(servers))
	servers[mcpServerName] = map[string]any{
		"command": opts.binaryPath,
		"args":    reg.args,
	}
	doc["mcp_servers"] = servers

	encoded, err := toml.Marshal(doc)
	if err != nil {
		return nil, registration{}, fmt.Errorf("encode TOML config %s: %w", target, err)
	}
	if len(encoded) > 0 && !bytes.HasSuffix(encoded, []byte("\n")) {
		encoded = append(encoded, '\n')
	}
	return encoded, reg, nil
}

// tomlServerArgs is jsonServerArgs for Codex's configuration.
func tomlServerArgs(servers map[string]any) ([]string, error) {
	entry, ok := servers[mcpServerName]
	if !ok {
		return nil, nil
	}
	table, ok := entry.(map[string]any)
	if !ok {
		return nil, errors.New("not a table")
	}
	raw, ok := table["args"].([]any)
	if !ok && table["args"] != nil {
		return nil, errors.New("args is not an array")
	}
	args := make([]string, len(raw))
	for i, v := range raw {
		if args[i], ok = v.(string); !ok {
			return nil, errors.New("args holds something other than strings")
		}
	}
	return args, nil
}

func uninstallCodexTOML(target string, dryRun bool) (Result, error) {
	data, err := os.ReadFile(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Result{
				Client: ClientCodex,
				Status: statusSkipped,
				Target: target,
				Detail: "config file does not exist",
			}, nil
		}
		return Result{}, fmt.Errorf("read %s: %w", target, err)
	}

	doc, servers, err := parseCodexTOMLDoc(target, data)
	if err != nil {
		return Result{}, err
	}
	if _, exists := servers[mcpServerName]; !exists {
		return Result{
			Client: ClientCodex,
			Status: statusSkipped,
			Target: target,
			Detail: fmt.Sprintf("[mcp_servers.%s] entry not found", mcpServerName),
		}, nil
	}

	delete(servers, mcpServerName)
	if len(servers) == 0 {
		delete(doc, "mcp_servers")
	} else {
		doc["mcp_servers"] = servers
	}

	var encoded []byte
	if len(doc) > 0 {
		encoded, err = toml.Marshal(doc)
		if err != nil {
			return Result{}, fmt.Errorf("encode TOML config %s: %w", target, err)
		}
		if len(encoded) > 0 && !bytes.HasSuffix(encoded, []byte("\n")) {
			encoded = append(encoded, '\n')
		}
	}

	if dryRun {
		return Result{
			Client: ClientCodex,
			Status: statusDryRun,
			Target: target,
			Detail: fmt.Sprintf("would remove [mcp_servers.%s] from %s", mcpServerName, target),
		}, nil
	}

	if err := writeConfigFileAtomic(target, encoded); err != nil {
		return Result{}, err
	}
	return Result{
		Client: ClientCodex,
		Status: statusRemoved,
		Target: target,
		Detail: fmt.Sprintf("removed [mcp_servers.%s] from %s", mcpServerName, target),
	}, nil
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

func writeConfigFileAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}

	tmpFile, err := os.CreateTemp(dir, ".modalbox-setup-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, target, err)
	}
	cleanup = false
	return nil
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
