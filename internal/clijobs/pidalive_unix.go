//go:build !windows

package clijobs

import (
	"errors"
	"syscall"
)

// pidAlive reports whether a process with this id exists on this machine (signal 0 checks without sending).
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
