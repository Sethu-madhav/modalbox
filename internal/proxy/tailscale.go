package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const launchdLabel = "com.modalbox.serve"

// CommandRunner executes a CLI command and returns its stdout (or combined output on error).
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

var (
	commandRunnerMu sync.RWMutex
	commandRunner   CommandRunner = defaultCommandRunner
)

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return out, fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return out, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return out, nil
}

func getCommandRunner() CommandRunner {
	commandRunnerMu.RLock()
	defer commandRunnerMu.RUnlock()
	return commandRunner
}

// SetCommandRunner replaces the command runner used by Tailscale helpers and returns
// a restore function. Primarily intended for unit tests.
func SetCommandRunner(fn CommandRunner) func() {
	commandRunnerMu.Lock()
	prev := commandRunner
	if fn == nil {
		commandRunner = defaultCommandRunner
	} else {
		commandRunner = fn
	}
	commandRunnerMu.Unlock()

	return func() {
		commandRunnerMu.Lock()
		commandRunner = prev
		commandRunnerMu.Unlock()
	}
}

// TailscaleServeCommand returns the command arguments to publish addr over Tailscale HTTPS.
func TailscaleServeCommand(addr string) []string {
	target := strings.TrimSpace(addr)
	if target == "" {
		target = types.DefaultProxyAddr
	}
	if strings.HasPrefix(target, ":") {
		target = "127.0.0.1" + target
	}
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = "http://" + target
	}
	return []string{"tailscale", "serve", "--bg", target}
}

type tailscaleStatusJSON struct {
	Self *struct {
		DNSName string `json:"DNSName"`
	} `json:"Self"`
	MagicDNSSuffix string `json:"MagicDNSSuffix"`
}

// ParseTailscaleStatusJSON extracts the tailnet DNS domain from `tailscale status --json` output.
// Prefers Self.DNSName (trailing dot stripped) and falls back to MagicDNSSuffix.
func ParseTailscaleStatusJSON(data []byte) (string, error) {
	var status tailscaleStatusJSON
	if err := json.Unmarshal(data, &status); err != nil {
		return "", fmt.Errorf("parse tailscale status json: %w", err)
	}
	if status.Self != nil {
		if dns := strings.TrimSuffix(strings.TrimSpace(status.Self.DNSName), "."); dns != "" {
			return dns, nil
		}
	}
	if suffix := strings.TrimSuffix(strings.TrimSpace(status.MagicDNSSuffix), "."); suffix != "" {
		return suffix, nil
	}
	return "", errors.New("tailscale status did not contain Self.DNSName or MagicDNSSuffix")
}

// DetectTailscaleDomain runs `tailscale status --json` via the configured command runner
// and returns the detected Tailscale DNS domain.
func DetectTailscaleDomain(ctx context.Context) (string, error) {
	return DetectTailscaleDomainWithRunner(ctx, getCommandRunner())
}

// DetectTailscaleDomainWithRunner runs `tailscale status --json` with the supplied runner
// and returns the detected Tailscale DNS domain.
func DetectTailscaleDomainWithRunner(ctx context.Context, run CommandRunner) (string, error) {
	if run == nil {
		run = defaultCommandRunner
	}
	out, err := run(ctx, "tailscale", "status", "--json")
	if err != nil {
		return "", fmt.Errorf("detect tailscale domain: %w", err)
	}
	return ParseTailscaleStatusJSON(out)
}

// SetupTailscaleServe runs `tailscale serve --bg http://<addr>` and returns the detected tailnet domain.
func SetupTailscaleServe(ctx context.Context, addr string) (string, error) {
	return SetupTailscaleServeWithRunner(ctx, addr, getCommandRunner())
}

// SetupTailscaleServeWithRunner runs `tailscale serve --bg http://<addr>` with run
// and returns the detected tailnet domain.
func SetupTailscaleServeWithRunner(ctx context.Context, addr string, run CommandRunner) (string, error) {
	if run == nil {
		run = defaultCommandRunner
	}
	cmd := TailscaleServeCommand(addr)
	if _, err := run(ctx, cmd[0], cmd[1:]...); err != nil {
		return "", fmt.Errorf("setup tailscale serve: %w", err)
	}
	return DetectTailscaleDomainWithRunner(ctx, run)
}

// RenderLaunchdPlist renders a macOS LaunchAgent XML property list for `modalbox serve`.
func RenderLaunchdPlist(binaryPath, addr string, tailscale bool, stateDir string) string {
	bin := strings.TrimSpace(binaryPath)
	if bin == "" {
		bin = "modalbox"
	}
	listenAddr := strings.TrimSpace(addr)
	if listenAddr == "" {
		listenAddr = types.DefaultProxyAddr
	}
	logPath := "serve.log"
	if strings.TrimSpace(stateDir) != "" {
		logPath = filepath.Join(strings.TrimSpace(stateDir), "serve.log")
	}

	args := []string{bin, "serve", "--addr", listenAddr}
	if tailscale {
		args = append(args, "--tailscale")
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	b.WriteString("\t<key>Label</key>\n")
	b.WriteString("\t<string>" + xmlEscape(launchdLabel) + "</string>\n")
	b.WriteString("\t<key>ProgramArguments</key>\n")
	b.WriteString("\t<array>\n")
	for _, arg := range args {
		b.WriteString("\t\t<string>" + xmlEscape(arg) + "</string>\n")
	}
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>EnvironmentVariables</key>\n")
	b.WriteString("\t<dict>\n")
	b.WriteString("\t\t<key>PATH</key>\n")
	b.WriteString("\t\t<string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>\n")
	b.WriteString("\t</dict>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n")
	b.WriteString("\t<true/>\n")
	b.WriteString("\t<key>KeepAlive</key>\n")
	b.WriteString("\t<true/>\n")
	b.WriteString("\t<key>StandardOutPath</key>\n")
	b.WriteString("\t<string>" + xmlEscape(logPath) + "</string>\n")
	b.WriteString("\t<key>StandardErrorPath</key>\n")
	b.WriteString("\t<string>" + xmlEscape(logPath) + "</string>\n")
	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return b.String()
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// InstallLaunchdToPath renders and atomically writes the LaunchAgent plist to plistPath (0644).
func InstallLaunchdToPath(plistPath, binaryPath, addr string, tailscale bool, stateDir string) error {
	if strings.TrimSpace(plistPath) == "" {
		return fmt.Errorf("%w: plistPath is required", types.ErrInvalidConfig)
	}
	dir := filepath.Dir(plistPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create launchd directory %s: %w", dir, err)
	}
	if strings.TrimSpace(stateDir) != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return fmt.Errorf("create state directory %s: %w", stateDir, err)
		}
	}

	content := RenderLaunchdPlist(binaryPath, addr, tailscale, stateDir)

	tmpFile, err := os.CreateTemp(dir, ".com.modalbox.serve.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp plist: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.WriteString(content); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp plist: %w", err)
	}
	if err := tmpFile.Chmod(0o644); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp plist: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp plist: %w", err)
	}
	if err := os.Rename(tmpPath, plistPath); err != nil {
		return fmt.Errorf("install plist %s: %w", plistPath, err)
	}
	cleanup = false
	return nil
}

// InstallLaunchd installs the modalbox LaunchAgent plist into ~/Library/LaunchAgents/com.modalbox.serve.plist.
func InstallLaunchd(binaryPath, addr string, tailscale bool, stateDir string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	if strings.TrimSpace(stateDir) == "" {
		stateDir, err = types.StateDir()
		if err != nil {
			return "", err
		}
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
	if err := InstallLaunchdToPath(plistPath, binaryPath, addr, tailscale, stateDir); err != nil {
		return "", err
	}
	return plistPath, nil
}
