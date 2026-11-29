//go:build !windows

package localmodels

import (
	"os/exec"
	"syscall"
	"testing"
)

// deadPID is the pid of a process that has exited.
func deadPID(t *testing.T) int {
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

// reapZombie collects an adopted child that was killed (our test process is its parent, so it lingers as a
// zombie, which kill(0) still sees).
func reapZombie(pid int) {
	var ws syscall.WaitStatus
	syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
}
