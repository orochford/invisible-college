package setup

// The wizard's "Run models on this computer?" step and the downloaded starter collection.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"dixie/internal/gpuinfo"
	"dixie/internal/localdetect"
	"dixie/internal/localmodels"
	"dixie/internal/starter"
)

// machine is what the models step shows: the hardware, one recommended model, and what is already here.
type machine struct {
	GPU       string                  `json:"gpu"`
	RAMMB     int                     `json:"ram_mb"`
	Recommend map[string]any          `json:"recommend,omitempty"`
	Servers   []localdetect.Server    `json:"servers"`
	Files     []localmodels.Found     `json:"files"`
	Library   []localmodels.ChatModel `json:"library"`
	Default   string                  `json:"default"`
}

var (
	machMu  sync.Mutex
	machAt  time.Time
	machVal machine
)

// machine is cached for 15 s: the page polls the state while downloads run.
func (w *wizard) machine(ctx context.Context) machine {
	machMu.Lock()
	defer machMu.Unlock()
	if !machAt.IsZero() && time.Since(machAt) < 15*time.Second {
		m := machVal
		m.Library = localmodels.Library()
		if w.d.DefaultModel != nil {
			m.Default = w.d.DefaultModel()
		}
		return m
	}
	machVal, machAt = w.probeMachine(ctx), time.Now()
	return machVal
}

func (w *wizard) probeMachine(ctx context.Context) machine {
	gi := gpuinfo.Detect(ctx)
	ram := gpuinfo.RAMMB(ctx)
	free := 0
	if g, ok := gi.Best(); ok {
		free = g.FreeMB
	}
	m := machine{GPU: gi.Summary(), RAMMB: ram, Servers: localdetect.Detect(ctx, nil), Files: localmodels.FindInstalled(),
		Library: localmodels.Library()}
	if m.Servers == nil {
		m.Servers = []localdetect.Server{}
	}
	if m.Files == nil {
		m.Files = []localmodels.Found{}
	}
	if e, why := localmodels.Recommend(ram, free); e != nil {
		_, installed := localmodels.LibraryModel(e.ID)
		m.Recommend = map[string]any{"id": e.ID, "label": e.Label, "size": e.Size, "licence": e.Licence,
			"licence_url": e.LicenceURL, "note": e.Note, "why": why, "installed": installed, "repo": e.Repo}
	}
	if w.d.DefaultModel != nil {
		m.Default = w.d.DefaultModel()
	}
	return m
}

// chatModel downloads a catalog model and, when it is there, makes it the default chat model.
func (w *wizard) chatModel(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	e := localmodels.CatalogEntry(req.ID)
	if e == nil {
		http.Error(rw, "no such model", http.StatusNotFound)
		return
	}
	if free, err := localmodels.FreeBytes(localmodels.ModelDir()); err == nil && free < e.Size+(512<<20) {
		http.Error(rw, fmt.Sprintf("not enough disk space: %d MB needed", e.Size>>20), http.StatusInsufficientStorage)
		return
	}
	started := localmodels.Downloads.Start("chat:"+e.ID, e.Label, e.Size, func(ctx context.Context) error {
		m, err := localmodels.FetchChat(ctx, e)
		if err != nil {
			return err
		}
		note := m.Label + " is installed"
		switch {
		case w.d.AdoptModel != nil: // available: the Automatic roles take it where it is the best choice
			note, err = w.d.AdoptModel(ctx, m)
		case w.d.UseModel != nil:
			err = w.d.UseModel(ctx, "", m.Ref(), "", m.ToolMode())
		}
		if err != nil {
			return err
		}
		w.mu.Lock()
		w.chatNote = note
		w.mu.Unlock()
		machMu.Lock()
		machAt = time.Time{} // show it installed at once
		machMu.Unlock()
		return nil
	})
	Update(func(s *State) { s.Mark("chatmodel") })
	writeJSON(rw, map[string]any{"ok": true, "started": started, "job": "chat:" + e.ID})
}

// useModel makes a model found on this computer available to the roles: a GGUF file of LM Studio or Ollama is
// added to the library by reference, a running server's model is found as it is. The Automatic roles are picked
// again (AdoptModel); nothing is pinned. Without AdoptModel (older callers) it becomes the default chat model.
func (w *wizard) useModel(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Alias    string `json:"alias"`
		Model    string `json:"model"`
		APIBase  string `json:"api_base"`
		ToolMode string `json:"tool_mode"`
		Path     string `json:"path"`
		ID       string `json:"id"`
		Label    string `json:"label"`
		Source   string `json:"source"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(rw, "bad request", http.StatusBadRequest)
		return
	}
	if w.d.UseModel == nil && w.d.AdoptModel == nil {
		http.Error(rw, "not available", http.StatusNotImplemented)
		return
	}
	var err error
	note := ""
	switch {
	case req.Path != "":
		var m localmodels.ChatModel
		if m, err = localmodels.AddChatFile(req.Path, req.ID, req.Label, req.Source); err == nil {
			if w.d.AdoptModel != nil {
				note, err = w.d.AdoptModel(r.Context(), m)
			} else {
				err = w.d.UseModel(r.Context(), "", m.Ref(), "", m.ToolMode())
			}
		}
	case req.Alias != "" && req.Model != "" && strings.HasPrefix(req.APIBase, "http://127.0.0.1:") && w.d.AdoptModel != nil:
		// a running server's model is discovered as long as it runs: the roles are picked again
		if w.d.KeysChanged != nil {
			w.d.KeysChanged(r.Context())
		}
		note = req.Model + " is available to the roles while " + req.APIBase + " runs"
	case req.Alias != "" && req.Model != "" && strings.HasPrefix(req.APIBase, "http://127.0.0.1:"):
		mode := req.ToolMode
		if mode != "native" {
			mode = "json"
		}
		err = w.d.UseModel(r.Context(), req.Alias, req.Model, req.APIBase, mode)
	default:
		err = errors.New("nothing to use")
	}
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	Update(func(s *State) { s.Mark("chatmodel") })
	writeJSON(rw, map[string]any{"ok": true, "note": note})
}

// ── the starter collection ───────────────────────────────────────────────────────────────────────────────

var (
	ixMu  sync.Mutex
	ixAt  time.Time
	ixURL string
	ixVal starter.Index
	ixErr error
)

func starterIndex(ctx context.Context, feed string) (starter.Index, error) {
	ixMu.Lock()
	defer ixMu.Unlock()
	keep := 2 * time.Minute
	if ixErr != nil {
		keep = 10 * time.Second // a feed that did not answer may be up a moment later
	}
	if feed == ixURL && !ixAt.IsZero() && time.Since(ixAt) < keep {
		return ixVal, ixErr
	}
	ixVal, ixErr = starter.FetchIndex(ctx, feed, nil)
	ixURL, ixAt = feed, time.Now()
	return ixVal, ixErr
}

// starterState is the wizard's starter step: the bundled pack, else the feed's.
func (w *wizard) starterState(ctx context.Context, st State) map[string]any {
	w.mu.Lock()
	lines := append([]string(nil), w.starter...)
	w.mu.Unlock()
	out := map[string]any{"installed": st.Starter, "lines": lines}
	if p := w.d.StarterPack(); p != "" {
		out["source"], out["available"], out["file"] = "bundled", true, p
		if m, err := starter.ReadManifest(p); err == nil {
			out["summary"] = packSummary(m)
		}
		return out
	}
	feed := ""
	if w.d.StarterFeed != nil {
		feed = w.d.StarterFeed()
	}
	out["source"] = "feed"
	ix, err := starterIndex(ctx, feed)
	if err != nil {
		out["available"] = false
		out["error"] = err.Error()
		if errors.Is(err, starter.ErrNotAvailable) {
			out["error"] = "not available yet"
		}
		return out
	}
	out["available"], out["summary"], out["size"], out["licence"], out["date"], out["name"] = true, ix.Summary(), ix.Size,
		ix.Licence, ix.Date, ix.Name
	if j, ok := localmodels.Downloads.Get("starter"); ok {
		out["download"] = j
	}
	return out
}

func packSummary(m *starter.Manifest) string {
	var names []string
	var docs int64
	for _, c := range m.Included {
		names = append(names, c.Name)
		docs += c.Documents
	}
	return fmt.Sprintf("%s: %d documents", strings.Join(names, ", "), docs)
}

// installFromFeed downloads the pack the feed names (resuming a partial download) and installs it.
func (w *wizard) installFromFeed(rw http.ResponseWriter, r *http.Request) {
	feed := ""
	if w.d.StarterFeed != nil {
		feed = w.d.StarterFeed()
	}
	ixMu.Lock()
	ixAt = time.Time{} // read it again: it may have been published since the page loaded
	ixMu.Unlock()
	ix, err := starterIndex(r.Context(), feed)
	if err != nil {
		http.Error(rw, "the starter collection is not available: "+err.Error(), http.StatusNotFound)
		return
	}
	if free, err := localmodels.FreeBytes(starter.DownloadDir()); err == nil && free < ix.Size*4 {
		http.Error(rw, fmt.Sprintf("not enough disk space: about %d MB needed", ix.Size*4>>20), http.StatusInsufficientStorage)
		return
	}
	w.mu.Lock()
	if w.starting {
		w.mu.Unlock()
		writeJSON(rw, map[string]any{"ok": true, "running": true})
		return
	}
	w.starting, w.starter = true, nil
	w.mu.Unlock()
	say := func(s string) {
		w.mu.Lock()
		w.starter = append(w.starter, s)
		w.mu.Unlock()
	}
	say(fmt.Sprintf("downloading %s (%d MB)", ix.URL, ix.Size>>20))
	localmodels.Downloads.Start("starter", ix.Name, ix.Size, func(ctx context.Context) error {
		defer func() {
			w.mu.Lock()
			w.starting = false
			w.mu.Unlock()
		}()
		p, err := starter.Download(ctx, ix)
		if err != nil {
			say("failed: " + err.Error() + " (Install again to resume)")
			return err
		}
		say("downloaded and checked (sha256 " + ix.SHA256[:12] + "…); installing")
		if err := w.d.InstallStarter(context.Background(), p, say); err != nil {
			say("failed: " + err.Error())
			return err
		}
		Update(func(st *State) {
			st.Starter = "installed " + time.Now().Format(time.RFC3339) + " from " + ix.URL
			st.Mark("starter")
		})
		say("done")
		return nil
	})
	writeJSON(rw, map[string]any{"ok": true})
}

func (w *wizard) skipStarter(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST", http.StatusMethodNotAllowed)
		return
	}
	Update(func(st *State) {
		if !strings.HasPrefix(st.Starter, "installed") {
			st.Starter = "skipped " + time.Now().Format(time.RFC3339)
			st.Skip("starter")
		}
	})
	writeJSON(rw, map[string]any{"ok": true})
}
