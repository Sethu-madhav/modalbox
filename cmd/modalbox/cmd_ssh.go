package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

var errExecUnsupported = errors.New("syscall exec unsupported on this platform")

func newSSHCmd() *cobra.Command {
	var forwardAgent bool

	cmd := &cobra.Command{
		Use:   "ssh <name> [-- <cmd...>]",
		Short: "Open an interactive SSH session or run a command on a devbox",
		Long:  "Connects to modalbox-<name> via OpenSSH (auto-waking the sandbox via ProxyCommand if paused). Additional arguments after the box name are executed remotely.",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
			}

			sshBin, err := exec.LookPath("ssh")
			if err != nil {
				return fmt.Errorf("ssh binary not found on PATH: %w", err)
			}

			sshArgs := buildSSHArgs(name, args[1:], forwardAgent)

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
		},
	}

	cmd.Flags().BoolVarP(&forwardAgent, "forward-agent", "A", false, "Enable SSH agent forwarding (-A) for this session")

	// Preserve flags intended for the remote command (e.g. `modalbox ssh api ls -la`).
	cmd.Flags().SetInterspersed(false)

	return cmd
}

func buildSSHArgs(name string, remoteArgs []string, forwardAgent bool) []string {
	host := types.SSHHostPrefix + name
	sshArgs := make([]string, 0, 2+len(remoteArgs))
	if forwardAgent {
		sshArgs = append(sshArgs, "-A")
	}
	sshArgs = append(sshArgs, host)
	if len(remoteArgs) > 0 {
		sshArgs = append(sshArgs, remoteArgs...)
	}
	return sshArgs
}
