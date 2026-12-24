package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var errExecUnsupported = errors.New("syscall exec unsupported on this platform")

func newSSHCmd() *cobra.Command {
	var (
		forwardAgent  bool
		localForwards []string
	)

	cmd := &cobra.Command{
		Use:   "ssh [flags] <name> [-- <cmd...>]",
		Short: "Open an interactive SSH session or run a command on a devbox",
		Long: `Connects to modalbox-<name> via OpenSSH (auto-waking the sandbox via ProxyCommand if paused). Additional arguments after the box name are executed remotely.

Local flags (-A, -L) must appear before <name>; flags after <name> are passed to the remote command.

Examples:
  modalbox ssh api
  modalbox ssh -A api git status
  modalbox ssh -L 8188:127.0.0.1:8188 studio`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
			}
			for _, spec := range localForwards {
				if err := validateSSHLocalForward(spec); err != nil {
					return err
				}
			}

			sshArgs := buildSSHArgs(name, args[1:], forwardAgent, localForwards...)
			return runSSH(cmd, sshArgs)
		},
	}

	cmd.Flags().BoolVarP(&forwardAgent, "forward-agent", "A", false, "Enable SSH agent forwarding (-A) for this session")
	cmd.Flags().StringArrayVarP(&localForwards, "local-forward", "L", nil, "Forward a local port to the box ([bind_address:]port:host:hostport; repeatable)")

	// Preserve flags intended for the remote command (e.g. `modalbox ssh api ls -la`).
	cmd.Flags().SetInterspersed(false)

	return cmd
}

func runSSH(cmd *cobra.Command, sshArgs []string) error {
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		return fmt.Errorf("ssh binary not found on PATH: %w", err)
	}
	return runSSHBin(cmd, sshBin, sshArgs)
}

func runSSHBin(cmd *cobra.Command, sshBin string, sshArgs []string) error {
	// When attached directly to OS stdio on Unix, exec ssh directly so TTY
	// signals (Ctrl-C, SIGWINCH, job control) are handled natively. On
	// platforms without execve (e.g. Windows), fall through to exec.CommandContext.
	if cmd.InOrStdin() == os.Stdin && cmd.OutOrStdout() == os.Stdout && cmd.ErrOrStderr() == os.Stderr {
		err := execSSHInteractive(sshBin, sshArgs)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errExecUnsupported) {
			return fmt.Errorf("exec ssh: %w", err)
		}
	}

	c := exec.CommandContext(cmd.Context(), sshBin, sshArgs...)
	c.Stdin = cmd.InOrStdin()
	c.Stdout = cmd.OutOrStdout()
	c.Stderr = cmd.ErrOrStderr()
	if err := c.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return &types.ExitError{Code: exitErr.ExitCode()}
		}
		return fmt.Errorf("run ssh: %w", err)
	}
	return nil
}

func buildSSHArgs(name string, remoteArgs []string, forwardAgent bool, localForwards ...string) []string {
	host := types.SSHHostPrefix + name
	sshArgs := make([]string, 0, 2+2*len(localForwards)+len(remoteArgs))
	if forwardAgent {
		sshArgs = append(sshArgs, "-A")
	}
	for _, fwd := range localForwards {
		sshArgs = append(sshArgs, "-L", fwd)
	}
	sshArgs = append(sshArgs, host)
	if len(remoteArgs) > 0 {
		sshArgs = append(sshArgs, remoteArgs...)
	}
	return sshArgs
}

// validateSSHLocalForward validates an OpenSSH -L TCP port-forwarding spec:
// [bind_address:]port:host:hostport. Empty bind_address (:port:host:hostport)
// and '*' (*:port:host:hostport) are accepted as OpenSSH wildcard binds; IPv6
// addresses must be bracketed (e.g. [::1]:8080:127.0.0.1:8080).
func validateSSHLocalForward(spec string) error {
	if spec == "" {
		return fmt.Errorf("invalid -L forward spec %q: must not be empty", spec)
	}
	if strings.HasPrefix(spec, "-") {
		return fmt.Errorf("invalid -L forward spec %q: must not start with '-'", spec)
	}
	if containsSpaceOrControl(spec) {
		return fmt.Errorf("invalid -L forward spec %q: must not contain whitespace or control characters", spec)
	}

	fields, err := splitSSHForwardFields(spec)
	if err != nil {
		return fmt.Errorf("invalid -L forward spec %q: %w", spec, err)
	}

	var bindAddr, localPortStr, host, hostPortStr string
	hasBind := false
	switch len(fields) {
	case 3:
		localPortStr, host, hostPortStr = fields[0], fields[1], fields[2]
	case 4:
		hasBind = true
		bindAddr, localPortStr, host, hostPortStr = fields[0], fields[1], fields[2], fields[3]
	default:
		return fmt.Errorf("invalid -L forward spec %q: expected [bind_address:]port:host:hostport", spec)
	}

	if hasBind && bindAddr != "" && bindAddr != "*" {
		if !isValidSSHHostOrIP(bindAddr) {
			return fmt.Errorf("invalid -L forward spec %q: invalid bind address %q", spec, bindAddr)
		}
	}
	if _, err := parsePortNumber(localPortStr); err != nil {
		return fmt.Errorf("invalid -L forward spec %q: local %w", spec, err)
	}
	if !isValidSSHHostOrIP(host) {
		return fmt.Errorf("invalid -L forward spec %q: invalid target host %q", spec, host)
	}
	if _, err := parsePortNumber(hostPortStr); err != nil {
		return fmt.Errorf("invalid -L forward spec %q: target %w", spec, err)
	}
	return nil
}

func splitSSHForwardFields(spec string) ([]string, error) {
	var fields []string
	var cur strings.Builder
	inBracket := false
	justClosedBracket := false

	for i := 0; i < len(spec); i++ {
		ch := spec[i]
		if justClosedBracket {
			if ch != ':' {
				return nil, fmt.Errorf("unexpected character %q after ']'", ch)
			}
			fields = append(fields, cur.String())
			cur.Reset()
			justClosedBracket = false
			continue
		}
		switch ch {
		case '[':
			if inBracket || cur.Len() > 0 {
				return nil, fmt.Errorf("unexpected '[' in forward spec")
			}
			inBracket = true
			cur.WriteByte(ch)
		case ']':
			if !inBracket {
				return nil, fmt.Errorf("unmatched ']' in forward spec")
			}
			inBracket = false
			cur.WriteByte(ch)
			justClosedBracket = true
		case ':':
			if inBracket {
				cur.WriteByte(ch)
			} else {
				fields = append(fields, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if inBracket {
		return nil, fmt.Errorf("unclosed '[' in forward spec")
	}
	fields = append(fields, cur.String())
	return fields, nil
}

func isValidSSHHostOrIP(h string) bool {
	if h == "" {
		return false
	}
	if strings.HasPrefix(h, "[") || strings.HasSuffix(h, "]") {
		if !strings.HasPrefix(h, "[") || !strings.HasSuffix(h, "]") {
			return false
		}
		inner := h[1 : len(h)-1]
		ip := net.ParseIP(inner)
		return ip != nil && strings.Contains(inner, ":")
	}
	if strings.ContainsAny(h, "[]") {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return !strings.Contains(h, ":")
	}
	if h[0] == '-' || h[0] == '.' || h[len(h)-1] == '.' || strings.Contains(h, "..") {
		return false
	}
	for i := 0; i < len(h); i++ {
		ch := h[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isAlpha && !isDigit && ch != '.' && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

func parsePortNumber(s string) (int, error) {
	if s == "" || s[0] == '0' {
		return 0, fmt.Errorf("port %q must be an integer between 1 and 65535", s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("port %q must be an integer between 1 and 65535", s)
		}
	}
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("port %q must be an integer between 1 and 65535", s)
	}
	return p, nil
}

func containsSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
