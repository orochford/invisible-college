// Command dixie-tray is Invisible College's tray (Windows) and menu-bar (macOS) helper: it starts the server
// (`dixie serve`, the executable beside it), opens the app in the browser, shows whether it runs, starts and
// stops it, and quits (stopping the server and its Postgres cleanly).
//
// It is a separate program because a native tray needs cgo on macOS (fyne.io/systray calls Cocoa through
// Objective-C), and the dixie server must stay CGO_ENABLED=0 (one static binary, cross-compiled anywhere). On
// Windows fyne.io/systray is pure Go (syscalls into user32/shell32), on Linux it speaks D-Bus (StatusNotifierItem)
// without cgo. The tray finds the server through run/serve.json in the app's data folder, as `dixie stop` does,
// so a server started from a terminal is shown and stopped as well.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"fyne.io/systray"

	"dixie/tray/icon"
)

const appName = "Invisible College"

func dataRoot() string {
	if h := os.Getenv("DIXIE_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(base, appName)
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", appName)
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "dixie")
}

func dixieExe() string {
	exe, _ := os.Executable()
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	name := "dixie"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(exe), name)
}

type serveState struct {
	PID     int    `json:"pid"`
	Port    int    `json:"port"`
	URL     string `json:"url"`
	Version string `json:"version"`
}

func readState() (serveState, bool) {
	var s serveState
	b, err := os.ReadFile(filepath.Join(dataRoot(), "run", "serve.json"))
	if err != nil || json.Unmarshal(b, &s) != nil || s.Port == 0 {
		return s, false
	}
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/_go/health", s.Port))
	if err != nil {
		return s, false
	}
	resp.Body.Close()
	return s, resp.StatusCode == 200
}

type tray struct {
	mu                                        sync.Mutex
	child                                     *exec.Cmd
	starting                                  bool
	openWhenUp                                bool
	status, open, toggle, login, folder, quit *systray.MenuItem
	update, checkNow                          *systray.MenuItem
	offer                                     updateCheck // the update on offer (Available) or the last check
	updating                                  bool
}

func main() {
	t := &tray{openWhenUp: true}
	systray.Run(t.ready, func() {})
}

func (t *tray) ready() {
	systray.SetIcon(trayIcon())
	systray.SetTooltip(appName)
	if runtime.GOOS != "darwin" {
		systray.SetTitle(appName)
	}
	t.open = systray.AddMenuItem("Open "+appName, "Open in your browser")
	t.status = systray.AddMenuItem("Starting…", "")
	t.status.Disable()
	systray.AddSeparator()
	t.toggle = systray.AddMenuItem("Stop", "Start or stop the research server")
	t.login = systray.AddMenuItemCheckbox("Start at login", "Start "+appName+" when you log in", loginEnabled())
	t.folder = systray.AddMenuItem("Show data folder", "Your library, settings and database")
	systray.AddSeparator()
	t.update = systray.AddMenuItem("Update", "Download and install the new version")
	t.update.Hide()
	t.checkNow = systray.AddMenuItem("Check for updates", "Ask whether a newer version is out (nothing installs without your click)")
	systray.AddSeparator()
	t.quit = systray.AddMenuItem("Quit "+appName, "Stop the server and quit")

	if _, up := readState(); !up {
		t.start()
	}
	go t.watch()
	go t.checkDaily()
	go func() {
		for {
			select {
			case <-t.open.ClickedCh:
				if s, up := readState(); up {
					openURL(s.URL)
				} else {
					t.openWhenUp = true
					t.start()
				}
			case <-t.toggle.ClickedCh:
				if _, up := readState(); up {
					t.stop()
				} else {
					t.start()
				}
			case <-t.login.ClickedCh:
				on := !t.login.Checked()
				if err := setLogin(on); err == nil {
					if on {
						t.login.Check()
					} else {
						t.login.Uncheck()
					}
				}
			case <-t.checkNow.ClickedCh:
				go t.check(true)
			case <-t.update.ClickedCh:
				go t.applyUpdate()
			case <-t.folder.ClickedCh:
				os.MkdirAll(dataRoot(), 0o700)
				openURL(dataRoot())
			case <-t.quit.ClickedCh:
				t.status.SetTitle("Stopping…")
				t.stop()
				systray.Quit()
				return
			}
		}
	}()
}

// watch refreshes the status line and opens the browser the first time the server is up.
func (t *tray) watch() {
	for {
		s, up := readState()
		t.mu.Lock()
		starting := t.starting
		if up {
			t.starting = false
		}
		openNow := up && t.openWhenUp
		if openNow {
			t.openWhenUp = false
		}
		t.mu.Unlock()
		switch {
		case up:
			t.status.SetTitle("Running (port " + fmt.Sprint(s.Port) + ")")
			t.toggle.SetTitle("Stop")
			t.open.Enable()
		case starting:
			t.status.SetTitle("Starting… (the first start takes a minute)")
			t.toggle.SetTitle("Stop")
		default:
			t.status.SetTitle("Stopped")
			t.toggle.SetTitle("Start")
		}
		if openNow {
			openURL(s.URL)
		}
		time.Sleep(2 * time.Second)
	}
}

func (t *tray) start() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.starting {
		return
	}
	logs := filepath.Join(dataRoot(), "logs")
	os.MkdirAll(logs, 0o700)
	lf, err := os.OpenFile(filepath.Join(logs, "dixie.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.status.SetTitle("Can't write the log: " + err.Error())
		return
	}
	cmd := exec.Command(dixieExe(), "serve")
	cmd.Stdout, cmd.Stderr = lf, lf
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		lf.Close()
		t.status.SetTitle("Can't start: " + err.Error())
		return
	}
	t.child, t.starting = cmd, true
	go func() {
		cmd.Wait()
		lf.Close()
		t.mu.Lock()
		if t.child == cmd {
			t.child, t.starting = nil, false
		}
		t.mu.Unlock()
	}()
}

// stop asks the server to stop (dixie stop: the control endpoint, then its own clean shutdown of Postgres).
func (t *tray) stop() {
	cmd := exec.Command(dixieExe(), "stop")
	hideWindow(cmd)
	cmd.Run()
	t.mu.Lock()
	c := t.child
	t.mu.Unlock()
	if c != nil && c.Process != nil {
		done := make(chan struct{})
		go func() {
			for i := 0; i < 120; i++ {
				t.mu.Lock()
				gone := t.child != c
				t.mu.Unlock()
				if gone {
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
			close(done)
		}()
		<-done
	}
}

func openURL(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	hideWindow(cmd)
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

// trayIcon is the icon as PNG, wrapped in an ICO on Windows.
func trayIcon() []byte {
	const n = 64
	p := icon.PNG(n)
	if runtime.GOOS != "windows" {
		return p
	}
	// ICO with one PNG entry (Vista and later read PNG-compressed icons)
	var ico bytes.Buffer
	binary.Write(&ico, binary.LittleEndian, []uint16{0, 1, 1})
	ico.Write([]byte{n, n, 0, 0})
	binary.Write(&ico, binary.LittleEndian, []uint16{1, 32})
	binary.Write(&ico, binary.LittleEndian, []uint32{uint32(len(p)), 22})
	ico.Write(p)
	return ico.Bytes()
}
