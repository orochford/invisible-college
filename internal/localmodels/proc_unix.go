//go:build !windows

package localmodels

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// pidAlive reports whether a process with this id exists on this machine (signal 0 checks without sending).
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func terminate(p *os.Process) { p.Signal(syscall.SIGTERM) }

func setChildAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // not killed by the terminal's ^C before we stop it
	setDeathSignal(cmd.SysProcAttr)
}

func numCPU() int { return runtime.NumCPU() }
