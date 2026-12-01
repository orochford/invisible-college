package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNotesSaveAndEdit: a loose note from the Notes page, edited, moved into a dossier and out, with its history.
func TestNotesSaveAndEdit(t *testing.T) {
	f := newNotesFix(t)
	// the guard: JSON from this site's own page
	if code, _ := f.req("POST", "/notes/save", map[string]any{"text": "x"}, map[string]string{"Origin": "http://evil.example"}); code != 403 {
		t.Errorf("cross-site save: %d", code)
	}
	if code, b := f.req("POST", "/notes/save", map[string]any{"text": "  "}, nil); code != 400 || !strings.Contains(b, "write the note") {
		t.Errorf("empty note: %d %s", code, b)
	}
	r := f.ok("POST", "/notes/save", map[string]any{"title": "Plan", "text": "## Next\n\n- call **the archive** #archive\n- read [the file](https://example.org/f)"})
	id := int64(r["id"].(float64))
	it := r["item"].(map[string]any)
	if r["slug"] != "" || it["kind"] != "note" || it["title"] != "Plan" || fmt.Sprint(it["tags"]) != "[archive]" || r["url"] != fmt.Sprintf("/notes#note-%d", id) {
		t.Fatalf("loose note: %v", r)
	}
	_, page := f.req("GET", "/notes", nil, nil)
	ntHas(t, "notes page", page, `id="nt-new"`, "New note", fmt.Sprintf(`id="note-%d" data-id="%d"`, id, id), "Your note",
		`data-act="edit"`, `class="body md raw" data-md>## Next`, `id="dxne"`, "window.noteEditor")
	_, byKind := f.req("GET", "/notes?kind=note", nil, nil)
	ntHas(t, "kind note", byKind, "Plan")
	// the editor reads it back
	g := f.ok("GET", fmt.Sprintf("/notes/item?id=%d", id), nil)
	if g["item"].(map[string]any)["body"] != "## Next\n\n- call **the archive** #archive\n- read [the file](https://example.org/f)" {
		t.Errorf("item: %v", g)
	}
	// edit the text and put it in a dossier: the dossier's files get it
	e := f.ok("POST", "/notes/save", map[string]any{"id": id, "title": "Plan", "text": "Call the county archive #archive #socorro", "slug": "socorro-1964"})
	if e["slug"] != "socorro-1964" || e["url"] != fmt.Sprintf("/dossier/view/socorro-1964#item-%d", id) || e["warning"] != nil {
		t.Fatalf("edit + move: %v", e)
	}
	if tags := fmt.Sprint(e["item"].(map[string]any)["tags"]); tags != "[archive socorro]" {
		t.Errorf("tags after edit: %s", tags)
	}
	if md := f.file("socorro-1964.md"); !strings.Contains(md, "Call the county archive") {
		t.Errorf("dossier file lacks the moved note")
	}
	// out of the dossier again (slug ""): the dossier's files drop it
	f.ok("POST", "/notes/save", map[string]any{"id": id, "slug": ""})
	if md := f.file("socorro-1964.md"); strings.Contains(md, "Call the county archive") {
		t.Errorf("dossier file still has the note")
	}
	h := f.ok("GET", fmt.Sprintf("/dossier/items/history?id=%d", id), nil)["history"].([]any)
	var acts []string
	for _, x := range h {
		acts = append(acts, x.(map[string]any)["action"].(string))
	}
	if strings.Join(acts, ",") != "created,updated,updated,updated" {
		t.Errorf("history: %v", acts)
	}
	// a new note straight into a dossier
	d := f.ok("POST", "/notes/save", map[string]any{"text": "Witness list", "slug": "socorro-1964"})
	if d["slug"] != "socorro-1964" || !strings.Contains(f.file("socorro-1964.md"), "Witness list") {
		t.Errorf("new note in a dossier: %v", d)
	}
	if code, _ := f.req("POST", "/notes/save", map[string]any{"text": "x", "slug": "nope"}, nil); code != 400 {
		t.Errorf("unknown dossier: %d", code)
	}
	// only notes are edited here
	n := f.ok("POST", "/dossier/items/add", map[string]any{"kind": "news", "news_item_id": 7, "loose": true})
	if code, _ := f.req("POST", "/notes/save", map[string]any{"id": n["id"], "text": "y"}, nil); code != 400 {
		t.Errorf("editing a news item as a note: %d", code)
	}
	// delete the loose note (the dossier route takes loose items too)
	f.ok("POST", "/dossier/items/remove", map[string]any{"id": id})
	if code, _ := f.req("GET", fmt.Sprintf("/notes/item?id=%d", id), nil, nil); code != 404 {
		t.Errorf("removed note: %d", code)
	}
	if code, _ := f.req("POST", "/dossier/items/remove", map[string]any{"id": id}, nil); code != 404 {
		t.Errorf("removing twice: %d", code)
	}
}

// fakeASR replaces speech to text for a test.
func fakeASR(t *testing.T, ready bool, text string, err error) {
	oldR, oldT := notesASRReady, notesTranscribe
	t.Cleanup(func() { notesASRReady, notesTranscribe = oldR, oldT })
	notesASRReady = func() (bool, string) {
		if !ready {
			return false, "missing whisper-cli"
		}
		return true, ""
	}
	notesTranscribe = func(ctx context.Context, path string, progress func(int)) (string, error) {
		if b, e := os.ReadFile(path); e != nil || string(b) != "FAKE-OPUS" {
			return "", fmt.Errorf("the recording did not reach the transcriber: %v %q", e, b)
		}
		progress(50)
		return text, err
	}
}

func (f *dcFix) upload(path, ctype, body string, sameOrigin bool) (int, map[string]any) {
	f.t.Helper()
	req, _ := http.NewRequest("POST", f.ts.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", ctype)
	if sameOrigin {
		req.Header.Set("Origin", f.ts.URL)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	json.Unmarshal(b, &m)
	return resp.StatusCode, m
}

func (f *dcFix) waitTask(task string) map[string]any {
	f.t.Helper()
	for i := 0; i < 200; i++ {
		m := f.ok("GET", "/notes/transcribe?task="+url.QueryEscape(task), nil)
		if m["state"] == "done" || m["state"] == "failed" {
			return m
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.t.Fatal("the transcription never finished")
	return nil
}

// TestNotesTranscribe: the recorder's upload, transcribed by a fake ASR, the recording kept and attached to a note.
func TestNotesTranscribe(t *testing.T) {
	f := newNotesFix(t)
	fakeASR(t, false, "", nil)
	if s := f.ok("GET", "/notes/asr", nil); s["ready"] != false || !strings.Contains(s["how"].(string), "Fetch missing models") {
		t.Errorf("not installed: %v", s)
	}
	if code, m := f.upload("/notes/transcribe?t=tok", "audio/webm", "FAKE-OPUS", true); code != 503 ||
		!strings.Contains(m["error"].(string), "Speech to text is not installed") || m["how"] == nil {
		t.Errorf("not installed upload: %d %v", code, m)
	}
	fakeASR(t, true, "Three lights over the ridge #ridge", nil)
	if s := f.ok("GET", "/notes/asr", nil); s["ready"] != true {
		t.Errorf("ready: %v", s)
	}
	if code, _ := f.upload("/notes/transcribe?t=tok", "audio/webm", "FAKE-OPUS", false); code != 403 {
		t.Errorf("without origin: %d", code)
	}
	if code, _ := f.upload("/notes/transcribe", "audio/webm", "FAKE-OPUS", true); code != 403 {
		t.Errorf("without token: %d", code)
	}
	if code, _ := f.upload("/notes/transcribe?t=tok", "text/plain", "FAKE-OPUS", true); code != 415 {
		t.Errorf("not audio: %d", code)
	}
	if code, _ := f.upload("/notes/transcribe?t=tok", "audio/webm", "", true); code != 400 {
		t.Errorf("empty: %d", code)
	}
	// not kept: the text, no file left behind
	code, m := f.upload("/notes/transcribe?t=tok", "audio/webm;codecs=opus", "FAKE-OPUS", true)
	if code != 200 || m["task"] == nil {
		t.Fatalf("upload: %d %v", code, m)
	}
	done := f.waitTask(m["task"].(string))
	if done["state"] != "done" || done["text"] != "Three lights over the ridge #ridge" || done["audio"] != nil || done["percent"] != 100.0 {
		t.Fatalf("done: %v", done)
	}
	if ents, _ := os.ReadDir(filepath.Join(f.ws, "notes_audio")); len(ents) != 0 {
		t.Errorf("recording left behind: %v", ents)
	}
	// kept: the file stays and can be attached to a note
	_, m = f.upload("/notes/transcribe?t=tok&keep=1", "audio/ogg", "FAKE-OPUS", true)
	done = f.waitTask(m["task"].(string))
	name, _ := done["audio"].(string)
	if !strings.HasSuffix(name, ".ogg") {
		t.Fatalf("kept: %v", done)
	}
	code, body := f.req("GET", "/notes/audio/"+name, nil, nil)
	if code != 200 || body != "FAKE-OPUS" {
		t.Errorf("audio: %d %q", code, body)
	}
	if code, _ := f.req("GET", "/notes/audio/..%2Fsecret.ogg", nil, nil); code != 404 {
		t.Errorf("bad name: %d", code)
	}
	r := f.ok("POST", "/notes/save", map[string]any{"text": done["text"], "audio": []string{name, "0123456789abcdef01234567.webm"}})
	id := int64(r["id"].(float64))
	g := f.ok("GET", fmt.Sprintf("/notes/item?id=%d", id), nil)
	if fmt.Sprint(g["audio"]) != "["+name+"]" {
		t.Errorf("note audio (unknown files dropped): %v", g["audio"])
	}
	_, page := f.req("GET", "/notes", nil, nil)
	ntHas(t, "notes page", page, `<audio controls preload="none" src="/notes/audio/`+name+`?t=tok">`, "Three lights over the ridge")
	// removing the recording from the note deletes the file
	f.ok("POST", "/notes/save", map[string]any{"id": id, "audio": []string{}})
	if _, err := os.Stat(filepath.Join(f.ws, "notes_audio", name)); err == nil {
		t.Error("the dropped recording is still there")
	}
	// a failed transcription says why
	fakeASR(t, true, "", errors.New("whisper-cli: exit status 1"))
	_, m = f.upload("/notes/transcribe?t=tok", "audio/webm", "FAKE-OPUS", true)
	if done = f.waitTask(m["task"].(string)); done["state"] != "failed" || !strings.Contains(done["error"].(string), "exit status 1") {
		t.Errorf("failed: %v", done)
	}
	if code, _ := f.req("GET", "/notes/transcribe?task=nope", nil, nil); code != 404 {
		t.Errorf("unknown task: %d", code)
	}
}

// TestNewsNotesAndChat: News "Add note" (linked to the item, shown on it), "Add to notes" (no dossier) and "Chat
// about this".
func TestNewsNotesAndChat(t *testing.T) {
	f := newNotesFix(t)
	r := f.ok("POST", "/notes/save", map[string]any{"text": "Same ridge as **1964**?", "news_item_id": 7})
	it := r["item"].(map[string]any)
	if it["news_item_id"] != 7.0 || it["title"] != "About: Lights over Socorro again" || r["slug"] != "" {
		t.Fatalf("news note: %v", r)
	}
	if code, _ := f.req("POST", "/notes/save", map[string]any{"text": "x", "news_item_id": 999}, nil); code != 400 {
		t.Errorf("unknown news item: %d", code)
	}
	// "Add to notes": the item itself, kept in Notes only
	k := f.ok("POST", "/dossier/items/add", map[string]any{"kind": "news", "news_item_id": 7, "loose": true})
	if k["slug"] != "" || k["loose"] != true || k["label"] != "Notes" || k["item"].(map[string]any)["title"] != "Lights over Socorro again" {
		t.Fatalf("add to notes: %v", k)
	}
	if code, _ := f.req("POST", "/dossier/items/add", map[string]any{"kind": "news", "news_item_id": 7}, nil); code != 400 {
		t.Errorf("no dossier and not loose: %d", code)
	}
	// shown on the item, counted on the card
	d := f.ok("GET", "/news/item/7", nil)
	notes := d["notes"].([]any)
	if len(notes) != 2 || notes[0].(map[string]any)["kind"] != "note" || notes[0].(map[string]any)["body"] != "Same ridge as **1964**?" ||
		notes[1].(map[string]any)["kind"] != "news" || notes[1].(map[string]any)["href"] != fmt.Sprintf("/notes#note-%v", k["id"]) {
		t.Fatalf("item notes: %v", notes)
	}
	l := f.ok("GET", "/news/items?view=all", nil)
	card := l["items"].([]any)[0].(map[string]any)
	if card["id"] != 7.0 || card["notes"] != 1.0 || card["kept"] != 1.0 {
		t.Errorf("card: %v", card)
	}
	_, page := f.req("GET", "/notes", nil, nil)
	ntHas(t, "notes page", page, "News item saved to Notes", "Read the article", `href="https://news.example/socorro"`,
		`href="/news?item=7&amp;t=tok"`, `src="/news/tile/7?t=tok"`, "About: Lights over Socorro again")
	_, news := f.req("GET", "/news", nil, nil)
	ntHas(t, "news page", news, `data-act="note"`, "Add to notes", "Chat about this", `id="dxne"`, "loose: true", `P.get("item")`)
	// "Chat about this": a new chat with the item and a suggested question
	req, _ := http.NewRequest("GET", f.ts.URL+"/news/item/7/chat?t=tok", nil)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != 303 || loc.Path != "/chat" || loc.Query().Get("t") != "tok" || loc.Query().Get("c") != "new" {
		t.Fatalf("chat: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	ask := loc.Query().Get("ask")
	for _, w := range []string{"About this news item:", "Title: Lights over Socorro again", "Source: UFO Desk · 20 Nov 2026",
		"Link: https://news.example/socorro", "Summary: Residents saw three lights on Friday.", newsChatQuestion} {
		if !strings.Contains(ask, w) {
			t.Errorf("ask lacks %q: %s", w, ask)
		}
	}
	// with a library copy, the chat gets it as an @-mention
	f.pool.Exec(context.Background(), "UPDATE rss_items SET document_id=1, summary=$1 WHERE id=7", strings.Repeat("long text ", 500))
	req, _ = http.NewRequest("GET", f.ts.URL+"/news/item/7/chat?t=tok", nil)
	resp, _ = (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	resp.Body.Close()
	loc, _ = url.Parse(resp.Header.Get("Location"))
	ask = loc.Query().Get("ask")
	if !strings.Contains(ask, "Library copy: @[doc 1: The Socorro Landing]") || len([]rune(ask)) > 2000 || !strings.HasSuffix(ask, newsChatQuestion) {
		t.Errorf("ask with a library copy (%d chars): %s", len([]rune(ask)), ask)
	}
	if code, _ := f.req("GET", "/news/item/999/chat", nil, nil); code != 404 {
		t.Errorf("unknown item: %d", code)
	}
	if code, _ := f.req("POST", "/news/item/7/chat", map[string]any{}, nil); code != 405 {
		t.Errorf("POST chat: %d", code)
	}
}
