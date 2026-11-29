package gpuinfo

import (
	"os/exec"
	"syscall"
)

// hideWindow: no console window flashes up when the tray-started server runs nvidia-smi.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
