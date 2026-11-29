package webtools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceToolsParity(t *testing.T) {
	d := newDB(t)
	calls := []tcall{
		{Name: "write_file", Args: `{"path":"notes/a.txt","content":"héllo\nworld"}`, Approved: true},
		{Name: "write_file", Args: `{"path":"notes/b.txt","content":"x"}`, Approved: false},
		{Name: "write_file", Args: `{"path":"../escape.txt","content":"x"}`, Approved: true},
		{Name: "write_file", Args: `{"path":"/etc/passwd","content":"x"}`, Approved: true},
		{Name: "write_file", Args: `{"path":".env","content":"KEY=1"}`, Approved: true},
		{Name: "write_file", Args: `{"path":"keys/server.pem","content":"x"}`, Approved: true},
		{Name: "write_file", Args: `{"path":".ssh/config","content":"x"}`, Approved: true},
		{Name: "write_file", Args: `{"path":"my_secret_notes.txt","content":"x"}`, Approved: true},
		{Name: "write_file", Args: `{"path":"x.txt"}`, Approved: true},
		{Name: "run_shell", Args: `{"command":"printf 'out\\n'; printf 'err\\n' >&2; pwd; exit 3"}`, Approved: true},
		{Name: "run_shell", Args: `{"command":"cat notes/a.txt"}`, Approved: true},
		{Name: "run_shell", Args: `{"command":"rm -rf /"}`, Approved: false},
		{Name: "run_shell", Args: `{"command":"sleep 5","timeout":1}`, Approved: true},
		{Name: "run_shell", Args: `{"command":"printf '\\377\\376ok\\342\\202'","timeout":"5"}`, Approved: true},
		{Name: "run_shell", Args: `{"command":"echo x","timeout":"soon"}`, Approved: true},
		{Name: "run_shell", Args: `{"command":"kill -9 $$"}`, Approved: true},
		{Name: "system_info", Args: `{"section":"nonsense"}`},
		{Name: "run_python", Args: `{"code":"import sys; print(2+2); print('e', file=sys.stderr); sys.exit(1)"}`, Approved: true},
		{Name: "run_python", Args: `{"code":"import time; time.sleep(5)","timeout":1}`, Approved: true},
		{Name: "run_python", Args: `{"code":"print(1)"}`, Approved: false},
	}
	py := pyRun(t, d, calls, nil)
	os.RemoveAll(filepath.Join(d.WS, "notes"))
	gol := goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
	if b, _ := os.ReadFile(filepath.Join(d.WS, "notes", "a.txt")); string(b) != "héllo\nworld" {
		t.Fatalf("written %q", b)
	}
	if _, err := os.Stat(filepath.Join(d.WS, "notes", "b.txt")); err == nil {
		t.Fatal("denied write_file wrote")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(d.WS), "escape.txt")); err == nil {
		t.Fatal("wrote outside the workspace")
	}
}

func TestSystemInfoSections(t *testing.T) {
	d := &tdb{WS: t.TempDir()}
	out := goRun(t, d.env(), 0, []tcall{{Name: "system_info", Args: `{}`}, {Name: "system_info", Args: `{"section":"memory"}`}})
	if !out[0].OK || !strings.HasPrefix(out[0].Output, "## overview\n$ hostname\n") || !strings.Contains(out[0].Output, "\n$ uname -srm\n") {
		t.Fatalf("%q", out[0].Output)
	}
	if !strings.HasPrefix(out[1].Output, "## memory\n$ free -h\n") {
		t.Fatalf("%q", out[1].Output)
	}
}

func TestPyDecodeUTF8(t *testing.T) {
	for in, want := range map[string]string{"ok": "ok", "\xff\xfeok": "��ok", "a\xe2\x82": "a�", "\xe2\x82a": "�a",
		"\xf0\x9f\x98": "�", "\xed\xa0\x80": "���", "\xc0\xaf": "��"} {
		if got := PyDecodeUTF8([]byte(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
