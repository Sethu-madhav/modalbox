package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"github.com/spf13/cobra"

	"modalbox/internal/types"
)

func newSSHCmd() *cobra.Command {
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

			host := types.SSHHostPrefix + name
			sshArgs := make([]string, 0, 1+len(args)-1)
			sshArgs = append(sshArgs, host)
			if len(args) > 1 {
				sshArgs = append(sshArgs, args[1:]...)
			}

			// When attached directly to OS stdio, exec ssh directly so TTY signals
			// (Ctrl-C, SIGWINCH, job control) are handled natively.
			if cmd.InOrStdin() == os.Stdin && cmd.OutOrStdout() == os.Stdout && cmd.ErrOrStderr() == os.Stderr {
				execArgv := append([]string{"ssh"}, sshArgs...)
				if err := syscall.Exec(sshBin, execArgv, os.Environ()); err != nil {
					return fmt.Errorf("exec ssh: %w", err)
				}
				return nil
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

	// Preserve flags intended for the remote command (e.g. `modalbox ssh api ls -la`).
	cmd.Flags().SetInterspersed(false)

	return cmd
}
