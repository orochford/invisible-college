package update

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrManual means this install can't be replaced in place (an app run straight from the dmg, a translocated or
// read-only copy): the person downloads the update by hand from the release page.
var ErrManual = errors.New("this copy can't update itself: download the new version from the release page")

// InstallOptions are `dixie update install`'s.
type InstallOptions struct {
	App      string // macOS: the .app to replace (default: the bundle this executable is in)
	WaitPID  int    // wait for this process (the tray) to exit first
	Relaunch bool   // macOS: open the new app afterwards
	Logf     func(string, ...any)
}

func (o InstallOptions) logf(f string, a ...any) {
	if o.Logf != nil {
		o.Logf(f, a...)
	}
}

// AppBundle is the .app this executable runs from ("" when it isn't in one).
func AppBundle() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if i := strings.Index(exe, ".app/Contents/MacOS/"); i >= 0 {
		return exe[:i+4]
	}
	return ""
}

// CanReplace says whether the bundle at app can be swapped in place: not translocated, not on a mounted disk
// image, and its folder writable.
func CanReplace(app string) error {
	if app == "" {
		return fmt.Errorf("%w (not running from an app bundle)", ErrManual)
	}
	if strings.Contains(app, "/AppTranslocation/") || strings.HasPrefix(app, "/Volumes/") {
		return fmt.Errorf("%w (%s is translocated or on a disk image: move it to Applications first)", ErrManual, app)
	}
	dir := filepath.Dir(app)
	f, err := os.CreateTemp(dir, ".ic-update-probe-")
	if err != nil {
		return fmt.Errorf("%w (%s is not writable)", ErrManual, dir)
	}
	f.Close()
	os.Remove(f.Name())
	return nil
}

// SwapApp replaces the bundle at app with the one at src, so that app is always either the old bundle or the
// whole new one: src is copied to "<app>.new" beside it, the old bundle is renamed to "<app>.old", the new one
// into place, and the old one removed. If the second rename fails the old bundle is put back.
func SwapApp(src, app string, copyTree func(src, dst string) error) error {
	if copyTree == nil {
		copyTree = CopyTree
	}
	next, old := app+".new", app+".old"
	os.RemoveAll(next)
	os.RemoveAll(old)
	if err := copyTree(src, next); err != nil {
		os.RemoveAll(next)
		return fmt.Errorf("copying the new app: %w", err)
	}
	if _, err := os.Stat(filepath.Join(next, "Contents", "Info.plist")); err != nil {
		os.RemoveAll(next)
		return fmt.Errorf("the new app has no Contents/Info.plist")
	}
	if err := os.Rename(app, old); err != nil {
		os.RemoveAll(next)
		return err
	}
	if err := os.Rename(next, app); err != nil {
		if rerr := os.Rename(old, app); rerr != nil {
			return fmt.Errorf("%v; and putting the old app back failed: %v (it is at %s)", err, rerr, old)
		}
		return err
	}
	return os.RemoveAll(old)
}

// CopyTree copies a directory tree with its modes and symlinks (a bundle's Frameworks use symlinks).
func CopyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(l, target)
		case info.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

// waitExit waits up to two minutes for pid to exit.
func waitExit(pid int) {
	if pid <= 0 {
		return
	}
	for i := 0; i < 240 && processAlive(pid); i++ {
		time.Sleep(500 * time.Millisecond)
	}
}
