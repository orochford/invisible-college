package main

import (
	"os"
	"os/exec"
	"syscall"
)

const runKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

func loginEnabled() bool {
	cmd := exec.Command("reg", "query", runKey, "/v", appName)
	hideWindow(cmd)
	return cmd.Run() == nil
}

// setLogin adds or removes the tray in the user's Run key (no administrator rights needed).
func setLogin(on bool) error {
	exe, _ := os.Executable()
	var cmd *exec.Cmd
	if on {
		cmd = exec.Command("reg", "add", runKey, "/v", appName, "/t", "REG_SZ", "/d", `"`+exe+`"`, "/f")
	} else {
		cmd = exec.Command("reg", "delete", runKey, "/v", appName, "/f")
	}
	hideWindow(cmd)
	return cmd.Run()
}

// detach: the updater gets its own process group (and no console), so it outlives the tray.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000 | 0x00000200} // CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP
}
