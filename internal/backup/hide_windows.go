package backup

import (
	"os/exec"
	"syscall"
)

// hideWindow: no console window flashes up when the tray's server runs pg_dump.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
