package ssh

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// SSHConfigBeginMarker delimits the start of the modalbox-managed SSH config block.
	SSHConfigBeginMarker = "# BEGIN modalbox"
	// SSHConfigEndMarker delimits the end of the modalbox-managed SSH config block.
	SSHConfigEndMarker = "# END modalbox"

	// DefaultControlPath uses OpenSSH's %C hash token (40 hex chars) to stay well
	// under macOS's 104-byte Unix domain socket path limit.
	DefaultControlPath    = "~/.modalbox/cm-%C"
	DefaultKnownHostsPath = "~/.modalbox/known_hosts"

	controlMasterTimeout = 2 * time.Second
)

// ConfigBlockOptions configures the rendered `~/.ssh/config` modalbox host block.
type ConfigBlockOptions struct {
	BinaryPath     string
	IdentityFile   string
	KnownHostsPath string
	ControlPath    string
	User           string
	ForwardAgent   bool
}

// RenderSSHConfigBlock renders the modalbox-managed OpenSSH config stanza.
func RenderSSHConfigBlock(opts ConfigBlockOptions) string {
	return renderSSHConfigBlockForOS(opts, runtime.GOOS)
}

func renderSSHConfigBlockForOS(opts ConfigBlockOptions, goos string) string {
	user := strings.TrimSpace(opts.User)
	if user == "" {
		user = types.DefaultSSHUser
	}

	binaryPath := strings.TrimSpace(opts.BinaryPath)
	if binaryPath == "" {
		binaryPath = "modalbox"
	}

	knownHosts := strings.TrimSpace(opts.KnownHostsPath)
	if knownHosts == "" {
		knownHosts = DefaultKnownHostsPath
	}

	controlPath := strings.TrimSpace(opts.ControlPath)
	if controlPath == "" {
		controlPath = DefaultControlPath
	}

	identityFile := strings.TrimSpace(opts.IdentityFile)

	var b strings.Builder
	b.WriteString(SSHConfigBeginMarker + "\n")
	b.WriteString("Host " + types.SSHHostPrefix + "*\n")
	b.WriteString("  User " + user + "\n")
	if goos == "windows" {
		b.WriteString("  ProxyCommand " + quoteWindowsProxyCommandBinary(binaryPath) + " ssh-proxy %h\n")
	} else {
		b.WriteString("  ProxyCommand " + quoteProxyCommandBinary(binaryPath) + " ssh-proxy %h\n")
	}
	b.WriteString("  ServerAliveInterval 30\n")
	b.WriteString("  ServerAliveCountMax 3\n")
	// OpenSSH on Windows does not support Unix-socket ControlMaster multiplexing.
	if goos != "windows" {
		b.WriteString("  ControlMaster auto\n")
		b.WriteString("  ControlPersist 60s\n")
		b.WriteString("  ControlPath " + quoteSSHConfigPath(controlPath) + "\n")
	}
	b.WriteString("  StrictHostKeyChecking accept-new\n")
	b.WriteString("  UserKnownHostsFile " + quoteSSHConfigPath(knownHosts) + "\n")
	if identityFile != "" {
		b.WriteString("  IdentityFile " + quoteSSHConfigPath(identityFile) + "\n")
		b.WriteString("  IdentitiesOnly yes\n")
	}
	if opts.ForwardAgent {
		b.WriteString("  ForwardAgent yes\n")
	}
	b.WriteString(SSHConfigEndMarker + "\n")
	return b.String()
}

// quoteWindowsProxyCommandBinary quotes a Windows executable path for OpenSSH
// ProxyCommand (which uses CreateProcess rather than POSIX /bin/sh) without
// escaping path separator backslashes.
func quoteWindowsProxyCommandBinary(p string) string {
	if !strings.ContainsAny(p, " \t\"") {
		return p
	}
	return `"` + strings.ReplaceAll(p, `"`, `\"`) + `"`
}

// quoteProxyCommandBinary safely double-quotes a binary path for POSIX shell
// execution inside OpenSSH ProxyCommand whenever it contains spaces or shell
// metacharacters.
func quoteProxyCommandBinary(p string) string {
	if !strings.ContainsAny(p, " \t\n\"'\\$`()&;|<>?*[]{}!") {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\', '"', '$', '`':
			b.WriteByte('\\')
		}
		b.WriteByte(p[i])
	}
	b.WriteByte('"')
	return b.String()
}

// quoteSSHConfigPath double-quotes an OpenSSH config file path argument if it
// contains whitespace or quotes.
func quoteSSHConfigPath(p string) string {
	if !strings.ContainsAny(p, " \t\"") {
		return p
	}
	escaped := strings.ReplaceAll(p, `"`, `\"`)
	return `"` + escaped + `"`
}

// UpdateSSHConfig idempotently inserts or replaces the modalbox-managed block
// inside configPath (defaulting to ~/.ssh/config), preserving all user entries
// outside `# BEGIN modalbox` .. `# END modalbox` verbatim.
func UpdateSSHConfig(configPath string, opts ConfigBlockOptions) error {
	path, err := resolveSSHConfigPath(configPath)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create ssh config directory %s: %w", dir, err)
	}

	var existing string
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read ssh config %s: %w", path, err)
	}
	if err == nil {
		existing = string(data)
	}

	block := RenderSSHConfigBlock(opts)
	updated, err := replaceManagedBlock(existing, block)
	if err != nil {
		return fmt.Errorf("update ssh config %s: %w", path, err)
	}

	return writeFileAtomic(path, []byte(updated), 0o600)
}

// RemoveSSHConfigBlock removes the modalbox-managed block from configPath
// (defaulting to ~/.ssh/config) if present, preserving all surrounding user entries.
func RemoveSSHConfigBlock(configPath string) error {
	path, err := resolveSSHConfigPath(configPath)
	if err != nil {
		return err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read ssh config %s: %w", path, err)
	}

	updated, changed, err := removeManagedBlock(string(data))
	if err != nil {
		return fmt.Errorf("remove modalbox block from %s: %w", path, err)
	}
	if !changed {
		return nil
	}

	return writeFileAtomic(path, []byte(updated), 0o600)
}

// CheckSSHConfig reports whether configPath (defaulting to ~/.ssh/config)
// contains both `# BEGIN modalbox` and `# END modalbox` in valid order.
func CheckSSHConfig(configPath string) (bool, error) {
	path, err := resolveSSHConfigPath(configPath)
	if err != nil {
		return false, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read ssh config %s: %w", path, err)
	}

	_, _, found, err := findManagedBlock(string(data))
	if err != nil {
		return false, nil
	}
	return found, nil
}

func resolveSSHConfigPath(configPath string) (string, error) {
	p := strings.TrimSpace(configPath)
	if p != "" {
		return expandTilde(p)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".ssh", "config"), nil
}

// findManagedBlock locates the byte range [start, end) covering the first
// `# BEGIN modalbox` .. `# END modalbox` block (including the trailing newline
// of the end marker line if present).
func findManagedBlock(content string) (start, end int, found bool, err error) {
	beginStart := -1
	pos := 0
	for pos < len(content) {
		lineStart := pos
		nl := strings.IndexByte(content[pos:], '\n')
		var lineEnd int
		if nl == -1 {
			lineEnd = len(content)
		} else {
			lineEnd = pos + nl + 1
		}
		trimmed := strings.TrimSpace(content[lineStart:lineEnd])

		switch trimmed {
		case SSHConfigBeginMarker:
			if beginStart != -1 {
				return 0, 0, false, fmt.Errorf("duplicate %q before %q", SSHConfigBeginMarker, SSHConfigEndMarker)
			}
			beginStart = lineStart
		case SSHConfigEndMarker:
			if beginStart == -1 {
				return 0, 0, false, fmt.Errorf("found %q without matching %q", SSHConfigEndMarker, SSHConfigBeginMarker)
			}
			return beginStart, lineEnd, true, nil
		}

		pos = lineEnd
	}

	if beginStart != -1 {
		return 0, 0, false, fmt.Errorf("found %q without matching %q", SSHConfigBeginMarker, SSHConfigEndMarker)
	}
	return 0, 0, false, nil
}

func replaceManagedBlock(content, block string) (string, error) {
	start, end, found, err := findManagedBlock(content)
	if err != nil {
		return "", err
	}
	if found {
		before := content[:start]
		after := content[end:]
		// Clean up any accidental duplicate managed blocks in the tail.
		cleanedAfter, _, err := removeManagedBlock(after)
		if err != nil {
			return "", err
		}
		return before + block + cleanedAfter, nil
	}

	if strings.TrimSpace(content) == "" {
		return block, nil
	}

	if strings.HasSuffix(content, "\n\n") {
		return content + block, nil
	}
	if strings.HasSuffix(content, "\n") {
		return content + "\n" + block, nil
	}
	return content + "\n\n" + block, nil
}

func removeManagedBlock(content string) (string, bool, error) {
	changed := false
	cur := content
	for {
		start, end, found, err := findManagedBlock(cur)
		if err != nil {
			return "", false, err
		}
		if !found {
			return cur, changed, nil
		}
		changed = true
		before := cur[:start]
		after := cur[end:]
		cur = joinAroundRemovedBlock(before, after)
	}
}

func joinAroundRemovedBlock(before, after string) string {
	switch {
	case strings.TrimSpace(before) == "" && strings.TrimSpace(after) == "":
		return ""
	case after == "":
		return strings.TrimRight(before, "\n") + "\n"
	case before == "":
		return strings.TrimLeft(after, "\n")
	default:
		if strings.HasSuffix(before, "\n\n") && strings.HasPrefix(after, "\n") {
			return before + strings.TrimPrefix(after, "\n")
		}
		return before + after
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, ".modalbox-ssh-*")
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

	if err := tmpFile.Chmod(perm); err != nil {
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

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, path, err)
	}
	cleanup = false
	return nil
}

// EnsureSSHKeypair discovers an existing SSH keypair or generates a new ed25519
// keypair inside the modalbox state directory.
//
// Search order:
//  1. cfg.SSHKeyPath (when set)
//  2. ~/.ssh/id_ed25519 (if matching .pub exists)
//  3. <StateDir>/id_ed25519 (if matching .pub exists)
//
// If none exists, a new ed25519 keypair is generated at <StateDir>/id_ed25519
// with 0600 private key and 0644 public key permissions.
func EnsureSSHKeypair(cfg *types.Config) (privPath string, pubKey string, created bool, err error) {
	stateDir, err := types.StateDir()
	if err != nil {
		return "", "", false, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", false, fmt.Errorf("resolve home directory: %w", err)
	}
	sshDir := filepath.Join(home, ".ssh")
	configured := ""
	if cfg != nil {
		configured = cfg.SSHKeyPath
	}
	return EnsureSSHKeypairInDir(stateDir, sshDir, configured)
}

// ReadPublicKey discovers and reads an existing SSH public key without
// generating a new keypair.
func ReadPublicKey(cfg *types.Config) (pubKey string, privPath string, err error) {
	stateDir, err := types.StateDir()
	if err != nil {
		return "", "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("resolve home directory: %w", err)
	}
	sshDir := filepath.Join(home, ".ssh")
	configured := ""
	if cfg != nil {
		configured = cfg.SSHKeyPath
	}
	return ReadPublicKeyInDir(stateDir, sshDir, configured)
}

// EnsureSSHKeypairInDir implements SSH keypair discovery and generation using
// explicit stateDir and sshDir paths, allowing isolated testing without
// touching the user's real home directory.
func EnsureSSHKeypairInDir(stateDir, sshDir, configuredKeyPath string) (privPath string, pubKey string, created bool, err error) {
	pubKey, privPath, err = ReadPublicKeyInDir(stateDir, sshDir, configuredKeyPath)
	if err == nil {
		return privPath, pubKey, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", "", false, err
	}

	if strings.TrimSpace(stateDir) == "" {
		return "", "", false, fmt.Errorf("%w: stateDir is required to generate SSH keypair", types.ErrInvalidConfig)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", "", false, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}

	privPath = filepath.Join(stateDir, "id_ed25519")
	pubPath := privPath + ".pub"

	if fileExists(privPath) && !fileExists(pubPath) {
		return "", "", false, fmt.Errorf("private key %s exists without matching public key %s", privPath, pubPath)
	}

	var outBuf bytes.Buffer
	cmd := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-C", "modalbox", "-f", privPath)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	if err := cmd.Run(); err != nil {
		return "", "", false, fmt.Errorf("generate ssh keypair with ssh-keygen: %w (%s)", err, strings.TrimSpace(outBuf.String()))
	}

	if err := os.Chmod(privPath, 0o600); err != nil {
		return "", "", false, fmt.Errorf("chmod private key %s: %w", privPath, err)
	}
	if err := os.Chmod(pubPath, 0o644); err != nil {
		return "", "", false, fmt.Errorf("chmod public key %s: %w", pubPath, err)
	}

	pubBytes, err := os.ReadFile(pubPath)
	if err != nil {
		return "", "", false, fmt.Errorf("read generated public key %s: %w", pubPath, err)
	}
	pubKey = strings.TrimSpace(string(pubBytes))
	if pubKey == "" {
		return "", "", false, fmt.Errorf("generated public key %s is empty", pubPath)
	}

	return privPath, pubKey, true, nil
}

// ReadPublicKeyInDir discovers and reads an existing SSH public key from the
// candidate directories without generating a new keypair.
func ReadPublicKeyInDir(stateDir, sshDir, configuredKeyPath string) (pubKey string, privPath string, err error) {
	candidates := make([]string, 0, 3)
	if p := strings.TrimSpace(configuredKeyPath); p != "" {
		expanded, err := expandTilde(p)
		if err != nil {
			return "", "", err
		}
		candidates = append(candidates, expanded)
	}
	if d := strings.TrimSpace(sshDir); d != "" {
		candidates = append(candidates, filepath.Join(d, "id_ed25519"))
	}
	if d := strings.TrimSpace(stateDir); d != "" {
		candidates = append(candidates, filepath.Join(d, "id_ed25519"))
	}

	for _, candidate := range candidates {
		priv, pub := normalizeKeyCandidate(candidate)
		if !fileExists(priv) || !fileExists(pub) {
			continue
		}
		data, err := os.ReadFile(pub)
		if err != nil {
			return "", "", fmt.Errorf("read public key %s: %w", pub, err)
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			continue
		}
		return trimmed, priv, nil
	}

	return "", "", fmt.Errorf("no ssh public key found: %w", os.ErrNotExist)
}

func normalizeKeyCandidate(candidate string) (privPath, pubPath string) {
	if strings.HasSuffix(candidate, ".pub") {
		return strings.TrimSuffix(candidate, ".pub"), candidate
	}
	return candidate, candidate + ".pub"
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func expandTilde(p string) (string, error) {
	if p == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

type commandRunnerFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// controlMasterRunner executes the ssh control-master exit command.
// Injectable for isolated unit tests without invoking real ssh against ~/.ssh.
var controlMasterRunner commandRunnerFunc = defaultControlMasterRunner

func defaultControlMasterRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader("")
	return cmd.CombinedOutput()
}

// CloseControlMaster best-effort tears down any active OpenSSH ControlMaster
// multiplex socket for host (accepting either raw box names like "api" or
// prefixed aliases like "modalbox-api"). It bounds execution to 2 seconds and
// returns nil when ssh exits 0 or when no active control master exists.
func CloseControlMaster(ctx context.Context, host string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	return closeControlMasterWithRunner(ctx, host, controlMasterRunner)
}

func closeControlMasterWithRunner(ctx context.Context, host string, runner commandRunnerFunc) error {
	if ctx == nil {
		ctx = context.Background()
	}
	name, err := ParseHost(host)
	if err != nil {
		return err
	}
	sshHost := types.SSHHostPrefix + name

	runCtx, cancel := context.WithTimeout(ctx, controlMasterTimeout)
	defer cancel()

	if runner == nil {
		runner = defaultControlMasterRunner
	}

	out, err := runner(runCtx, "ssh", "-O", "exit", "-o", "ControlMaster=no", sshHost)
	if err == nil {
		return nil
	}
	if isBenignControlMasterError(out, err, runCtx.Err()) {
		return nil
	}
	return fmt.Errorf("close ssh control master for %s: %w", sshHost, err)
}

func isBenignControlMasterError(out []byte, err error, ctxErr error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 255 {
		return true
	}
	lower := strings.ToLower(string(out))
	for _, needle := range []string{
		"no such file or directory",
		"connection refused",
		"no controlpath specified",
		"control socket connect",
		"not running",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// RemoveKnownHost removes entries matching host (and bracketed `[host]:<port>`,
// case-insensitively) from knownHostsPath using pure Go line filtering and an
// atomic 0600 rewrite. If knownHostsPath does not exist or no entries match,
// it returns nil without modifying the file.
func RemoveKnownHost(knownHostsPath, host string) error {
	rawPath := strings.TrimSpace(knownHostsPath)
	if rawPath == "" {
		return fmt.Errorf("%w: known_hosts path is empty", types.ErrInvalidConfig)
	}
	target := strings.TrimSpace(host)
	if target == "" {
		return fmt.Errorf("%w: host is empty", types.ErrInvalidConfig)
	}

	path, err := expandTilde(rawPath)
	if err != nil {
		return err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read known_hosts %s: %w", path, err)
	}

	lines := splitLinesPreserveEnding(string(data))
	var out strings.Builder
	out.Grow(len(data))
	changed := false

	for _, rawLine := range lines {
		line, eol := splitLineEnding(rawLine)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			out.WriteString(rawLine)
			continue
		}

		s0, e0, ok := nextTokenSpan(line, 0)
		if !ok {
			out.WriteString(rawLine)
			continue
		}

		hostStart, hostEnd := s0, e0
		if strings.HasPrefix(line[s0:e0], "@") {
			s1, e1, ok := nextTokenSpan(line, e0)
			if !ok {
				out.WriteString(rawLine)
				continue
			}
			hostStart, hostEnd = s1, e1
		}

		// Require at least a key type token after the hostnames field.
		if _, _, hasRest := nextTokenSpan(line, hostEnd); !hasRest {
			out.WriteString(rawLine)
			continue
		}

		hostField := line[hostStart:hostEnd]
		tokens := strings.Split(hostField, ",")
		kept := make([]string, 0, len(tokens))
		lineChanged := false
		for _, tok := range tokens {
			if matchesKnownHostToken(tok, target) {
				lineChanged = true
				continue
			}
			kept = append(kept, tok)
		}

		if !lineChanged {
			out.WriteString(rawLine)
			continue
		}

		changed = true
		if len(kept) == 0 {
			continue
		}
		out.WriteString(line[:hostStart])
		out.WriteString(strings.Join(kept, ","))
		out.WriteString(line[hostEnd:])
		out.WriteString(eol)
	}

	if !changed {
		return nil
	}

	return writeFileAtomic(path, []byte(out.String()), 0o600)
}

func splitLinesPreserveEnding(s string) []string {
	if s == "" {
		return nil
	}
	var lines []string
	for len(s) > 0 {
		nl := strings.IndexByte(s, '\n')
		if nl == -1 {
			lines = append(lines, s)
			break
		}
		lines = append(lines, s[:nl+1])
		s = s[nl+1:]
	}
	return lines
}

func splitLineEnding(rawLine string) (line, eol string) {
	if strings.HasSuffix(rawLine, "\r\n") {
		return rawLine[:len(rawLine)-2], "\r\n"
	}
	if strings.HasSuffix(rawLine, "\n") {
		return rawLine[:len(rawLine)-1], "\n"
	}
	return rawLine, ""
}

func nextTokenSpan(s string, from int) (start, end int, ok bool) {
	i := from
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i >= len(s) {
		return 0, 0, false
	}
	start = i
	for i < len(s) && s[i] != ' ' && s[i] != '\t' {
		i++
	}
	return start, i, true
}

func matchesKnownHostToken(token, target string) bool {
	rawTok := strings.TrimSpace(token)
	rawTgt := strings.TrimSpace(target)
	if rawTok == "" || rawTgt == "" {
		return false
	}

	// Support OpenSSH HashKnownHosts format: |1|<base64-salt>|<base64-hmac-sha1>
	// Base64 is case-sensitive, so evaluate before lowercasing rawTok.
	if strings.HasPrefix(rawTok, "|1|") {
		return matchesHashedKnownHostToken(rawTok, rawTgt)
	}

	tok := strings.ToLower(rawTok)
	tgt := strings.ToLower(rawTgt)
	if tok == tgt {
		return true
	}
	if strings.HasPrefix(tok, "[") {
		closeIdx := strings.IndexByte(tok, ']')
		if closeIdx > 1 && closeIdx+2 < len(tok) && tok[closeIdx+1] == ':' {
			hostPart := tok[1:closeIdx]
			portPart := tok[closeIdx+2:]
			if hostPart == tgt && isASCIIPort(portPart) {
				return true
			}
		}
	}
	return false
}

func matchesHashedKnownHostToken(rawTok, rawTgt string) bool {
	parts := strings.Split(rawTok, "|")
	// Expected format: "" | "1" | "<base64-salt>" | "<base64-hash>"
	if len(parts) != 4 || parts[0] != "" || parts[1] != "1" || parts[2] == "" || parts[3] == "" {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	wantHash, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil || len(wantHash) != sha1.Size {
		return false
	}

	lowerTgt := strings.ToLower(rawTgt)
	if hmacSHA1Equal(salt, lowerTgt, wantHash) {
		return true
	}
	if rawTgt != lowerTgt && hmacSHA1Equal(salt, rawTgt, wantHash) {
		return true
	}
	return false
}

func hmacSHA1Equal(salt []byte, host string, wantHash []byte) bool {
	mac := hmac.New(sha1.New, salt)
	_, _ = mac.Write([]byte(host))
	return hmac.Equal(mac.Sum(nil), wantHash)
}

func isASCIIPort(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
