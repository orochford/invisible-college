package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/backup"
	"dixie/internal/paths"
	"dixie/internal/testdb"
)

type fakeRunner struct {
	created  []bool
	restored []string
}

func (f *fakeRunner) Create(withFiles bool) error {
	f.created = append(f.created, withFiles)
	return nil
}
func (f *fakeRunner) Restore(name string, c, w bool) error {
	f.restored = append(f.restored, name+map[bool]string{true: "+config", false: ""}[c]+map[bool]string{true: "+ws", false: ""}[w])
	return nil
}
func (f *fakeRunner) Status() BackupStatus { return BackupStatus{} }

func TestBackupsPage(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "CREATE TABLE settings(key text primary key, value text); INSERT INTO settings VALUES('web_token', 'tok')"); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	paths.SetRoot(root)
	defer paths.SetRoot("")
	name := "2026-11-29_101500-manual"
	dir := filepath.Join(root, "Backups", name)
	os.MkdirAll(dir, 0o700)
	b, _ := json.Marshal(backup.Manifest{Format: 1, Name: name, Kind: "manual", Created: time.Now().Add(-time.Hour),
		Areas: []backup.AreaDump{{Area: backup.Area{Name: "invisible-college", Title: "Invisible College", Database: "dixie"}, File: "dixie.dump", Documents: 594, Schema: 8}}})
	os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o600)

	fr := &fakeRunner{}
	Backups = fr
	defer func() { Backups = nil }()
	s := New(pool, "Test", "test", "")
	ts := httptest.NewServer(s)
	defer ts.Close()
	get := func(path string) (int, string) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path string, form url.Values) (int, string) {
		req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", ts.URL)
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Location")
	}

	code, body := get("/system/backups?t=tok")
	if code != 200 || !strings.Contains(body, name) || !strings.Contains(body, "594 docs") || !strings.Contains(body, "Back up now") {
		t.Fatalf("page: %d %s", code, body[:min(len(body), 400)])
	}
	if !strings.Contains(body, `data-slug="setup"`) || !strings.Contains(body, `data-slug="backups"`) {
		t.Error("the System menu lacks the setup wizard or Backups (app layout)")
	}
	if code, _ := get("/system/backups"); code != 403 {
		t.Errorf("without the token: %d", code)
	}
	if code, loc := post("/system/backups?t=tok", url.Values{"t": {"tok"}, "do": {"create"}, "with_files": {"1"}}); code != 303 || len(fr.created) != 1 || !fr.created[0] {
		t.Errorf("create: %d %s %v", code, loc, fr.created)
	}
	if code, _ := get("/system/backups/restore?t=tok&name=" + name); code != 200 {
		t.Errorf("restore page: %d", code)
	}
	if code, _ := get("/system/backups/restore?t=tok&name=../etc"); code != 404 {
		t.Errorf("restore page for a bad name: %d", code)
	}
	// the confirmation box is required
	if _, loc := post("/system/backups/restore?t=tok", url.Values{"t": {"tok"}, "name": {name}, "config": {"1"}}); len(fr.restored) != 0 || !strings.Contains(loc, "flash") {
		t.Errorf("restored without the confirmation: %v %s", fr.restored, loc)
	}
	post("/system/backups/restore?t=tok", url.Values{"t": {"tok"}, "name": {name}, "config": {"1"}, "confirm": {"1"}})
	if len(fr.restored) != 1 || fr.restored[0] != name+"+config" {
		t.Errorf("restore: %v", fr.restored)
	}
	// settings
	post("/system/backups?t=tok", url.Values{"t": {"tok"}, "do": {"settings"}, "daily": {"1"}, "dir": {filepath.Join(root, "elsewhere")}})
	if st := backup.LoadSettings(); !st.DailyOn() || st.BeforeMigrateOn() || st.Folder() != filepath.Join(root, "elsewhere") {
		t.Errorf("settings: %+v", st)
	}
	// outside the app there is no wizard to link
	paths.SetRoot("")
	if _, body := get("/system/usage?t=tok"); strings.Contains(body, `data-slug="setup"`) {
		t.Error("setup wizard linked outside the app")
	}
}
