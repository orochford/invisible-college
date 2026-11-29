//go:build windows

package localmodels

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// pidAlive reports whether a process with this id exists on this machine: OpenProcess fails for an id that
// isn't running (access denied still means it exists).
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	const queryLimited = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
	h, err := syscall.OpenProcess(queryLimited, false, uint32(pid))
	if err != nil {
		return err == syscall.ERROR_ACCESS_DENIED
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if syscall.GetExitCodeProcess(h, &code) != nil {
		return true
	}
	return code == 259 // STILL_ACTIVE
}

func terminate(p *os.Process) { p.Kill() } // no SIGTERM on Windows

func setChildAttrs(cmd *exec.Cmd) {
	const createNoWindow = 0x08000000
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

func numCPU() int { return runtime.NumCPU() }
