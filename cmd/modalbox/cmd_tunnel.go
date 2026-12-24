package main

import (
	"fmt"
	"net"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

type tunnelPortSpec struct {
	Local  int
	Remote int
}

func newTunnelCmd() *cobra.Command {
	var bindAddr string

	cmd := &cobra.Command{
		Use:   "tunnel <name> <port...>",
		Short: "Forward local ports to a devbox over SSH",
		Long: `Forwards one or more local ports to 127.0.0.1 inside modalbox-<name> over an
authenticated OpenSSH tunnel (auto-waking the sandbox via ProxyCommand if paused).

Ports bind to 127.0.0.1 by default so forwarded services stay private to this
machine. Each port argument is either <port> (same local and remote port) or
<local>:<remote>.

Examples:
  modalbox tunnel studio 8188
  modalbox tunnel studio 8188 6006
  modalbox tunnel studio 3000:8080
  modalbox tunnel studio 8188 --bind ::1`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
			}

			bind, err := normalizeTunnelBind(bindAddr)
			if err != nil {
				return err
			}

			ports, err := parseTunnelPortSpecs(args[1:])
			if err != nil {
				return err
			}

			sshBin, err := exec.LookPath("ssh")
			if err != nil {
				return fmt.Errorf("ssh binary not found on PATH: %w", err)
			}

			sshArgs := buildTunnelSSHArgs(name, bind, ports)
			_, _ = fmt.Fprint(cmd.OutOrStdout(), formatTunnelBanner(name, bind, ports))
			return runSSHBin(cmd, sshBin, sshArgs)
		},
	}

	cmd.Flags().StringVar(&bindAddr, "bind", "127.0.0.1", "Local bind address for forwarded ports (e.g. 127.0.0.1, ::1, localhost, 0.0.0.0)")

	return cmd
}

// normalizeTunnelBind validates --bind and returns a normalized address ready
// for OpenSSH -L specs and http:// display URLs (wrapping IPv6 in [...]).
func normalizeTunnelBind(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("invalid --bind address %q: must not be empty", raw)
	}
	if strings.HasPrefix(raw, "-") {
		return "", fmt.Errorf("invalid --bind address %q: must not start with '-'", raw)
	}
	if containsSpaceOrControl(raw) {
		return "", fmt.Errorf("invalid --bind address %q: must not contain whitespace or control characters", raw)
	}

	if strings.EqualFold(raw, "localhost") {
		return "localhost", nil
	}

	if strings.HasPrefix(raw, "[") || strings.HasSuffix(raw, "]") {
		if !strings.HasPrefix(raw, "[") || !strings.HasSuffix(raw, "]") {
			return "", fmt.Errorf("invalid --bind address %q: mismatched brackets", raw)
		}
		inner := raw[1 : len(raw)-1]
		ip := net.ParseIP(inner)
		if ip == nil || !strings.Contains(inner, ":") {
			return "", fmt.Errorf("invalid --bind address %q: expected IPv6 address inside brackets", raw)
		}
		return "[" + ip.String() + "]", nil
	}

	ip := net.ParseIP(raw)
	if ip == nil {
		return "", fmt.Errorf("invalid --bind address %q: must be localhost or an IP address", raw)
	}
	if strings.Contains(raw, ":") {
		return "[" + ip.String() + "]", nil
	}
	return ip.String(), nil
}

func parseTunnelPortSpec(raw string) (tunnelPortSpec, error) {
	if raw == "" || containsSpaceOrControl(raw) {
		return tunnelPortSpec{}, fmt.Errorf("invalid port spec %q: expected <port> or <local>:<remote>", raw)
	}

	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 1:
		p, err := parsePortNumber(parts[0])
		if err != nil {
			return tunnelPortSpec{}, fmt.Errorf("invalid port spec %q: %w", raw, err)
		}
		return tunnelPortSpec{Local: p, Remote: p}, nil
	case 2:
		localPort, err := parsePortNumber(parts[0])
		if err != nil {
			return tunnelPortSpec{}, fmt.Errorf("invalid port spec %q: local %w", raw, err)
		}
		remotePort, err := parsePortNumber(parts[1])
		if err != nil {
			return tunnelPortSpec{}, fmt.Errorf("invalid port spec %q: remote %w", raw, err)
		}
		return tunnelPortSpec{Local: localPort, Remote: remotePort}, nil
	default:
		return tunnelPortSpec{}, fmt.Errorf("invalid port spec %q: expected <port> or <local>:<remote>", raw)
	}
}

func parseTunnelPortSpecs(rawSpecs []string) ([]tunnelPortSpec, error) {
	ports := make([]tunnelPortSpec, 0, len(rawSpecs))
	seenLocal := make(map[int]bool, len(rawSpecs))
	for _, raw := range rawSpecs {
		spec, err := parseTunnelPortSpec(raw)
		if err != nil {
			return nil, err
		}
		if seenLocal[spec.Local] {
			return nil, fmt.Errorf("duplicate local port %d", spec.Local)
		}
		seenLocal[spec.Local] = true
		ports = append(ports, spec)
	}
	return ports, nil
}

func buildTunnelSSHArgs(name string, bind string, ports []tunnelPortSpec) []string {
	sshArgs := make([]string, 0, 4+2*len(ports))
	sshArgs = append(sshArgs, "-N", "-o", "ExitOnForwardFailure=yes")
	for _, p := range ports {
		spec := fmt.Sprintf("%s:%d:127.0.0.1:%d", bind, p.Local, p.Remote)
		sshArgs = append(sshArgs, "-L", spec)
	}
	sshArgs = append(sshArgs, types.SSHHostPrefix+name)
	return sshArgs
}

func formatTunnelBanner(name string, bind string, ports []tunnelPortSpec) string {
	host := types.SSHHostPrefix + name
	var b strings.Builder
	if len(ports) == 1 {
		p := ports[0]
		fmt.Fprintf(&b, "Forwarding http://%s:%d -> %s:%d (Ctrl-C to stop)\n", bind, p.Local, host, p.Remote)
		return b.String()
	}
	for _, p := range ports {
		fmt.Fprintf(&b, "Forwarding http://%s:%d -> %s:%d\n", bind, p.Local, host, p.Remote)
	}
	if len(ports) > 1 {
		b.WriteString("Press Ctrl-C to stop.\n")
	}
	return b.String()
}
