package pgembed

import (
	"os/exec"
	"syscall"
)

const createNewProcessGroup = 0x00000200
const createNoWindow = 0x08000000

// detach starts pg_ctl (and so the server) in its own process group without a console window: a Ctrl-C in
// Dixie's console doesn't reach it, and no black window flashes up from the tray.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup | createNoWindow}
}
