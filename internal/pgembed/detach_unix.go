//go:build !windows

package pgembed

import (
	"os/exec"
	"syscall"
)

// detach puts the server in its own process group, so a Ctrl-C in the terminal reaches Dixie (which then stops
// it cleanly) and not Postgres directly.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
