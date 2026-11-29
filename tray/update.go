package main

// Updates: the tray asks `dixie update check --json` once a day (and on "Check for updates"), shows "Update to X"
// when the signed feed has a newer version, and only on that click downloads it (`dixie update download`, size,
// sha256 and the feed's signature checked) and hands over to `dixie update install`: the silent Inno Setup
// installer on Windows, an atomic swap of the .app on macOS. Nothing updates on its own.

import (
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"fyne.io/systray"
)

type updateCheck struct {
	Check struct {
		Current   string `json:"current"`
		Latest    string `json:"latest"`
		Available bool   `json:"available"`
		NotesURL  string `json:"notes_url"`
		PageURL   string `json:"page_url"`
		Asset     *struct {
			Size int64 `json:"size"`
		} `json:"asset"`
	} `json:"check"`
	SelfUpdate bool   `json:"self_update"`
	File       string `json:"file"`
	Error      string `json:"error"`
}

func runJSON(args ...string) (updateCheck, error) {
	var r updateCheck
	cmd := exec.Command(dixieExe(), args...)
	hideWindow(cmd)
	out, err := cmd.Output() // a failed check still prints its JSON (with "error") and exits 1
	if jerr := json.Unmarshal(out, &r); jerr != nil {
		if err == nil {
			err = jerr
		}
		return r, err
	}
	return r, nil
}

// checkDaily checks two minutes after start, then every 24 hours.
func (t *tray) checkDaily() {
	time.Sleep(2 * time.Minute)
	for {
		t.check(false)
		time.Sleep(24 * time.Hour)
	}
}

// check asks for the feed; asked says the person clicked "Check for updates" (so say the outcome).
func (t *tray) check(asked bool) {
	t.mu.Lock()
	busy := t.updating
	t.mu.Unlock()
	if busy {
		return
	}
	if asked {
		t.checkNow.SetTitle("Checking for updates…")
	}
	r, err := runJSON("update", "check", "--json")
	t.mu.Lock()
	if err == nil && r.Error == "" {
		t.offer = r
	}
	t.mu.Unlock()
	switch {
	case err == nil && r.Error == "" && r.Check.Available:
		t.update.SetTitle("Update to " + r.Check.Latest)
		t.update.SetTooltip("You have " + r.Check.Current + ". Click to download and install " + r.Check.Latest)
		t.update.Enable()
		t.update.Show()
		t.checkNow.SetTitle("Check for updates")
	case asked && (err != nil || r.Error != ""):
		msg := r.Error
		if msg == "" && err != nil {
			msg = err.Error()
		}
		t.checkNow.SetTitle("Couldn't check: " + clip(msg, 60))
	case asked:
		t.checkNow.SetTitle("Up to date (" + r.Check.Current + ")")
	}
}

// applyUpdate downloads, verifies, stops the server and hands over to the installer; the tray quits so its files
// can be replaced (the installer or the new app starts it again).
func (t *tray) applyUpdate() {
	t.mu.Lock()
	if t.updating {
		t.mu.Unlock()
		return
	}
	offer := t.offer
	t.updating = true
	t.mu.Unlock()
	done := func(title string) {
		t.mu.Lock()
		t.updating = false
		t.mu.Unlock()
		t.update.SetTitle(title)
		t.update.Enable()
	}
	if !offer.SelfUpdate {
		// translocated, on the disk image, or read-only: the person downloads it
		if u := firstNonEmpty(offer.Check.PageURL, offer.Check.NotesURL); u != "" {
			openURL(u)
		}
		done("Update to " + offer.Check.Latest + " (download page)")
		return
	}
	t.update.Disable()
	t.update.SetTitle("Downloading " + offer.Check.Latest + "…")
	r, err := runJSON("update", "download", "--json")
	if err != nil || r.Error != "" || r.File == "" {
		msg := r.Error
		if msg == "" && err != nil {
			msg = err.Error()
		}
		done("Update failed: " + clip(msg, 60) + " (click to retry)")
		return
	}
	t.update.SetTitle("Installing " + r.Check.Latest + "…")
	t.status.SetTitle("Stopping for the update…")
	t.stop()
	cmd := exec.Command(dixieExe(), "update", "install", r.File, "--wait-pid", strconv.Itoa(os.Getpid()))
	hideWindow(cmd)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		done("Update failed: " + clip(err.Error(), 60))
		t.start()
		return
	}
	cmd.Process.Release()
	systray.Quit()
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func clip(s string, n int) string {
	s = strings.TrimSpace(strings.SplitN(s, "\n", 2)[0])
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
