//go:build !unix

package main

func execSSHInteractive(_ string, _ []string) error {
	return errExecUnsupported
}
