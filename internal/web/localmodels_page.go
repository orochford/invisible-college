package web

// System > Models and System > Retrieval for the local models (DIXIE_MODELS_BACKEND=local, the default, and
// always in the packaged app): llama-server and the GPU, the search models' files and servers, Tesseract and
// whisper, the local chat model library (download from the catalog, add a GGUF file, take LM Studio's and
// Ollama's), model servers already running on this computer, and the roles (offline, jev, ...) a local model
// can take. The Python worker is shown only when DIXIE_MODELS_BACKEND=worker.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"dixie/internal/asr"
	"dixie/internal/config"
	"dixie/internal/gpu"
	"dixie/internal/gpuinfo"
	"dixie/internal/localdetect"
	"dixie/internal/localmodels"
	"dixie/internal/localocr"
	"dixie/internal/paths"
	"dixie/internal/rag"
	"dixie/internal/setup"
)

// workerMode: the Python worker serves embeddings and reranking (and has a URL to show).
func (s *Server) workerMode() bool { return localmodels.Backend() == "worker" && s.Worker != "" }

// roleAliases are the stock aliases meant for small local models (seed_defaults.json).
var roleAliases = []struct{ Alias, What string }{
	{"offline", "chat fallback when hosted models are down or out of credits"},
	{"local", "short summaries and extraction without API cost"},
	{"jev", "decisions: choose, rank or score options"},
	{"phi", "the admin agent"},
	{"decider", "decide fallback (option logprobs)"},
	{"small", "cheap offloading: summarise, extract, classify"},
}

var (
	detectMu  sync.Mutex
	detected  []localdetect.Server
	detectAt  time.Time
	testMu    sync.Mutex
	testRes   = map[string]string{} // model id -> last Test result line
	testBusy  = map[string]bool{}
	gpuDetect = gpuinfo.Detect
)

func detectServers(ctx context.Context, fresh bool) []localdetect.Server {
	detectMu.Lock()
	defer detectMu.Unlock()
	if fresh || detectAt.IsZero() || time.Since(detectAt) > 20*time.Second {
		detected, detectAt = localdetect.Detect(ctx, nil), time.Now()
	}
	return detected
}

func gb(n int64) string {
	if n <= 0 {
		return "–"
	}
	g := float64(n) / (1 << 30)
	if g < 1 {
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", g)
}

// fileState is a model file's presence without hashing it (a full sha256 of 1 GB per page view is too slow):
// present when it exists with the expected size.
func fileState(path string, size int64) (string, bool) {
	st, err := os.Stat(path)
	switch {
	case err != nil:
		return `<span class="pill warn">missing</span>`, false
	case size > 0 && st.Size() != size:
		return `<span class="pill warn">incomplete (` + gb(st.Size()) + `)</span>`, false
	}
	return `<span class="pill ok">present</span>`, true
}

// estimate is a chat model's memory and speed class on this machine.
type estimate struct {
	NeedMB       int
	CPUTokS      float64
	GPUTokS      float64
	FitsGPU      bool
	GPUName      string
	GPUUsable    bool // the installed llama-server can offload to it
	PartialLayer bool
}

// estimateFor: weights + KV cache (from the header when the file is here, else ~0.12 GB per billion parameters
// at 8k tokens) + compute buffers; speed from memory bandwidth (~25 GB/s for a desktop CPU, ~200 GB/s for a
// mid-range GPU): rough classes, not benchmarks.
func estimateFor(ctx context.Context, size int64, paramsB float64, path string, ctxTok int) estimate {
	kv := int(paramsB * 120 * float64(max(ctxTok, 2048)) / 8192)
	if path != "" {
		if in, err := localmodels.ReadGGUFInfo(path); err == nil && in.Layers > 0 {
			kv = in.KVMB(max(ctxTok, 2048))
		}
	}
	e := estimate{NeedMB: int(size>>20) + kv + 350}
	sizeGB := float64(size) / (1 << 30)
	if sizeGB > 0 {
		e.CPUTokS, e.GPUTokS = 25*0.6/sizeGB, 200*0.6/sizeGB
	}
	devs := localmodels.Devices(ctx)
	if len(devs) > 0 {
		best := devs[0]
		for _, d := range devs {
			if d.FreeMB > best.FreeMB {
				best = d
			}
		}
		e.GPUName, e.GPUUsable = best.Name, true
		e.FitsGPU = e.NeedMB <= best.FreeMB-300
		return e
	}
	if g, ok := gpuDetect(ctx).Best(); ok {
		e.GPUName = g.Name
		e.FitsGPU = e.NeedMB <= g.FreeMB-300
	}
	return e
}

func speedClass(tps float64) string {
	switch {
	case tps >= 25:
		return "fast"
	case tps >= 10:
		return "usable"
	case tps > 0:
		return "slow"
	}
	return ""
}

func (e estimate) badge() string {
	if e.GPUName == "" {
		return `<span class="pill muted">CPU: ` + speedClass(e.CPUTokS) + fmt.Sprintf(` (~%.0f tok/s)</span>`, e.CPUTokS)
	}
	if e.FitsGPU {
		s := `<span class="pill ok">fits your GPU</span> <span class="note">` + speedClass(e.GPUTokS) + fmt.Sprintf(` (~%.0f tok/s)`, e.GPUTokS)
		if !e.GPUUsable {
			s += "; with a GPU build of llama-server"
		}
		return s + `</span>`
	}
	return `<span class="pill warn">too big for the GPU</span> <span class="note">partly on the CPU: ` + speedClass(e.CPUTokS*1.5) + `</span>`
}

// ── the "this computer" card and the search models (both pages) ───────────────────────────────────────

func (s *Server) localMachineCard(ctx context.Context) string {
	var b strings.Builder
	bin := localmodels.Binary()
	binState := `<span class="pill warn">not found</span>`
	ver := ""
	if st, err := os.Stat(bin); err == nil && !st.IsDir() {
		binState = `<span class="pill ok">` + gb(st.Size()) + `</span>`
		ver = localmodels.Version(ctx)
	}
	// one device line and one plan: where the models run (localmodels.DeviceStatus, from the same device list
	// the planner uses) and the GPU budget they share; nvidia-smi's view of the card (gpuinfo) only names it
	devs := localmodels.Devices(ctx)
	var dl []string
	for _, d := range devs {
		dl = append(dl, fmt.Sprintf("%s: %s (%s free of %s)", d.ID, d.Name, gb(int64(d.FreeMB)<<20), gb(int64(d.TotalMB)<<20)))
	}
	offload := "devices: none it can use"
	if len(dl) > 0 {
		offload = "devices: " + strings.Join(dl, "; ")
	}
	gpuBin := "GPU build: none"
	if gbin := gpu.LlamaBinary(); gbin != "" {
		gpuBin = "GPU build: " + gbin
	}
	gi := gpuDetect(ctx)
	gpuLine := gi.Summary()
	if len(gi.GPUs) == 0 && gi.Note != "" {
		gpuLine += " (" + gi.Note + ")"
	}
	runs := H(localmodels.DeviceStatus())
	if bu := localmodels.GPUBudget(ctx); bu.Device != "" {
		var sh []string
		for _, x := range bu.Shares {
			sh = append(sh, x.Model+" "+gb(int64(x.MB)<<20))
		}
		plan := "nothing on it yet"
		if len(sh) > 0 {
			plan = strings.Join(sh, ", ")
		}
		runs += `<div class="note">GPU memory for the app's models on ` + H(bu.Device) + `: ` + gb(int64(bu.UsedMB)<<20) +
			` of ` + gb(int64(bu.BaseMB)<<20) + ` taken (` + H(plan) + `). Chat models and the search models share it; a chat model's plan is under Local models.</div>`
	}
	tess := localocr.Binary()
	tessState := `<span class="pill ok">ready</span>`
	if err := localocr.Check(); err != nil {
		tessState = `<span class="pill warn">` + H(clipText(err.Error(), 90)) + `</span>`
	}
	wb := asr.Binary()
	wState := `<span class="pill warn">not found</span>`
	if _, err := os.Stat(wb); err == nil {
		mp := asr.ModelPath(asr.ModelName())
		if _, err := os.Stat(mp); err == nil {
			wState = `<span class="pill ok">ready</span> <span class="note">` + H(filepath.Base(mp)) + `</span>`
		} else {
			wState = `<span class="pill warn">model missing</span> <span class="note">` + H(filepath.Base(mp)) + ` (fetch below)</span>`
		}
	}
	b.WriteString(`<section class="card"><h2>This computer</h2><div class="tblwrap"><table class="tbl"><tbody>`)
	fmt.Fprintf(&b, `<tr><td>Graphics card</td><td>%s</td></tr>`, H(gpuLine))
	fmt.Fprintf(&b, `<tr id="local-device"><td>Local models run on</td><td>%s</td></tr>`, runs)
	fmt.Fprintf(&b, `<tr><td>llama-server</td><td>%s <span class="mono">%s</span><div class="note">%s · %s · %s</div></td></tr>`,
		binState, H(bin), H(orDash(ver)), H(gpuBin), H(offload))
	fmt.Fprintf(&b, `<tr><td>Tesseract (OCR)</td><td>%s <span class="mono">%s</span></td></tr>`, tessState, H(tess))
	fmt.Fprintf(&b, `<tr><td>whisper (speech to text)</td><td>%s <span class="mono">%s</span><div class="note">%s</div></td></tr>`,
		wState, H(wb), H(asr.Device()))
	b.WriteString(`</tbody></table></div></section>`)
	return b.String()
}

func orDash(s string) string {
	if s == "" {
		return "version unknown"
	}
	return s
}

// searchModelsCard: the embedding and reranking GGUFs and whisper's files, with the fetch and warm buttons.
func (s *Server) searchModelsCard(ctx context.Context, t, page string) string {
	var b strings.Builder
	running := localmodels.Default.Running()
	b.WriteString(`<section class="card"><h2>Search and speech models (on this computer)</h2><div class="tblwrap"><table class="tbl"><thead><tr><th>Model</th><th>File</th><th class="num">Size</th><th>State</th><th>Server</th></tr></thead><tbody>`)
	missing := 0
	for _, m := range localmodels.All() {
		size := m.Size
		if m.Patch != nil {
			size = 0 // the patched file's size differs from the download's
		}
		st, ok := fileState(m.Path(), size)
		if !ok {
			missing++
		}
		srv := `<span class="pill muted">idle</span>`
		if port := running[m.Name]; port > 0 {
			srv = fmt.Sprintf(`<span class="pill ok">running</span> <span class="note">port %d</span>`, port)
		}
		fmt.Fprintf(&b, `<tr><td><b>%s</b><div class="note">%s</div></td><td class="mono">%s</td><td class="num">%s</td><td>%s%s</td><td>%s</td></tr>`,
			H(m.Name), map[string]string{"embed": "embeddings", "rerank": "re-ranking"}[m.Kind], H(m.File), gb(m.Size), st, jobNote(m.File), srv)
	}
	for _, m := range setup.Models() {
		if strings.HasSuffix(m.Name, ".gguf") {
			continue // the two above
		}
		st := `<span class="pill ok">present</span>`
		if !m.Present {
			st = `<span class="pill warn">missing</span>`
			if m.Needed {
				missing++
			}
		}
		fmt.Fprintf(&b, `<tr><td><b>%s</b></td><td class="mono">%s</td><td class="num">%s</td><td>%s%s</td><td></td></tr>`,
			H(m.Label), H(m.Name), gb(m.Size), st, jobNote(m.Name))
	}
	b.WriteString(`</tbody></table></div><div class="actions" style="margin-top:10px">`)
	b.WriteString(lmButton(t, page, "fetch_models", "Fetch missing models", "btn", nil))
	b.WriteString(lmButton(t, page, "warm_local", "Warm up the search models", "btn ghost", nil))
	if missing > 0 {
		fmt.Fprintf(&b, `<span class="note">%d needed file(s) missing: search and imports fail until they are fetched.</span>`, missing)
	} else {
		b.WriteString(`<span class="note">Each model runs in its own llama-server, started on first use and stopped after 10 idle minutes.</span>`)
	}
	b.WriteString(`</div></section>`)
	return b.String()
}

func jobNote(name string) string {
	j, ok := localmodels.Downloads.Get(name)
	if !ok {
		return ""
	}
	switch {
	case j.Active():
		pct := 0
		if j.Total > 0 {
			pct = int(100 * j.Done / j.Total)
		}
		return fmt.Sprintf(` <span class="pill info">%s %d%%</span>`, H(strings.Fields(j.Status)[0]), pct)
	case strings.HasPrefix(j.Status, "failed"):
		return ` <div class="note" style="color:var(--bad)">` + H(clipText(j.Status, 200)) + `</div>`
	}
	return ""
}

func lmButton(t, page, do, label, cls string, kv map[string]string, confirm ...string) string {
	var b strings.Builder
	b.WriteString(`<form class="inline" method="post" action="` + H(Q(t, page)) + `"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="` + H(do) + `">`)
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(`<input type="hidden" name="` + H(k) + `" value="` + H(kv[k]) + `">`)
	}
	onclick := ""
	if len(confirm) > 0 && confirm[0] != "" {
		onclick = ` onclick="return confirm(this.dataset.c)" data-c="` + H(confirm[0]) + `"`
	}
	b.WriteString(`<button class="` + H(cls) + `" type="submit"` + onclick + `>` + H(label) + `</button></form>`)
	return b.String()
}

// ── POST actions shared by the two pages ─────────────────────────────────────────────────────────────────

// localPost handles the local-model actions (true when it answered).
func (s *Server) localPost(w http.ResponseWriter, r *http.Request, page string) bool {
	f := r.PostForm
	ctx := r.Context()
	switch f.Get("do") {
	case "fetch_models":
		var names []string
		for _, m := range setup.Models() {
			names = append(names, m.Name)
		}
		n := setup.QueueModels(names)
		redirect(w, r, page, fmt.Sprintf("%d download(s) queued: progress shows here (reload)", n))
	case "warm_local":
		go warmLocal(s)
		redirect(w, r, page, "starting the search models (a minute the first time)")
	case "chat_download":
		e := localmodels.CatalogEntry(f.Get("id"))
		if e == nil {
			redirect(w, r, page, "!no such model in the catalog")
			return true
		}
		if free, err := localmodels.FreeBytes(localmodels.ModelDir()); err == nil && free < e.Size+(512<<20) {
			redirect(w, r, page, fmt.Sprintf("!not enough disk space for %s: %s needed, %s free", e.Label, gb(e.Size), gb(free)))
			return true
		}
		servers := s.allServers()
		localmodels.Downloads.Start("chat:"+e.ID, e.Label, e.Size, func(ctx context.Context) error {
			m, err := localmodels.FetchChat(ctx, e)
			if err != nil {
				return err
			}
			// the default chat model and the offline fallback where they don't work yet
			_, err = AdoptLocalModel(ctx, servers, m)
			return err
		})
		redirect(w, r, page, "downloading "+e.Label+" ("+gb(e.Size)+", "+e.Licence+"): it can be resumed if interrupted; "+
			"it becomes the default chat model if the current one cannot run")
	case "chat_add_file", "chat_import":
		src := map[string]string{"chat_add_file": "file"}[f.Get("do")]
		if src == "" {
			src = f.Get("source")
			if src != "ollama" && src != "lmstudio" {
				src = "file"
			}
		}
		m, err := localmodels.AddChatFile(strings.Trim(strings.TrimSpace(f.Get("path")), `"`), f.Get("id"), f.Get("label"), src)
		if err != nil {
			redirect(w, r, page, "!"+err.Error())
			return true
		}
		redirect(w, r, page, "added "+m.Label+" as "+m.Ref()+" (tool calls: "+m.ToolMode()+")")
	case "chat_remove":
		if err := localmodels.RemoveChat(f.Get("id")); err != nil {
			redirect(w, r, page, "!"+err.Error())
			return true
		}
		redirect(w, r, page, "removed local/"+f.Get("id"))
	case "chat_default":
		m, ok := localmodels.LibraryModel(f.Get("id"))
		if !ok {
			redirect(w, r, page, "!no such local model")
			return true
		}
		s.setSetting(ctx, "default_model", m.Ref())
		redirect(w, r, page, "default chat model: "+m.Ref()+" (agents without their own model)")
	case "chat_test":
		id := f.Get("id")
		testMu.Lock()
		busy := testBusy[id]
		testBusy[id] = true
		testRes[id] = "testing…"
		testMu.Unlock()
		if !busy {
			go func() {
				tctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				reply, took, err := localmodels.Test(tctx, id, "In one short sentence: what is a research library for?")
				res := fmt.Sprintf("%.1f s: %s", took.Seconds(), clipText(reply, 160))
				if err != nil {
					res = "failed: " + clipText(err.Error(), 300)
				}
				testMu.Lock()
				testRes[id], testBusy[id] = res, false
				testMu.Unlock()
			}()
		}
		redirect(w, r, page, "testing local/"+id+": the result shows beside it (reload)")
	case "role":
		alias, id := f.Get("alias"), f.Get("id")
		m, ok := localmodels.LibraryModel(id)
		if !ok {
			redirect(w, r, page, "!choose a local model")
			return true
		}
		_, err := s.Pool.Exec(ctx, `INSERT INTO model_aliases(alias, model, api_base, tool_mode, description) VALUES($1,$2,NULL,$3,$4)
			ON CONFLICT (alias) DO UPDATE SET model=EXCLUDED.model, api_base=NULL, tool_mode=EXCLUDED.tool_mode,
			description=EXCLUDED.description`,
			alias, m.Ref(), m.ToolMode(), "Local "+m.Label+" on this computer: "+roleWhat(alias))
		if err != nil {
			redirect(w, r, page, "!"+err.Error())
			return true
		}
		redirect(w, r, page, alias+" now runs "+m.Ref()+" on this computer")
	case "redetect":
		detectServers(ctx, true)
		redirect(w, r, page, "looked again for model servers on this computer")
	case "embed_local":
		if err := setup.SaveKeys(map[string]string{"DIXIE_EMBEDDING_MODEL": config.LocalEmbeddingModel}); err != nil {
			redirect(w, r, page, "!"+err.Error())
			return true
		}
		os.Setenv("DIXIE_EMBEDDING_MODEL", config.LocalEmbeddingModel)
		os.Unsetenv("DIXIE_EMBEDDING_DEFAULTED")
		for _, sv := range s.allServers() {
			sv.Profile.EmbeddingModel = config.LocalEmbeddingModel
			// the same model run here: the stored vectors stay valid, so the tag moves with it
			sv.Pool.Exec(ctx, "UPDATE settings SET value=$2 WHERE key=$1 AND value=$3", rag.EmbeddingTagKey,
				config.LocalEmbeddingModel, config.HostedEmbeddingModel)
		}
		redirect(w, r, page, "embedding on this computer from now on ("+config.LocalEmbeddingModel+"); fetch the model below if it is missing")
	default:
		return false
	}
	return true
}

// allServers is every area's server (this one when there is no site).
func (s *Server) allServers() []*Server {
	if s.Site == nil {
		return []*Server{s}
	}
	var out []*Server
	for _, a := range s.Site.Areas {
		if a.Server != nil {
			out = append(out, a.Server)
		}
	}
	return out
}

func warmLocal(s *Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if rag.Local == nil {
		return
	}
	cfg := rag.Config(ctx, s.Pool)
	rag.Local.Embed(ctx, cfg.EmbeddingModel, []string{"warm up"})
	if cfg.RerankModel != "" && cfg.RerankModel != "off" {
		rag.Local.Rerank(ctx, cfg.RerankModel, "warm up", []string{"warm up"})
	}
}

// ── System > Models: the local chat models ───────────────────────────────────────────────────────────────

func (s *Server) localChatSections(ctx context.Context, r *http.Request, t string) string {
	var b strings.Builder
	page := "/system/models"
	lib := localmodels.Library()
	running := localmodels.Default.Running()
	decisions := localmodels.Decisions()
	def := s.getSetting(ctx, "default_model", "")

	// the library
	b.WriteString(`<section class="card" id="local"><h2>Local models</h2><p class="note">Chat models that run on this computer with llama.cpp: no account, no API cost, nothing leaves the machine. Use one as <span class="mono">local/&lt;id&gt;</span> wherever a model is asked for (an agent's model, the default model, a role below).</p>`)
	if len(lib) == 0 {
		b.WriteString(`<p class="note" style="margin-top:8px">None yet: download one below, add a GGUF file, or take one LM Studio or Ollama already has.</p>`)
	} else {
		b.WriteString(`<div class="tblwrap" style="margin-top:8px"><table class="tbl"><thead><tr><th>Model</th><th class="num">Size</th><th>Quant</th><th class="num">Context</th><th>Tool calls</th><th>Licence</th><th>State</th><th></th></tr></thead><tbody>`)
		for _, m := range lib {
			st := `<span class="pill muted">idle</span>`
			if port := running[m.Ref()]; port > 0 {
				st = fmt.Sprintf(`<span class="pill ok">running</span> <span class="note">port %d</span>`, port)
			}
			if _, err := os.Stat(m.Path); err != nil {
				st = `<span class="pill bad">file gone</span>`
			}
			if d, ok := decisions[m.ID]; ok {
				st += `<div class="note">` + H(d.Note) + `</div>`
			}
			testMu.Lock()
			tr := testRes[m.ID]
			testMu.Unlock()
			if tr != "" {
				st += `<div class="note">test: ` + H(tr) + `</div>`
			}
			mark := ""
			if def == m.Ref() {
				mark = ` <span class="pill dot info">default</span>`
			}
			lic := m.Licence
			if lic == "" {
				lic = "see its source"
			}
			fmt.Fprintf(&b, `<tr><td><b>%s</b>%s<div class="mono">%s</div><div class="note">%s · %s</div></td><td class="num">%s</td><td>%s</td><td class="num">%s</td><td>%s</td><td>%s</td><td>%s</td><td style="white-space:nowrap">%s %s %s</td></tr>`,
				H(m.Label), mark, H(m.Ref()), H(m.Source), H(clipText(m.Path, 70)), gb(m.Size), H(m.Quant), N(int64(m.Ctx)), H(m.ToolMode()), H(lic), st,
				lmButton(t, page, "chat_test", "Test", "btn ghost", map[string]string{"id": m.ID}),
				lmButton(t, page, "chat_default", "Set as default", "btn ghost", map[string]string{"id": m.ID}),
				lmButton(t, page, "chat_remove", "Remove", "link bad", map[string]string{"id": m.ID}, removeNote(m)))
		}
		b.WriteString(`</tbody></table></div>`)
	}
	b.WriteString(`</section>`)

	// roles
	if len(lib) > 0 {
		b.WriteString(`<section class="card"><h2>Roles for small models</h2><p class="note">The app hands cheap jobs to these aliases. Point one at a local model to run it here.</p><div class="tblwrap" style="margin-top:8px"><table class="tbl"><tbody>`)
		for _, ra := range roleAliases {
			var model, base string
			if s.Pool.QueryRow(ctx, "SELECT model, coalesce(api_base,'') FROM model_aliases WHERE alias=$1", ra.Alias).Scan(&model, &base) != nil {
				continue
			}
			now := model
			if base != "" {
				now += " at " + base
			}
			var opts strings.Builder
			for _, m := range lib {
				opts.WriteString(`<option value="` + H(m.ID) + `"` + selected(model, m.Ref()) + `>` + H(m.Ref()) + `</option>`)
			}
			fmt.Fprintf(&b, `<tr><td><b>%s</b><div class="note">%s</div></td><td class="mono">%s</td><td><form class="inline" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="do" value="role"><input type="hidden" name="alias" value="%s"><select name="id">%s</select> <button class="btn ghost" type="submit">Use</button></form></td></tr>`,
				H(ra.Alias), H(ra.What), H(now), H(Q(t, page)), H(t), H(ra.Alias), opts.String())
		}
		b.WriteString(`</tbody></table></div></section>`)
	}

	// the catalog
	installed := map[string]bool{}
	for _, m := range lib {
		installed[m.ID] = true
	}
	gi := gpuDetect(ctx)
	b.WriteString(`<section class="card"><h2>Download a model</h2><p class="note">Small language models with free licences, checked against pinned SHA-256 hashes. Your machine: ` + H(gi.Summary()) + `. Sizes are what the model needs in RAM or GPU memory with a 16k context; speeds are rough classes.</p><div class="tblwrap" style="margin-top:8px"><table class="tbl"><thead><tr><th>Model</th><th class="num">Download</th><th class="num">Needs</th><th>On this machine</th><th>Licence</th><th></th></tr></thead><tbody>`)
	for _, e := range localmodels.ChatCatalog {
		est := estimateFor(ctx, e.Size, e.ParamsB, "", e.Ctx)
		action := ""
		if installed[e.ID] {
			action = `<span class="pill ok">installed</span>`
		} else if j, ok := localmodels.Downloads.Get("chat:" + e.ID); ok && j.Active() {
			action = jobNote("chat:" + e.ID)
		} else {
			action = lmButton(t, page, "chat_download", "Download", "btn ghost", map[string]string{"id": e.ID},
				fmt.Sprintf("Download %s (%s) from huggingface.co/%s?\n\nLicence: %s (%s)", e.Label, gb(e.Size), e.Repo, e.Licence, e.LicenceURL)) +
				jobNote("chat:"+e.ID)
		}
		tools := "tools: native"
		if !e.Tools {
			tools = "tools: json"
		}
		fmt.Fprintf(&b, `<tr><td><b>%s</b> <span class="note">%s · %s · %s</span><div class="note">%s</div></td><td class="num">%s</td><td class="num">%s</td><td>%s</td><td><a href="%s" rel="noreferrer" target="_blank">%s</a></td><td>%s</td></tr>`,
			H(e.Label), H(e.Quant), H(tools), H(strings.Join(e.Roles, ", ")), H(e.Note), gb(e.Size), gb(int64(est.NeedMB)<<20), est.badge(), H(e.LicenceURL), H(e.Licence), action)
	}
	b.WriteString(`</tbody></table></div></section>`)

	// add a file
	b.WriteString(`<section class="card"><h2>Add a GGUF file</h2><form class="grid" method="post" action="` + H(Q(t, page)) + `"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="chat_add_file">
<label class="full">Path of a .gguf file on this computer<input type="text" name="path" placeholder="C:\Users\you\Models\model.Q4_K_M.gguf" required></label>
<label>Id (optional)<input type="text" name="id" placeholder="from the file name"></label><label>Label (optional)<input type="text" name="label"></label>
<div class="actions"><button class="btn" type="submit">Add</button><span class="note">Used where it is (nothing is copied). Its header gives the quantisation, the context and whether it does tool calls.</span></div></form></section>`)

	// found on this machine
	b.WriteString(s.foundSection(ctx, t, installed))
	return b.String()
}

func roleWhat(alias string) string {
	for _, r := range roleAliases {
		if r.Alias == alias {
			return r.What
		}
	}
	return alias
}

func removeNote(m localmodels.ChatModel) string {
	if m.Source == "catalog" {
		return "Remove " + m.Label + " and delete its file (" + gb(m.Size) + ")?"
	}
	return "Remove " + m.Label + " from the library? The file stays where it is."
}

// foundSection: model servers running here (as aliases) and GGUFs of LM Studio and Ollama (into the library).
func (s *Server) foundSection(ctx context.Context, t string, installed map[string]bool) string {
	var b strings.Builder
	page := "/system/models"
	servers := detectServers(ctx, false)
	files := localmodels.FindInstalled()
	b.WriteString(`<section class="card" id="found"><h2>Found on this machine</h2>`)
	if len(servers) == 0 && len(files) == 0 {
		b.WriteString(`<p class="note">No Ollama, LM Studio, llama.cpp, vLLM or Jan server answers on its default port, and no LM Studio or Ollama models were found on disk.</p>`)
	}
	for _, sv := range servers {
		fmt.Fprintf(&b, `<h3 style="margin:10px 0 4px;font-size:14px">%s <span class="mono note">%s</span></h3>`, H(sv.Name), H(sv.APIBase))
		if sv.Note != "" {
			b.WriteString(`<p class="note">` + H(sv.Note) + `</p>`)
		}
		if len(sv.Models) == 0 {
			b.WriteString(`<p class="note">No models loaded.</p>`)
			continue
		}
		b.WriteString(`<div class="tblwrap"><table class="tbl"><tbody>`)
		for _, m := range sv.Models {
			alias := aliasSuggestion(sv.Kind, m.ID)
			link := Q(t, page, "prefill_alias", alias, "prefill_model", sv.AliasModel(m), "prefill_base", sv.APIBase,
				"prefill_mode", localdetect.ToolMode(m), "prefill_desc", m.ID+" on "+sv.Name+" (this computer)") + "#addalias"
			fmt.Fprintf(&b, `<tr><td class="mono">%s</td><td>tools: %s</td><td><a class="btn ghost" href="%s">Add as alias</a></td></tr>`,
				H(m.ID), H(localdetect.ToolMode(m)), H(link))
		}
		b.WriteString(`</tbody></table></div>`)
	}
	if len(files) > 0 {
		b.WriteString(`<h3 style="margin:10px 0 4px;font-size:14px">Model files of LM Studio and Ollama</h3><p class="note">Added by reference: nothing is copied, and they run in this app's llama-server even when LM Studio or Ollama is closed.</p><div class="tblwrap"><table class="tbl"><tbody>`)
		for _, f := range files {
			act := lmButton(t, page, "chat_import", "Add to local models", "btn ghost", map[string]string{"path": f.Path, "id": f.ID, "label": f.Name, "source": f.Source})
			if installed[f.ID] {
				act = `<span class="pill ok">added</span>`
			}
			fmt.Fprintf(&b, `<tr><td>%s</td><td class="mono">%s</td><td class="num">%s</td><td>%s</td></tr>`,
				map[string]string{"ollama": "Ollama", "lmstudio": "LM Studio"}[f.Source], H(f.Name), gb(f.Size), act)
		}
		b.WriteString(`</tbody></table></div>`)
	}
	b.WriteString(`<div class="actions" style="margin-top:8px">` + lmButton(t, page, "redetect", "Look again", "btn ghost", nil) + `</div></section>`)
	return b.String()
}

func aliasSuggestion(kind, id string) string {
	id = strings.ToLower(id)
	if i := strings.LastIndex(id, "/"); i >= 0 {
		id = id[i+1:]
	}
	id = strings.TrimSuffix(id, ".gguf")
	r := strings.NewReplacer(":", "-", " ", "-", "_", "-")
	return kind + "-" + r.Replace(id)
}

// ── System > Retrieval: the embedding model's tag ───────────────────────────────────────────────────────

// embeddingNotice compares the model queries use with the one the stored vectors were made with.
func (s *Server) embeddingNotice(ctx context.Context, t string, chunks int64) string {
	cur := rag.EnvCfg().EmbeddingModel
	tag := s.getSetting(ctx, rag.EmbeddingTagKey, "")
	base := func(m string) string {
		if i := strings.Index(m, "/"); i >= 0 && (strings.HasPrefix(m, "huggingface/") || strings.HasPrefix(m, "fastembed/") || strings.HasPrefix(m, "local/")) {
			return m[i+1:]
		}
		return m
	}
	var b strings.Builder
	if paths.AppLayout() && strings.HasPrefix(cur, "huggingface/") {
		b.WriteString(`<div class="flash err">This install embeds with the hosted Hugging Face API (` + H(cur) + `): imports and searches need HF_TOKEN and the internet. `)
		if chunks > 0 {
			b.WriteString(`Its library was embedded that way. The same model runs on this computer and gives the same vectors, so switching needs no re-embedding. `)
		}
		b.WriteString(lmButton(t, "/system/rag", "embed_local", "Embed on this computer", "btn", nil) + `</div>`)
		return b.String()
	}
	if tag != "" && chunks > 0 && tag != cur {
		if base(tag) == base(cur) {
			b.WriteString(`<p class="note">The stored vectors were made with ` + H(tag) + `; queries use ` + H(cur) + `: the same model run elsewhere, so they match.</p>`)
		} else {
			b.WriteString(`<div class="flash err">The stored vectors were made with ` + H(tag) + `, but queries now use ` + H(cur) + `: a different model, so search results will be poor until the library is re-embedded (or DIXIE_EMBEDDING_MODEL is set back).</div>`)
		}
	}
	return b.String()
}

// ragLocalStat is the RAG page's last stat when the local backend serves the search models.
func ragLocalStat(ctx context.Context, embedModel string) (string, string) {
	running := localmodels.Default.Running()
	var on []string
	for _, m := range localmodels.All() {
		if p := running[m.Name]; p > 0 {
			on = append(on, fmt.Sprintf("%s :%d", m.Kind, p))
		}
	}
	val := "idle (start on the first search)"
	if len(on) > 0 {
		val = "running: " + strings.Join(on, ", ")
	}
	sub := "llama-server on this computer"
	if md := localmodels.Lookup(embedModel); md == nil && !strings.HasPrefix(embedModel, "fastembed/") {
		sub = "embeddings from the hosted API; re-ranking here"
	} else if md != nil {
		if _, ok := fileState(md.Path(), md.Size); !ok {
			sub = "the embedding model's file is missing: fetch it below"
		}
	}
	return val, sub
}
