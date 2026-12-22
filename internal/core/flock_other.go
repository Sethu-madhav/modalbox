//go:build !unix && !windows

package core

import "os"

func tryLockFile(_ *os.File, _ bool) error { return nil }
func unlockFile(_ *os.File) error          { return nil }
