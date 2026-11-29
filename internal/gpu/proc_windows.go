//go:build windows

package gpu

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// hideWindow: no console window flashing up when the tray's server probes the GPU.
func hideWindow(cmd *exec.Cmd) {
	const createNoWindow = 0x08000000
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

// noLoader says why the Vulkan builds cannot start: the loader, vulkan-1.dll, comes with the GPU driver into
// System32. Without it Windows would refuse to start them ("vulkan-1.dll was not found").
func noLoader() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	if _, err := os.Stat(filepath.Join(root, "System32", "vulkan-1.dll")); err != nil {
		return "no Vulkan driver: vulkan-1.dll is not in System32"
	}
	return ""
}
