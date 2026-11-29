//go:build windows

package localmodels

import (
	"os/exec"
	"testing"
)

func deadPID(t *testing.T) int {
	c := exec.Command("cmd", "/c", "exit")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

func reapZombie(int) {}
