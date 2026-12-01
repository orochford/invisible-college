package web

// Resembles explained (dixie/web_resemblance.py, data from dixie/resemblance.py): GET /resemblance and
// /resemblance/list/resembles|mislabel. Read-only over the tables the resemblance job builds.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
)

const resPageSize = 100

type resRun struct {
	ID                           int64
	CreatedAt                    time.Time
	ModelVersion                 string
	Params, Metrics, Importances *anObj
	NTrain                       int64
	Seconds                      float64
}

type resCount struct {
	Family    string
	N, Strong int64
}

func (s *Server) resLatest(ctx context.Context) (*resRun, error) {
	var r resRun
	var pr, m, imp []byte
	var secs *float32
	err := s.Pool.QueryRow(ctx, `SELECT id, created_at, model_version, params, metrics, importances, n_train, seconds
		FROM resemblance_runs ORDER BY id DESC LIMIT 1`).Scan(&r.ID, &r.CreatedAt, &r.ModelVersion, &pr, &m, &imp, &r.NTrain, &secs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	r.Params, r.Metrics, r.Importances = anJobj(anJparse(pr)), anJobj(anJparse(m)), anJobj(anJparse(imp))
	if secs != nil {
		r.Seconds = float64(*secs)
	}
	return &r, nil
}

func (s *Server) resFamilyCounts(ctx context.Context, kind string) ([]resCount, error) {
	rows, err := s.Pool.Query(ctx, "SELECT family, count(*) AS n, count(*) FILTER (WHERE p >= $2) AS strong FROM resemblance_scores "+
		"WHERE kind=$1 GROUP BY family ORDER BY strong DESC, n DESC", kind, 0.5)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []resCount
	for rows.Next() {
		var c resCount
		if err := rows.Scan(&c.Family, &c.N, &c.Strong); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type resRow struct {
	ID                   int64
	Family               string
	P                    float64
	Stated               *string
	TopFeatures          []any
	Neighbours           []any
	Date                 *string
	Year                 *int64
	Location, Country    *string
	Summary              string
	Outcome, Explanation *string
	DocumentID           int64
	PageIdx              *int64
	Coll                 string
}

func (s *Server) resRanked(ctx context.Context, kind, family, stated string, limit, offset int) (int64, []resRow, error) {
	var total int64
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM resemblance_scores WHERE kind=$1 AND ($2::text='' OR "+
		"family=$2) AND ($3::text='' OR stated=$3)", kind, family, stated).Scan(&total); err != nil {
		return 0, nil, err
	}
	rows, err := s.Pool.Query(ctx, `
SELECT r.sighting_id AS id, r.family, r.p, r.stated, r.top_features, r.neighbours,
       s.date, s.year, s.location, s.country, s.summary, s.outcome, s.explanation, s.document_id, s.page_idx,
       coalesce(c.name, '(no collection)') AS coll
FROM resemblance_scores r JOIN sightings s ON s.id = r.sighting_id JOIN documents d ON d.id = s.document_id
LEFT JOIN collections c ON c.id = d.collection_id
WHERE r.kind = $1 AND ($2::text = '' OR r.family = $2) AND ($3::text = '' OR r.stated = $3)
ORDER BY r.p DESC, r.sighting_id LIMIT $4 OFFSET $5`, kind, family, stated, limit, offset)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var out []resRow
	for rows.Next() {
		var r resRow
		var p float32
		var tf, nb []byte
		if err := rows.Scan(&r.ID, &r.Family, &p, &r.Stated, &tf, &nb, &r.Date, &r.Year, &r.Location, &r.Country, &r.Summary,
			&r.Outcome, &r.Explanation, &r.DocumentID, &r.PageIdx, &r.Coll); err != nil {
			return 0, nil, err
		}
		r.P, r.TopFeatures, r.Neighbours = float64(p), anJlist(anJparse(tf)), anJlist(anJparse(nb))
		out = append(out, r)
	}
	return total, out, rows.Err()
}

// ---------------------------------------------------------------- rendering

// resQ is web_resemblance's Pages.q: a link already escaped for an attribute.
func resQ(t, path string, kv ...string) string { return H(Q(t, path, kv...)) }

// resStat is a stat tile; label is HTML (a constant, perhaps with a helpQ).
func resStat(label, val, hue, sub, href string) string {
	tag, attr := "div", ""
	if href != "" {
		tag, attr = "a", ` href="`+href+`"`
	}
	if hue == "ok" || hue == "bad" || hue == "warn" {
		attr += ` style="--hue:var(--` + hue + `)"`
		hue = ""
	}
	cls := "stat"
	if hue != "" {
		cls += " " + hue
	}
	out := "<" + tag + ` class="` + cls + `"` + attr + `><span class="lab">` + label + `</span><span class="val">` + val + `</span>`
	if sub != "" {
		out += `<span class="sub">` + sub + `</span>`
	}
	return out + "</" + tag + ">"
}

func resViews(t, on string) string {
	var b strings.Builder
	b.WriteString(`<nav class="seg" aria-label="Views">`)
	for _, v := range [][3]string{{"overview", "/resemblance", "Overview"}, {"resembles", "/resemblance/list/resembles", "Resemble explained"},
		{"mislabel", "/resemblance/list/mislabel", "Unlike their label"}} {
		cur := ""
		if on == v[0] {
			cur = " class=on aria-current=page"
		}
		b.WriteString(`<a href="` + resQ(t, v[1]) + `"` + cur + `>` + v[2] + `</a>`)
	}
	return b.String() + "</nav>"
}

func resLinks(t string, sid, doc int64, page *int64) string {
	id := strconv.FormatInt(sid, 10)
	out := []string{`<a href="` + resQ(t, "/atlas", "s", id) + `">case card</a>`}
	if doc != 0 {
		out = append(out, `<a href="`+resQ(t, fmt.Sprintf("/doc/%d", doc), "p", anI64s(page), "s", id)+`">page</a>`)
	}
	out = append(out, `<a href="`+resQ(t, "/review", "s", id)+`">review</a>`)
	return strings.Join(out, " · ")
}

func resBand(p float64) string {
	if p >= 0.7 {
		return "hi"
	} else if p >= 0.5 {
		return "mid"
	}
	return "lo"
}

func resPct(v any) string {
	if v == nil {
		return "—"
	}
	return anF(100*anJf(v), 0) + "%"
}

// resGetOr is str(d.get(k, def)).
func resGetOr(d *anObj, k, def string) string {
	if !d.Has(k) {
		return def
	}
	return anPyStr(d.Get(k))
}

func resCalSVG(bins []any) string {
	if len(bins) == 0 {
		return ""
	}
	const W, Ht, M = 320.0, 220.0, 34.0
	x := func(v float64) float64 { return M + v*(W-M-10) }
	y := func(v float64) float64 { return Ht - M - v*(Ht-M-10) }
	var pts strings.Builder
	for _, bv := range bins {
		b := anJobj(bv)
		r := 2 + math.Min(8, math.Pow(anJf(b.Get("n")), 0.5)/4)
		fmt.Fprintf(&pts, `<circle cx="%s" cy="%s" r="%s" fill="var(--accent)" fill-opacity=".75"><title>predicted %s, observed %s, %s reports</title></circle>`,
			anF(x(anJf(b.Get("predicted"))), 1), anF(y(anJf(b.Get("observed"))), 1), anF(r, 1),
			anF(anJf(b.Get("predicted")), 2), anF(anJf(b.Get("observed")), 2), anPyStr(b.Get("n")))
	}
	// x(0), y(0), x(1), y(1) are ints in Python (34, 186, 310, 10); x(0.5), y(0.5) floats (172.0, 98.0)
	return `<svg class="cal" viewBox="0 0 320 220" role="img" aria-label="Calibration: predicted against observed ` +
		`share explained, out of fold"><line x1="34" y1="186" x2="310" y2="10" stroke="var(--rule)" ` +
		`stroke-dasharray="4 3"/><line x1="34" y1="186" x2="310" y2="186" stroke="var(--ink-3)"/>` +
		`<line x1="34" y1="186" x2="34" y2="10" stroke="var(--ink-3)"/>` +
		`<text x="172.0" y="214" text-anchor="middle">predicted share explained</text>` +
		`<text x="10" y="98.0" transform="rotate(-90 10 98.0)" text-anchor="middle">observed</text>` +
		`<text x="34" y="200" text-anchor="middle">0</text><text x="310" y="200" ` +
		`text-anchor="middle">1</text>` + pts.String() + `</svg>`
}

func resMetricsTable(m *anObj) string {
	type blk struct {
		label string
		b     *anObj
	}
	gcv := anJobj(m.Get("grouped_cv"))
	all := anJobj(gcv.Get("all"))
	blocks := []blk{{"all sources (grouped CV)", all}}
	bs := anJobj(gcv.Get("by_source"))
	for _, k := range bs.keys() {
		blocks = append(blocks, blk{k + " (grouped CV)", anJobj(bs.Get(k))})
	}
	lo := anJobj(m.Get("leave_one_source_out"))
	for _, k := range lo.keys() {
		blocks = append(blocks, blk{k + " (trained on the other sources)", anJobj(lo.Get(k))})
	}
	var rows strings.Builder
	for _, x := range blocks {
		if x.b.Len() == 0 || !anJtruthy(x.b.Get("n")) {
			continue
		}
		rows.WriteString("<tr><td>" + H(x.label) + "</td><td class='n'>" + N(anJi(x.b.Get("n"))) + "</td><td class='n'>" + resPct(x.b.Get("accuracy")) +
			"</td><td class='n sm-hide'>" + resGetOr(x.b, "macro_f1", "—") + "</td><td class='n'>" +
			resGetOr(x.b, "auc_explained_vs_unexplained", "—") + "</td><td class='n sm-hide'>" + resGetOr(x.b, "brier_explained", "—") +
			"</td></tr>")
	}
	return "<table class='tbl'><tr><th>Tested on</th><th class='n'>Reports</th><th class='n' title='share whose class (family or unexplained) the " +
		"model got right'>Accuracy</th><th class='n sm-hide' title='mean F1 over classes: rewards getting rare families right'>" +
		"Macro F1</th><th class='n' title='how well p(explained) separates explained from unexplained; 0.5 = chance'>AUC " +
		"explained/unexplained</th><th class='n sm-hide' title='mean squared error of p(explained); lower is better'>Brier</th></tr>" +
		rows.String() + "</table>"
}

func resIndexHTML(t string, run *resRun, counts, mis []resCount) string {
	head := "<div class='phead'><div><h1>Resembles explained</h1><p>Unexplained reports that look like reports a source " +
		"did explain (a balloon, a planet, a satellite…), and explained reports that don't look like their stated " +
		"explanation: candidates for a second look.</p></div>" + resViews(t, "overview") + "</div>"
	caveat := webassets.Get("resemblance_caveat.html")
	if run == nil {
		return head + caveat + anEmpty("resemblance")
	}
	head += helpAbout("resemblance", "", `<p>Some reports were <b>explained</b> by their source (a balloon, a planet, a
satellite, an aircraft…). Others were left <b>unexplained</b>. This page uses a statistical model that learned, from
the explained reports, what each type of explanation tends to look like in a report: its words, shape, time of day,
duration, place, decade and source. No language model is involved.</p>
<p>The model then gives every unexplained report a score for each type of explanation. A high score means “this report
reads like reports that were explained as balloons”, nothing more. It also flags explained reports that read
unlike their own explanation.</p>
<p><b>How to use it.</b> Treat both lists as a reading list, highest score first. Here “family” means a type of
explanation (such as <i>balloon / lantern</i>), not a report family. The <i>Look explained</i> list on Report families
does a similar check a different way, by placing reports in families of similar descriptions.</p>`)
	pr, m := run.Params, run.Metrics
	allm := anJobj(anJobj(m.Get("grouped_cv")).Get("all"))
	var nRes, nStrong, nMis int64
	for _, c := range counts {
		nRes += c.N
		nStrong += c.Strong
	}
	for _, c := range mis {
		nMis += c.N
	}
	stats := "<div class='statgrid'>" +
		resStat("Unexplained reports scored"+helpQ("Reports left unexplained, or marked as not enough data, that the model gave scores to."), N(nRes), "", "unexplained or insufficient data", resQ(t, "/resemblance/list/resembles")) +
		resStat("Look like one explanation"+helpQ("Unexplained reports that the model scores at 50% or more for a single type of explanation (p ≥ 0.5)."), N(nStrong), "g2", "scored 50% or more for one type", resQ(t, "/resemblance/list/resembles")) +
		resStat("Unlike their stated explanation"+helpQ("Explained reports that the model, trained without them, finds unlike the explanation their source gave."), N(nMis), "g1", "explained reports flagged", resQ(t, "/resemblance/list/mislabel")) +
		resStat("How well it tells them apart"+helpQ("AUC: pick one explained and one unexplained report at random; this is how often the model scores the explained one higher. 0.5 is a coin toss, 1 is always right. Tested on reports the model did not learn from."), resGetOr(allm, "auc_explained_vs_unexplained", "—"), "g3", "AUC; 0.5 is chance, 1 is perfect", "") +
		resStat("Training reports"+helpQ("Explained and unexplained reports with a verdict that the model learned from."), N(run.NTrain), "", fmt.Sprintf("run %d, %s", run.ID, anPyDate(run.CreatedAt, "02 Jan 2006")), "") +
		"</div>"
	sizes := anJobj(pr.Get("sizes"))
	famSet := map[string]bool{}
	for _, s := range sizes.keys() {
		for _, f := range anJobj(sizes.Get(s)).keys() {
			famSet[f] = true
		}
	}
	var fams []string
	for f := range famSet {
		fams = append(fams, f)
	}
	sort.Strings(fams)
	var sizeTab strings.Builder
	sizeTab.WriteString("<table class='tbl'><tr><th>Class</th>")
	for _, s := range sizes.keys() {
		sizeTab.WriteString("<th class='n'>" + H(s) + "</th>")
	}
	sizeTab.WriteString("</tr>")
	for _, f := range fams {
		sizeTab.WriteString("<tr><td>" + H(f) + "</td>")
		for _, s := range sizes.keys() {
			sizeTab.WriteString("<td class='n'>" + N(anJi(anJobj(sizes.Get(s)).Get(f))) + "</td>")
		}
		sizeTab.WriteString("</tr>")
	}
	sizeTab.WriteString("</table>")
	imp := run.Importances
	impKeys := append([]string(nil), imp.keys()...)
	sort.Strings(impKeys)
	var impHTML strings.Builder
	for _, c := range impKeys {
		impHTML.WriteString("<div class='card'><h3>" + H(c) + "</h3><ol class='feat'>")
		for i, xv := range anJlist(imp.Get(c)) {
			if i >= 10 {
				break
			}
			x := anJobj(xv)
			impHTML.WriteString("<li>" + anHs(x.Get("label")) + " <span class='k'>" + fmt.Sprintf("%+.2f", anJf(x.Get("weight"))) + "</span></li>")
		}
		impHTML.WriteString("</ol></div>")
	}
	type fv struct {
		res, mis *resCount
	}
	var famOrder []string
	byFam := map[string]*fv{}
	get := func(f string) *fv {
		if byFam[f] == nil {
			byFam[f] = &fv{}
			famOrder = append(famOrder, f)
		}
		return byFam[f]
	}
	for i := range counts {
		get(counts[i].Family).res = &counts[i]
	}
	for i := range mis {
		get(mis[i].Family).mis = &mis[i]
	}
	strong := func(f string) int64 {
		if r := byFam[f].res; r != nil {
			return r.Strong
		}
		return 0
	}
	sort.SliceStable(famOrder, func(i, j int) bool { return -strong(famOrder[i]) < -strong(famOrder[j]) })
	var famRows strings.Builder
	for _, f := range famOrder {
		v := byFam[f]
		famRows.WriteString("<tr><td>" + H(f) + "</td><td class='n'>")
		if v.res != nil {
			famRows.WriteString("<a href='" + resQ(t, "/resemblance/list/resembles", "fam", f) + "'>" + N(v.res.N) + "</a>")
		} else {
			famRows.WriteString("—")
		}
		famRows.WriteString("</td><td>")
		if v.res != nil {
			cls := "muted"
			if v.res.Strong != 0 {
				cls = "ok dot"
			}
			famRows.WriteString("<span class='pill " + cls + "'>" + N(v.res.Strong) + "</span>")
		}
		famRows.WriteString("</td><td class='n'>")
		if v.mis != nil {
			famRows.WriteString("<a href='" + resQ(t, "/resemblance/list/mislabel", "fam", f) + "'>" + N(v.mis.N) + "</a>")
		} else {
			famRows.WriteString("—")
		}
		famRows.WriteString("</td></tr>")
	}
	var weak []string
	lo := anJobj(m.Get("leave_one_source_out"))
	for _, k := range lo.keys() {
		a := anJobj(lo.Get(k)).Get("auc_explained_vs_unexplained")
		if a != nil && anJf(a) < 0.75 {
			weak = append(weak, H(k)+" AUC "+anF(anJf(a), 2))
		}
	}
	warn := ""
	if len(weak) > 0 {
		warn = "<div class='card warn'><span class='pill warn dot'>Caution</span> <b>What is learned from one source barely " +
			"carries over to another</b> (trained on the other sources: " + strings.Join(weak, "; ") +
			", where 0.5 is chance). The scores reflect how each source words and explains its own reports; read " +
			"them within a source, not across sources.</div>"
	}
	mr := ""
	if pr.Has("mislabel_rule") {
		mr = anHs(pr.Get("mislabel_rule"))
	}
	var merged []string
	for _, x := range anJlist(pr.Get("merged_into_other")) {
		merged = append(merged, anPyStr(x))
	}
	mergedTxt := strings.Join(merged, ", ")
	if mergedTxt == "" {
		mergedTxt = "none"
	}
	return head + stats + caveat + warn + `
<h2 style="margin:4px 0 0;font-size:16px">By type of explanation</h2>` + helpHowto(`<p>One row per type of explanation.
<b>Unexplained scored:</b> unexplained reports whose highest score is for this type. <b>p ≥ 0.5:</b> of those, how many
score 50% or more. <b>Unlike their label:</b> reports explained as this type that the model finds unlike it. Select a
number to see the reports.</p>`) + `
<div class="tblwrap"><table class="tbl"><thead><tr><th>Type of explanation</th>
<th class="n" title="unexplained or insufficient-data reports whose closest type is this one">Unexplained scored</th>
<th title="of those, how many with p ≥ 0.5">p ≥ 0.5</th>
<th class="n" title="explained reports of this type that look unlike it (out-of-fold p of the stated type under ` + mr + `)">Unlike their label</th></tr></thead>
<tbody>` + famRows.String() + `</tbody></table></div>
<div class="card"><h2>How well it works</h2>` + helpHowto(`<p>Every score here comes from a model that did not see
the report it scores. <b>Accuracy:</b> how often the top-scored type was right. <b>Macro F1:</b> the same, but rare
types count as much as common ones. <b>AUC:</b> how often an explained report scores above an unexplained one (0.5 is
chance). <b>Brier:</b> the average error of the “explained” score; lower is better. The rows “trained on the other
sources” show what happens when the model meets a source it never learned from: low numbers there mean each source
writes and explains its reports in its own way.</p>`) + `
<p class="lead">Out-of-fold: every report is predicted by a model that never saw it, and folds are grouped by incident
so retellings of one incident don't sit on both sides. "Trained on the other sources" tests whether what was
learned carries over to a source the model never saw.</p><div class="tblwrap">` + resMetricsTable(m) + `</div>
<div class="cols" style="margin-top:14px"><div><h3>Calibration (out of fold)</h3>` + resCalSVG(anJlist(m.Get("calibration"))) + `
<p class="k">Dots on the dashed line: when the model says 70% explained, about 70% were. Dot size: reports.</p></div>
<div><h3>Training reports by source and class</h3><div class="tblwrap">` + sizeTab.String() + `</div><p class="k">Families with fewer than
` + anPyStr(pr.Get("min_class")) + ` reports joined "other": ` + H(mergedTxt) + `.</p></div></div></div>
<div class="card"><h2>What pushes a report toward each class</h2><p class="lead">The largest weights of the model,
per class. Words are from the description; fields are shape, time, duration, sensors, sky and context checks,
country, decade and source.</p><div class="cols">` + impHTML.String() + `</div></div>
<details class="how card"><summary title="Show or hide how the scores are worked out">How this works</summary><p>` + anHs(pr.Get("model")) + `. Features: ` + anHs(pr.Get("features")) + `.
Evaluation: ` + anHs(pr.Get("cv")) + `. Unexplained reports that were in the training set are scored out of fold. Neighbours
are the three most similar explained reports of the same family (cosine similarity on the same features). Run
` + strconv.FormatInt(run.ID, 10) + `, ` + anPyDate(run.CreatedAt, "2006-01-02 15:04") + `, model ` + H(run.ModelVersion) + `, trained on ` + N(run.NTrain) + `
reports in ` + anF(run.Seconds, 0) + ` s.</p></details>` + anBar("resemblance")
}

// resOr is `d.get(k) or def` as text.
func resOr(d *anObj, k, def string) string {
	if v := d.Get(k); anJtruthy(v) {
		return anPyStr(v)
	}
	return def
}

func resListHTML(t, which, fam string, total int64, rows []resRow, offset int, counts []resCount) (string, string) {
	title := "Explained reports that look unlike their stated explanation"
	if which == "resembles" {
		title = "Unexplained reports that resemble explained ones"
	}
	var opts strings.Builder
	for _, c := range counts {
		sel := ""
		if fam == c.Family {
			sel = " selected"
		}
		opts.WriteString("<option value='" + H(c.Family) + "'" + sel + ">" + H(c.Family) + " (" + N(c.N) + ")</option>")
	}
	in := ""
	if fam != "" {
		in = " in " + H(fam)
	}
	first := 0
	if len(rows) > 0 {
		first = offset + 1
	}
	form := "<form class='filters' method='get' action='/resemblance/list/" + which + "'>" +
		"<input type='hidden' name='t' value='" + H(t) + "'>" +
		"<select name='fam' aria-label='Family' title='Show only reports from this family'><option value=''>All families</option>" + opts.String() + "</select>" +
		"<button class='btn ghost' title='Show the reports from the family you chose'>Show</button>" +
		"<span class='k'>" + N(total) + " report(s)" + in + "; " +
		fmt.Sprintf("showing %d–%d, highest first</span></form>", first, offset+len(rows))
	var out strings.Builder
	for _, r := range rows {
		var feats []string
		for i, f := range r.TopFeatures {
			if i >= 5 {
				break
			}
			feats = append(feats, anHs(anJobj(f).Get("label")))
		}
		ft := strings.Join(feats, ", ")
		if ft == "" {
			ft = "—"
		}
		var nbs strings.Builder
		for _, nv := range r.Neighbours {
			nb := anJobj(nv)
			fx := resOr(nb, "explanation", "")
			if fx == "" {
				fx = anPyStr(nb.Get("family"))
			}
			nbs.WriteString("<li><a href='" + resQ(t, "/atlas", "s", anPyStr(nb.Get("id"))) + "'>" + H(resOr(nb, "date", "undated")) + "</a> · " +
				H(resOr(nb, "place", "")) + " · <i>" + H(fx) + "</i> · " + H(anCut(resOr(nb, "summary", ""), 140)) + " " +
				"<span class='k'>(" + anHs(nb.Get("coll")) + ", similarity " + anF(anJf(nb.Get("similarity")), 2) + ")</span></li>")
		}
		stated := "stated: <b>" + H(anSp(r.Stated)) + "</b>"
		if anSp(r.Explanation) != "" {
			stated += " (" + H(*r.Explanation) + ")"
		}
		place := H(anJoinNonEmpty(", ", anSp(r.Location), anSp(r.Country)))
		bar := "<span class='pbar'><i class='" + resBand(r.P) + "' style='width:" + anF(100*r.P, 0) + "%'></i></span> " + anF(r.P, 2)
		wh := H(anWhen(r.Date, r.Year))
		details := ""
		if nbs.Len() > 0 {
			details = "<details><summary class='k' title='Show or hide the explained reports this one is most like'>most similar explained reports</summary><ul class='nb'>" + nbs.String() + "</ul></details>"
		}
		out.WriteString("<tr><td class='n sm-hide'>" + wh + "</td>" +
			"<td class='sm-hide'>" + place + "<span class='sub'>" + H(r.Coll) + "</span></td>" +
			"<td class='summary'><span class='sub sm-only' style='margin:0 0 3px'>" + wh + " · " +
			place + " · " + H(r.Coll) + "<br><span class='pill h3'>" + H(r.Family) + "</span> " + bar + "</span>" + H(anCut(r.Summary, 360)) +
			"<span class='sub'>" + stated + " · " + resLinks(t, r.ID, r.DocumentID, r.PageIdx) + "</span>" +
			"<div class='feat'>pushed by: " + ft + "</div>" + details +
			"</td><td class='sm-hide'><span class='pill h3'>" + H(r.Family) + "</span></td><td class='n sm-hide'>" + bar + "</td></tr>")
	}
	var pager []string
	if offset > 0 {
		pager = append(pager, "<a class='btn ghost' href='"+resQ(t, "/resemblance/list/"+which, "fam", fam, "o", strconv.Itoa(max(0, offset-resPageSize)))+"'>← Previous</a>")
	}
	if int64(offset+resPageSize) < total {
		pager = append(pager, "<a class='btn ghost' href='"+resQ(t, "/resemblance/list/"+which, "fam", fam, "o", strconv.Itoa(offset+resPageSize))+"'>Next →</a>")
	}
	head := "<th class='sm-hide'>Looks like</th><th class='n sm-hide' title='out-of-fold probability of that class'>p</th>"
	if which == "resembles" {
		head = "<th class='sm-hide'>Resembles</th><th class='n sm-hide' title='model probability of that family'>p</th>"
	}
	body := "<div class='phead'><div><h1>" + H(title) + "</h1><p>Ranked for a person to look at, highest first.</p></div>" +
		resViews(t, which) + "</div>" + webassets.Get("resemblance_caveat.html") + form +
		"<div class='tblwrap'><table class='tbl'><thead><tr><th class='n sm-hide'>Date</th><th class='sm-hide'>Place · source</th>" +
		"<th>Report</th>" + head + "</tr></thead><tbody>" + out.String() + "</tbody></table></div>" +
		"<nav class='pager'>" + strings.Join(pager, "") + "</nav>"
	return title, body
}

// ---------------------------------------------------------------- routes

func (s *Server) registerResemblance() {
	s.Handle("/resemblance", http.HandlerFunc(s.resIndex))
	s.Handle("/resemblance/list/", http.HandlerFunc(s.resList))
}

func (s *Server) resShell(w http.ResponseWriter, r *http.Request, title, body string) {
	body += helpJS()
	s.anPyShell(w, r, title, "Resembles explained", "resemblance", webassets.Get("resemblance.css")+helpCSS(), body)
}

func (s *Server) resIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	run, err := s.resLatest(ctx)
	var counts, mis []resCount
	if err == nil && run != nil {
		if counts, err = s.resFamilyCounts(ctx, "resembles"); err == nil {
			mis, err = s.resFamilyCounts(ctx, "mislabel")
		}
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	s.resShell(w, r, "Resembles explained", s.anMarkers(r.Context(), r.URL.Query().Get("t"), "/resemblance",
		resIndexHTML(r.URL.Query().Get("t"), run, counts, mis)))
}

func (s *Server) resList(w http.ResponseWriter, r *http.Request) {
	which := strings.TrimPrefix(r.URL.Path, "/resemblance/list/")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || which == "" || strings.Contains(which, "/") {
		s.notServed(w, r)
		return
	}
	if which != "resembles" && which != "mislabel" {
		anPlain(w, http.StatusNotFound, "no such list")
		return
	}
	off, _ := anPyInt(r, "o", 0)
	off = max(0, off)
	fam := anCut(r.URL.Query().Get("fam"), 80)
	ctx := r.Context()
	total, rows, err := s.resRanked(ctx, which, fam, "", resPageSize, off)
	if err != nil {
		anServerErr(w, err)
		return
	}
	counts, err := s.resFamilyCounts(ctx, which)
	if err != nil {
		anServerErr(w, err)
		return
	}
	title, body := resListHTML(r.URL.Query().Get("t"), which, fam, total, rows, off, counts)
	s.resShell(w, r, title, body)
}
