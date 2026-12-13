//go:build unix

package main

import (
	"os"
	"syscall"
)

func execSSHInteractive(sshBin string, sshArgs []string) error {
	execArgv := append([]string{"ssh"}, sshArgs...)
	return syscall.Exec(sshBin, execArgv, os.Environ())
}
