package web

// Writing notes on the Notes page (and from News): the Markdown editor's routes, and voice notes transcribed on
// this computer with the app's own whisper (internal/asr; no online service).
//
//	GET  /notes/item?id=              one note for the editor: {item, audio}
//	POST /notes/save                  {id?, title?, text, slug? | new_title?, news_item_id?, audio?: [names]}
//	                                  -> {id, slug, label, item, url}. No id: a new note (kind note) in the dossier
//	                                  given, or in none (a loose note, migration 0018). With id: the note's title and
//	                                  text change (logged in its history, as /dossier/items/edit); "slug" moves it to
//	                                  another dossier ("" = none); "audio" replaces the recordings kept with it.
//	GET  /notes/asr                   whether speech to text is installed here: {ready, why, how}
//	POST /notes/transcribe?keep=1     the recorded audio as the body (audio/webm, audio/ogg, audio/mp4, audio/wav)
//	                                  -> {task}; keep=1 keeps the file (its name comes back as "audio" when done)
//	GET  /notes/transcribe?task=      {state: queued|running|done|failed, percent, text, audio, error}
//	GET  /notes/audio/<name>          a recording kept with a note
//
// The writes need the token and this site's own page (JSON, or the audio body with the same origin checks). The
// editor itself is webassets/noteeditor.html (window.noteEditor), shared with the News page.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"dixie/internal/asr"
	"dixie/internal/dossierchat"
	"dixie/internal/extract"
	"dixie/internal/paths"
	"dixie/webassets"
)

// noteEditorHTML is the shared editor (dialog, Markdown preview, recorder) for a page that has the token t.
func (s *Server) noteEditorHTML(_ string) string {
	return webassets.Get("noteeditor.html")
}

// ---------------------------------------------------------------- recordings kept with notes

const notesAudioMax = 40 << 20 // a recording's upload limit (about 40 minutes of Opus)

var notesAudioName = regexp.MustCompile(`^[0-9a-f]{24}\.(webm|ogg|m4a|wav|mp3)$`)

func (s *Server) notesAudioDir() string {
	ws := s.Profile.Workspace
	if ws == "" {
		ws = paths.Workspace()
	}
	return filepath.Join(ws, "notes_audio")
}

// notesAudioOf is the recordings a note keeps (meta.audio), only well-formed names.
func notesAudioOf(meta map[string]any) []string {
	var out []string
	if l, ok := meta["audio"].([]any); ok {
		for _, v := range l {
			if n, ok := v.(string); ok && notesAudioName.MatchString(n) {
				out = append(out, n)
			}
		}
	}
	return out
}

// notesDropAudio deletes the recordings of a removed note.
func (s *Server) notesDropAudio(ctx context.Context, it *dossierchat.Item) {
	if it == nil {
		return
	}
	for _, n := range notesAudioOf(it.Meta) {
		os.Remove(filepath.Join(s.notesAudioDir(), n))
	}
}

// notesSweepAudio deletes recordings older than a day that no note keeps (recorded, then the note was not saved).
func (s *Server) notesSweepAudio(ctx context.Context) {
	dir := s.notesAudioDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < 24*time.Hour || !notesAudioName.MatchString(e.Name()) {
			continue
		}
		var n int
		if s.Pool.QueryRow(ctx, "SELECT count(*) FROM dossier_items WHERE meta->'audio' ? $1", e.Name()).Scan(&n) == nil && n == 0 {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (s *Server) notesAudio(w http.ResponseWriter, r *http.Request, name string) {
	if !notesAudioName.MatchString(name) {
		stNotFound(w)
		return
	}
	p := filepath.Join(s.notesAudioDir(), name)
	if _, err := os.Stat(p); err != nil {
		stNotFound(w)
		return
	}
	w.Header().Set("Content-Type", notesAudioType(filepath.Ext(name)))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeFile(w, r, p)
}

func notesAudioType(ext string) string {
	return map[string]string{".webm": "audio/webm", ".ogg": "audio/ogg", ".m4a": "audio/mp4", ".wav": "audio/wav",
		".mp3": "audio/mpeg"}[ext]
}

// notesAudioExt is the file extension for an upload's Content-Type ("" = not audio the app takes).
func notesAudioExt(ctype string) string {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(ctype, ";", 2)[0]))
	switch ct {
	case "audio/webm", "video/webm":
		return ".webm"
	case "audio/ogg", "application/ogg":
		return ".ogg"
	case "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac", "video/mp4":
		return ".m4a"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	}
	return ""
}

// ---------------------------------------------------------------- speech to text

// notesASRReady says whether speech to text can run here, and if not why and how to get it. Tests replace it.
var notesASRReady = func() (bool, string) {
	if _, err := extract.FFmpeg(); err != nil {
		return false, "ffmpeg was not found (it decodes the recording)"
	}
	if err := asr.New(asr.Options{}).Check(); err != nil {
		return false, err.Error()
	}
	return true, ""
}

// notesTranscribe turns a recording into text with whisper on this computer. Tests replace it with a fake.
var notesTranscribe = func(ctx context.Context, path string, progress func(int)) (string, error) {
	segs, err := asr.New(asr.Options{Progress: progress}).Transcribe(ctx, path)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, sg := range segs {
		t := strings.TrimSpace(sg.Text)
		if t != "" && !asr.Junk[strings.ToLower(t)] {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " "), nil
}

// notesASRHow is how to install speech to text, in the page's words.
const notesASRHow = "Speech to text runs on this computer with whisper. The installed app includes it; the model file " +
	"(whisper small, about 490 MB) is fetched once from System → Models → “Fetch missing models”. " +
	"In a developer setup, scripts/build_whisper.sh builds whisper-cli and fetches the models."

type noteTask struct {
	State   string // queued, running, done, failed
	Percent int
	Text    string
	Audio   string // the kept file's name
	Err     string
	At      time.Time
}

var (
	noteTasksMu sync.Mutex
	noteTasks   = map[string]*noteTask{}
	noteASRSlot = make(chan struct{}, 1) // one transcription at a time: whisper uses every core
)

func noteTaskSet(id string, f func(t *noteTask)) {
	noteTasksMu.Lock()
	defer noteTasksMu.Unlock()
	if t := noteTasks[id]; t != nil {
		f(t)
	}
}

func notesRandName() string {
	b := make([]byte, 12)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) notesASRStatus(w http.ResponseWriter, r *http.Request) {
	ok, why := notesASRReady()
	out := grObj{{"ready", ok}}
	if !ok {
		out = append(out, grKV{"why", why}, grKV{"how", notesASRHow})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

func (s *Server) notesTranscribeStart(w http.ResponseWriter, r *http.Request) {
	if !s.Authorized(r) || !nwSameOrigin(r) {
		nwBad(w, r, http.StatusForbidden, "needs the token and this site's own page")
		return
	}
	ext := notesAudioExt(r.Header.Get("Content-Type"))
	if ext == "" {
		nwBad(w, r, http.StatusUnsupportedMediaType, "send the recording as audio (webm, ogg, mp4, wav or mp3)")
		return
	}
	if ok, why := notesASRReady(); !ok {
		nwWriteJSON(w, r, http.StatusServiceUnavailable, grObj{{"error", "Speech to text is not installed: " + why}, {"how", notesASRHow}})
		return
	}
	keep := anJtruthy(pyLastQ(r, "keep", "")) && pyLastQ(r, "keep", "") != "0"
	dir := s.notesAudioDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		anServerErr(w, err)
		return
	}
	name := notesRandName() + ext
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		anServerErr(w, err)
		return
	}
	n, err := io.Copy(f, io.LimitReader(r.Body, notesAudioMax+1))
	f.Close()
	if err != nil || n == 0 || n > notesAudioMax {
		os.Remove(path)
		msg := "the recording did not arrive"
		if n > notesAudioMax {
			msg = "the recording is too long (40 MB at most): record it in parts"
		}
		nwBad(w, r, http.StatusBadRequest, msg)
		return
	}
	id := notesRandName()
	noteTasksMu.Lock()
	for k, t := range noteTasks { // forget finished tasks after an hour
		if time.Since(t.At) > time.Hour {
			delete(noteTasks, k)
		}
	}
	noteTasks[id] = &noteTask{State: "queued", At: time.Now()}
	noteTasksMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		noteASRSlot <- struct{}{}
		defer func() { <-noteASRSlot }()
		noteTaskSet(id, func(t *noteTask) { t.State = "running" })
		text, err := notesTranscribe(ctx, path, func(p int) { noteTaskSet(id, func(t *noteTask) { t.Percent = max(t.Percent, min(p, 100)) }) })
		if !keep || err != nil {
			os.Remove(path)
		}
		noteTaskSet(id, func(t *noteTask) {
			t.At = time.Now()
			if err != nil {
				t.State, t.Err = "failed", dcErrText(err)
				return
			}
			t.State, t.Percent, t.Text = "done", 100, text
			if keep {
				t.Audio = name
			}
		})
		if s.Pool != nil {
			s.notesSweepAudio(ctx)
		}
	}()
	nwWriteJSON(w, r, http.StatusOK, grObj{{"task", id}})
}

func (s *Server) notesTranscribeState(w http.ResponseWriter, r *http.Request) {
	id := pyLastQ(r, "task", "")
	noteTasksMu.Lock()
	t := noteTasks[id]
	var c noteTask
	if t != nil {
		c = *t
	}
	noteTasksMu.Unlock()
	if t == nil {
		nwBad(w, r, http.StatusNotFound, "no such transcription (the app may have restarted): record again")
		return
	}
	out := grObj{{"state", c.State}, {"percent", int64(c.Percent)}}
	switch c.State {
	case "done":
		out = append(out, grKV{"text", c.Text})
		if c.Audio != "" {
			out = append(out, grKV{"audio", c.Audio})
		}
	case "failed":
		out = append(out, grKV{"error", c.Err})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// ---------------------------------------------------------------- the editor's reads and writes

func (s *Server) notesItemGet(w http.ResponseWriter, r *http.Request) {
	var id int64
	if _, err := fmt.Sscan(pyLastQ(r, "id", ""), &id); err != nil || id <= 0 {
		nwBad(w, r, http.StatusBadRequest, "say which note (id)")
		return
	}
	it, err := dossierchat.GetItem(r.Context(), s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if it == nil {
		nwBad(w, r, http.StatusNotFound, "no such note")
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"item", diItemObj(it)}, {"audio", notesAudioList(notesAudioOf(it.Meta))},
		{"label", s.notesLabels()[it.Slug]}})
}

func notesAudioList(l []string) []any {
	out := []any{}
	for _, a := range l {
		out = append(out, a)
	}
	return out
}

// notesAudioIn is the "audio" list of a save: names of recordings that exist.
func (s *Server) notesAudioIn(v any) []any {
	out := []any{}
	for _, n := range diStrs(v) {
		if notesAudioName.MatchString(n) {
			if _, err := os.Stat(filepath.Join(s.notesAudioDir(), n)); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

func (s *Server) notesSave(w http.ResponseWriter, r *http.Request) {
	data := s.jsonPostAnyType(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, dsGuardMsg)
		return
	}
	ctx := r.Context()
	slug, newTitle := dcStr(data, "slug"), strings.TrimSpace(dcStr(data, "new_title"))
	if slug != "" {
		if _, ok := dossierchat.ReadDossier(s.Profile.Workspace, slug); !ok {
			nwBad(w, r, http.StatusBadRequest, "no such dossier")
			return
		}
	}
	id, hasID := dcInt(data, "id")
	var it *dossierchat.Item
	var refresh []string
	if !hasID || id <= 0 { // a new note
		in := dossierchat.ItemInput{Kind: "note", Title: dcStr(data, "title"), Text: dcStr(data, "text"), Tags: diStrs(data.Get("tags"))}
		if n, ok := dcInt(data, "news_item_id"); ok && n > 0 {
			in.NewsItemID = n
		}
		var err error
		if it, err = dossierchat.Prepare(ctx, s.Pool, in); err != nil {
			diInputErr(w, r, err)
			return
		}
		if a := s.notesAudioIn(data.Get("audio")); len(a) > 0 {
			it.Meta["audio"] = a
		}
		if slug == "" && newTitle == "" {
			if err := dossierchat.AddLoose(ctx, s.Pool, it, "you"); err != nil {
				diInputErr(w, r, err)
				return
			}
		} else {
			// AddItem rewrites the dossier's files
			if _, err := dossierchat.AddItem(ctx, s.dcEnv(), dossierchat.Target{Slug: slug, NewTitle: newTitle}, it, "you"); err != nil {
				diInputErr(w, r, err)
				return
			}
		}
	} else { // an edit: title and text (history kept), the dossier, the recordings
		old, err := dossierchat.GetItem(ctx, s.Pool, id)
		if err != nil {
			anServerErr(w, err)
			return
		}
		if old == nil {
			nwBad(w, r, http.StatusNotFound, "no such note")
			return
		}
		if old.Kind != "note" {
			nwBad(w, r, http.StatusBadRequest, "only notes are edited here; open the dossier to change this item")
			return
		}
		tx, err := s.Pool.Begin(ctx)
		if err != nil {
			anServerErr(w, err)
			return
		}
		defer tx.Rollback(ctx)
		e := dossierchat.ItemEdit{}
		if data.Has("title") {
			v := dcStr(data, "title")
			e.Title = &v
		}
		if data.Has("text") {
			v := dcStr(data, "text")
			e.Body = &v
		}
		if e.Title != nil || e.Body != nil {
			if _, err := dossierchat.EditItem(ctx, tx, id, e, "you"); err != nil {
				diInputErr(w, r, err)
				return
			}
		}
		to := old.Slug
		if newTitle != "" {
			if to, err = dossierchat.CreateChatOnly(s.Profile.Workspace, newTitle); err != nil {
				diInputErr(w, r, err)
				return
			}
		} else if data.Has("slug") {
			to = slug
		}
		if to != old.Slug {
			if _, err := dossierchat.MoveItem(ctx, tx, id, to, "you"); err != nil {
				anServerErr(w, err)
				return
			}
		}
		var dropped []string
		if data.Has("audio") {
			keep := s.notesAudioIn(data.Get("audio"))
			kept := map[string]bool{}
			for _, a := range keep {
				kept[a.(string)] = true
			}
			for _, a := range notesAudioOf(old.Meta) {
				if !kept[a] {
					dropped = append(dropped, a)
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE dossier_items SET meta = jsonb_set(meta, '{audio}', $2::jsonb) WHERE id=$1`,
				id, pyDumpsC(keep, false)); err != nil {
				anServerErr(w, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			anServerErr(w, err)
			return
		}
		for _, a := range dropped {
			os.Remove(filepath.Join(s.notesAudioDir(), a))
		}
		for _, sl := range []string{old.Slug, to} {
			if sl != "" && (len(refresh) == 0 || refresh[0] != sl) {
				refresh = append(refresh, sl)
			}
		}
		if it, err = dossierchat.GetItem(ctx, s.Pool, id); err != nil || it == nil {
			anServerErr(w, errors.Join(err, errors.New("the note went missing")))
			return
		}
	}
	fresh, err := dossierchat.GetItem(ctx, s.Pool, it.ID)
	if err != nil || fresh == nil {
		anServerErr(w, errors.Join(err, errors.New("the note went missing")))
		return
	}
	out := grObj{{"ok", true}, {"id", fresh.ID}, {"slug", fresh.Slug}, {"label", s.notesLabels()[fresh.Slug]}, {"item", diItemObj(fresh)}}
	if fresh.Slug == "" {
		out = append(out, grKV{"url", fmt.Sprintf("/notes#note-%d", fresh.ID)})
	} else {
		out = append(out, grKV{"url", fmt.Sprintf("/dossier/view/%s#item-%d", fresh.Slug, fresh.ID)})
	}
	var warn []string
	for _, sl := range refresh {
		if err := dossierchat.DoRefresh(ctx, s.dcEnv(), sl); err != nil {
			warn = append(warn, dcErrText(err))
		}
	}
	if len(warn) > 0 {
		out = append(out, grKV{"warning", "saved, but the dossier's files or library copy were not updated: " + strings.Join(warn, "; ")})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// ---------------------------------------------------------------- News: notes on an item, chat about it

// newsNotes is what Notes holds about a news item: the notes written about it and where it was saved.
func (s *Server) newsNotes(ctx context.Context, id int64) []any {
	out := []any{}
	rows, err := s.Pool.Query(ctx, `SELECT id, kind, coalesce(dossier_slug, ''), title, body, added_at, updated_at FROM dossier_items
		WHERE news_item_id=$1 ORDER BY added_at, id`, id)
	if err != nil {
		return out
	}
	defer rows.Close()
	labels := s.notesLabels()
	for rows.Next() {
		var nid int64
		var kind, slug, title, body string
		var at time.Time
		var upd *time.Time
		if rows.Scan(&nid, &kind, &slug, &title, &body, &at, &upd) != nil {
			continue
		}
		href := fmt.Sprintf("/notes#note-%d", nid)
		if slug != "" {
			href = fmt.Sprintf("/dossier/view/%s#item-%d", slug, nid)
		}
		o := grObj{{"id", nid}, {"kind", kind}, {"slug", slug}, {"label", labels[slug]}, {"title", title},
			{"added_at", at.UTC().Format(time.RFC3339)}, {"updated_at", diTime(upd)}, {"href", href}}
		if kind == "note" {
			o = append(o, grKV{"body", body})
		}
		out = append(out, o)
	}
	return out
}

// newsNoteCounts is, for the listed items, the number of notes about each and whether it was saved to Notes or a
// dossier.
func (s *Server) newsNoteCounts(ctx context.Context, ids []int64) map[int64][2]int64 {
	out := map[int64][2]int64{}
	if len(ids) == 0 {
		return out
	}
	rows, err := s.Pool.Query(ctx, `SELECT news_item_id, count(*) FILTER (WHERE kind = 'note'), count(*) FILTER (WHERE kind = 'news')
		FROM dossier_items WHERE news_item_id = ANY($1) GROUP BY 1`, ids)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int32
		var n, k int64
		if rows.Scan(&id, &n, &k) == nil {
			out[int64(id)] = [2]int64{n, k}
		}
	}
	return out
}

// newsChatAsk is the first message of "Chat about this": the item as context and a suggested question. The chat
// page takes at most 2000 characters (chat.html), so the text is cut to fit.
const newsChatQuestion = "What does this report say happened, how reliable is the source, and does it match anything already in the library?"

func newsChatAsk(title, source, date, link, summary string, doc int64, docTitle string) string {
	var head []string
	head = append(head, "About this news item:", "Title: "+strings.Join(strings.Fields(title), " "))
	if src := strings.Trim(strings.Join([]string{source, date}, " · "), " ·"); src != "" {
		head = append(head, "Source: "+src)
	}
	if link != "" {
		head = append(head, "Link: "+link)
	}
	if doc > 0 {
		head = append(head, fmt.Sprintf("Library copy: @[doc %d: %s]", doc, strings.NewReplacer("]", ")", "\n", " ").Replace(cutRunes(docTitle, 80))))
	}
	h := strings.Join(head, "\n")
	tail := "\n\n" + newsChatQuestion
	if room := 1990 - len([]rune(h)) - len([]rune(tail)) - 12; room > 80 && strings.TrimSpace(summary) != "" {
		sum := strings.Join(strings.Fields(summary), " ")
		if len([]rune(sum)) > room {
			sum = string([]rune(sum)[:room-1]) + "…"
		}
		h += "\nSummary: " + sum
	}
	return cutRunes(h+tail, 2000)
}

// newsChat (GET /news/item/<id>/chat) opens a new chat with the item as context and the suggested question,
// ready to send or change.
func (s *Server) newsChat(w http.ResponseWriter, r *http.Request, id int64) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	ctx := r.Context()
	var title, link, summary, content, feed string
	var resolved *string
	var pub *time.Time
	var doc *int32
	err := s.Pool.QueryRow(ctx, `SELECT i.title, coalesce(i.link, ''), i.resolved_link, i.published, coalesce(i.summary, ''),
		coalesce(i.content, ''), coalesce(nullif(f.title, ''), f.site, ''), i.document_id FROM rss_items i JOIN rss_feeds f ON f.id = i.feed_id
		WHERE i.id=$1`, id).Scan(&title, &link, &resolved, &pub, &summary, &content, &feed, &doc)
	if err != nil {
		stNotFound(w)
		return
	}
	if resolved != nil && *resolved != "" {
		link = *resolved
	}
	date := ""
	if pub != nil {
		date = pub.UTC().Format("2 Jan 2006")
	}
	text := dossierchat.PlainText(content)
	if len([]rune(text)) < len([]rune(dossierchat.PlainText(summary))) {
		text = dossierchat.PlainText(summary)
	}
	var docID int64
	docTitle := ""
	if doc != nil {
		docID = int64(*doc)
		s.Pool.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", docID).Scan(&docTitle)
	}
	ask := newsChatAsk(title, feed, date, link, text, docID, docTitle)
	http.Redirect(w, r, Q(pyLastQ(r, "t", ""), "/chat", "c", "new", "ask", ask), http.StatusSeeOther)
}
