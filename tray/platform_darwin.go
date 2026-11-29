package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func hideWindow(*exec.Cmd) {}

func agentPlist() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", "college.invisible.tray.plist")
}

func loginEnabled() bool { _, err := os.Stat(agentPlist()); return err == nil }

// setLogin writes or removes a LaunchAgent that opens the app bundle at login.
func setLogin(on bool) error {
	if !on {
		return os.Remove(agentPlist())
	}
	exe, _ := os.Executable()
	app := exe
	if i := strings.Index(exe, ".app/"); i >= 0 {
		app = exe[:i+4]
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>college.invisible.tray</string>
<key>ProgramArguments</key><array><string>/usr/bin/open</string><string>-a</string><string>` + xmlEscape(app) + `</string></array>
<key>RunAtLoad</key><true/>
</dict></plist>
`
	os.MkdirAll(filepath.Dir(agentPlist()), 0o755)
	return os.WriteFile(agentPlist(), []byte(plist), 0o644)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// detach puts the updater in its own process group, so it outlives the tray.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
