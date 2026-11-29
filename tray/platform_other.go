//go:build !windows && !darwin

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func hideWindow(*exec.Cmd) {}

func autostartFile() string {
	cfg, _ := os.UserConfigDir()
	return filepath.Join(cfg, "autostart", "invisible-college.desktop")
}

func loginEnabled() bool { _, err := os.Stat(autostartFile()); return err == nil }

func setLogin(on bool) error {
	if !on {
		return os.Remove(autostartFile())
	}
	exe, _ := os.Executable()
	os.MkdirAll(filepath.Dir(autostartFile()), 0o755)
	return os.WriteFile(autostartFile(), []byte("[Desktop Entry]\nType=Application\nName="+appName+"\nExec=\""+exe+"\"\n"), 0o644)
}

func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
