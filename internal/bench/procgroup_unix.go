//go:build unix

package bench

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// isolate makes cmd the leader of a new process group. Two things follow:
//
//   - A terminal Ctrl-C reaches only the benchmark, not ssh and the
//     `modalbox ssh-proxy` it runs as its ProxyCommand, so the benchmark decides
//     when they stop (it lets a wake that is in flight finish, see
//     runner.wakeContext).
//   - stopGroup and killGroup reach that ProxyCommand too. Killing only ssh
//     would orphan it, and an orphaned ssh-proxy carries on with a wake nobody
//     is waiting for.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// stopGroup asks cmd and every process it started to exit. ssh-proxy turns
// SIGTERM into a cancelled context, so it abandons a wake it has not started
// and unwinds one it is in the middle of, instead of dying part-way.
func stopGroup(cmd *exec.Cmd) error {
	return signalGroup(cmd, syscall.SIGTERM)
}

// killGroup kills cmd and every process it started.
func killGroup(cmd *exec.Cmd) error {
	return signalGroup(cmd, syscall.SIGKILL)
}

func signalGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil {
		return nil
	}
	// isolate made the child's PID its process group ID.
	err := syscall.Kill(-cmd.Process.Pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
