//go:build !unix

package bench

import "os/exec"

// Process groups are not used on this platform: children share the console
// with the benchmark and only the child itself can be stopped.

func isolate(*exec.Cmd) {}

func stopGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func killGroup(cmd *exec.Cmd) error {
	return stopGroup(cmd)
}
