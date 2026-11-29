package update

import (
	"os/exec"
	"syscall"
)

func processAlive(pid int) bool {
	const synchronize = 0x00100000
	h, err := syscall.OpenProcess(synchronize, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	ev, _ := syscall.WaitForSingleObject(h, 0)
	return ev == syscall.WAIT_TIMEOUT
}

// Install starts the Inno Setup installer silently for this user and returns at once: the installer's
// PrepareToInstall runs `dixie stop`, Restart Manager closes the tray, and /UPDATE=1 makes it start the tray
// again at the end. dixie.exe must not be running when the installer copies files, so this process exits right
// after starting it.
func Install(installer string, o InstallOptions) error {
	waitExit(o.WaitPID)
	cmd := exec.Command(installer, "/SILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/CURRENTUSER", "/UPDATE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000008 | 0x00000200} // DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP
	if err := cmd.Start(); err != nil {
		return err
	}
	o.logf("started %s", installer)
	return cmd.Process.Release()
}

// SelfUpdate: the installer updates any per-user install.
func SelfUpdate() error { return nil }
