package update

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func processAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// Install mounts the dmg, swaps the .app in place (SwapApp, with ditto so signatures and extended attributes
// survive) and opens the new app. The server must be stopped first (the caller runs `dixie stop`).
func Install(dmg string, o InstallOptions) error {
	app := o.App
	if app == "" {
		app = AppBundle()
	}
	if err := CanReplace(app); err != nil {
		return err
	}
	waitExit(o.WaitPID)
	mnt, err := os.MkdirTemp("", "ic-update-")
	if err != nil {
		return err
	}
	defer os.Remove(mnt)
	if out, err := exec.Command("hdiutil", "attach", "-nobrowse", "-readonly", "-noautoopen", "-mountpoint", mnt, dmg).CombinedOutput(); err != nil {
		return fmt.Errorf("hdiutil attach: %v: %s", err, out)
	}
	defer exec.Command("hdiutil", "detach", "-force", mnt).Run()
	src := filepath.Join(mnt, filepath.Base(app))
	if _, err := os.Stat(src); err != nil {
		m, _ := filepath.Glob(filepath.Join(mnt, "*.app"))
		if len(m) != 1 {
			return fmt.Errorf("no app in %s", dmg)
		}
		src = m[0]
	}
	// unsigned test builds are ad-hoc signed: check the seal is intact (a Developer ID check comes with signing)
	if out, err := exec.Command("codesign", "--verify", src).CombinedOutput(); err != nil {
		return fmt.Errorf("the new app's signature does not verify: %v: %s", err, out)
	}
	o.logf("replacing %s", app)
	if err := SwapApp(src, app, func(s, d string) error {
		if out, err := exec.Command("ditto", s, d).CombinedOutput(); err != nil {
			return fmt.Errorf("ditto: %v: %s", err, out)
		}
		return nil
	}); err != nil {
		return err
	}
	exec.Command("xattr", "-dr", "com.apple.quarantine", app).Run()
	if o.Relaunch {
		return exec.Command("open", app).Run()
	}
	return nil
}

// SelfUpdate says whether this copy can install an update itself (nil) or the person must download it.
func SelfUpdate() error { return CanReplace(AppBundle()) }
