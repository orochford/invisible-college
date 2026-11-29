//go:build !windows && !darwin

package update

import (
	"fmt"
	"syscall"
)

func processAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// Install: the packaged app is built for Windows and macOS only.
func Install(string, InstallOptions) error {
	return fmt.Errorf("%w (no installer for this platform)", ErrManual)
}

// SelfUpdate: not on this platform.
func SelfUpdate() error { return fmt.Errorf("%w (no installer for this platform)", ErrManual) }
