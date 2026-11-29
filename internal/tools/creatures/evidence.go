package creatures

// Phase 3 of the creatures module's tools: the physical evidence register (evidence_search, evidence_get,
// evidence_add) and the folklore layer (tradition_search, with the "how the story travelled" timeline, and
// tradition_add). The adding tools ask for approval.

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
	reg "dixie/internal/creatures"
)

//go:embed specs_phase3.json
var specs3JSON []byte

func init() {
	specs := agent.SpecsFromJSON(specs3JSON)
	for name, run := range map[string]func(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error){
		"evidence_search": evSearch, "evidence_get": evGet, "evidence_add": evAdd,
		"tradition_search": trSearch, "tradition_add": trAdd,
	} {
		spec, run := specs[name], run
		agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
			if env == nil || env.DB == nil || (env.Has != nil && !env.Has(Module)) {
				return nil
			}
			return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
				a, err := agent.PyArgs(spec, call)
				if err != nil {
					return "", err
				}
				return run(ctx, env, call, a)
			})
		}})
	}
}

func optStr(a agent.Args, k string) *string {
	if !a.Has(k) {
		return nil
	}
	s := strings.TrimSpace(a.Str(k, ""))
	if s == "" {
		return nil
	}
	return &s
}

func optFloat(a agent.Args, k string) (*float64, error) {
	if !a.Has(k) {
		return nil, nil
	}
	switch v := a[k].(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return nil, agent.Errorf("%s must be a number", k)
		}
		return &f, nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return nil, agent.Errorf("%s must be a number", k)
		}
		return &f, nil
	}
	return nil, agent.Errorf("%s must be a number", k)
}

func optInt(a agent.Args, k string) (*int64, error) {
	if !a.Has(k) {
		return nil, nil
	}
	n, err := a.Int(k, 0)
	if err != nil {
		return nil, err
	}
	v := int64(n)
	return &v, nil
}

// page is a 1-based page argument as a page index.
func pageIdx(a agent.Args) (*int64, error) {
	p, err := optInt(a, "page")
	if err != nil || p == nil {
		return nil, err
	}
	if *p < 1 {
		return nil, agent.Errorf("page is 1-based")
	}
	v := *p - 1
	return &v, nil
}

func byName(call agent.Call) string {
	if call.Agent.Name != "" {
		return call.Agent.Name
	}
	return "agent"
}

func nonEmpty(xs ...string) []string {
	var out []string
	for _, x := range xs {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func ds(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func evLine(b *strings.Builder, e *reg.EvidenceItem) {
	fmt.Fprintf(b, "#%d %s [%s; %s]", e.ID, e.Title, e.Kind, e.Status)
	if e.CreatureName != "" {
		b.WriteString(" creature: " + e.CreatureName)
	}
	var where []string
	if e.CollectedOn != nil {
		s := *e.CollectedOn
		if e.CollectedUncertain {
			s += " (uncertain)"
		}
		where = append(where, s)
	}
	if e.Place != nil {
		where = append(where, *e.Place)
	}
	if len(where) > 0 {
		b.WriteString("; collected " + strings.Join(where, ", "))
	}
	if e.HeldBy != nil {
		b.WriteString("; held by " + *e.HeldBy)
	}
	if e.IdentifiedAs != nil {
		b.WriteString("; identified as " + *e.IdentifiedAs)
	}
	fmt.Fprintf(b, "; %d custody step(s), %d test(s), %d document(s), %d report(s)\n", e.Custody, e.Tests, e.Sources, e.Reports)
}

func evSearch(ctx context.Context, env *agent.NativeEnv, _ agent.Call, a agent.Args) (string, error) {
	limit, err := a.Int("limit", 25)
	if err != nil {
		return "", err
	}
	if limit <= 0 {
		limit = 25
	}
	f := reg.EvidenceFilter{Q: a.Str("query", ""), Kind: a.Str("kind", ""), Status: a.Str("status", ""), Limit: limit + 1}
	if err := oneOf(f.Kind, reg.EvidenceKinds, "kind"); err != nil {
		return "", err
	}
	if err := oneOf(f.Status, reg.EvidenceStatuses, "status"); err != nil {
		return "", err
	}
	if ref := a.Str("creature", ""); ref != "" {
		c, err := find(ctx, env, ref)
		if err != nil {
			return "", err
		}
		f.CreatureID = c.ID
	}
	sid, err := a.Int("sighting_id", 0)
	if err != nil {
		return "", err
	}
	f.SightingID = int64(sid)
	list, err := reg.ListEvidence(ctx, env.DB, f)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "No item in the evidence register matches.", nil
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	var b strings.Builder
	for i := range list {
		evLine(&b, &list[i])
	}
	if more {
		b.WriteString("(more match: narrow the search or raise limit)\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func pageNo(p *int64) string {
	if p == nil {
		return ""
	}
	return ", page " + strconv.FormatInt(*p+1, 10)
}

func docRef(id *int64, title *string, page *int64) string {
	if id == nil {
		return ""
	}
	return fmt.Sprintf(" [doc %d %q%s]", *id, ds(title), pageNo(page))
}

func evGet(ctx context.Context, env *agent.NativeEnv, _ agent.Call, a agent.Args) (string, error) {
	id, err := a.Int("item_id", 0)
	if err != nil {
		return "", err
	}
	d, err := reg.GetEvidence(ctx, env.DB, int64(id))
	if err != nil {
		return "", err
	}
	if d == nil {
		return "", agent.Errorf("no evidence item %d (evidence_search lists them)", id)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s [%s; status: %s]\n", d.ID, d.Title, reg.EvidenceKindLabel[d.Kind], d.Status)
	if d.Description != "" {
		b.WriteString(d.Description + "\n")
	}
	if d.CreatureName != "" {
		fmt.Fprintf(&b, "Creature: %s (#%d)\n", d.CreatureName, *d.CreatureID)
	}
	if d.CollectedOn != nil {
		s := *d.CollectedOn
		if d.CollectedUncertain {
			s += " (date uncertain)"
		}
		line(&b, "Collected", &s)
	}
	line(&b, "Place", d.Place)
	line(&b, "Collected by", d.CollectedBy)
	line(&b, "Held by now", d.HeldBy)
	line(&b, "Catalogue no.", d.CatalogueNo)
	if d.LengthCM != nil || d.WidthCM != nil {
		var m []string
		if d.LengthCM != nil {
			m = append(m, "length "+strconv.FormatFloat(*d.LengthCM, 'f', -1, 64)+" cm")
		}
		if d.WidthCM != nil {
			m = append(m, "width "+strconv.FormatFloat(*d.WidthCM, 'f', -1, 64)+" cm")
		}
		b.WriteString("Size: " + strings.Join(m, ", ") + "\n")
	}
	line(&b, "Measurements", d.Measurements)
	line(&b, "Dermal ridges", d.DermalRidges)
	line(&b, "Identified as", d.IdentifiedAs)
	line(&b, "Hoax source", d.HoaxSource)
	line(&b, "Status notes", d.StatusNotes)
	if d.Tier() == 1 {
		b.WriteString("Evidence tier: 1 (primary record: a chain of custody and a test with a report)\n")
	} else {
		b.WriteString("Evidence tier: not tier 1 (needs a chain of custody and a test with a report)\n")
	}
	if len(d.Chain) == 0 {
		b.WriteString("Chain of custody: none recorded\n")
	} else {
		b.WriteString("Chain of custody:\n")
		for _, c := range d.Chain {
			b.WriteString("- " + strings.Join(nonEmpty(ds(c.OnDate), c.Action), " "))
			if c.From != nil {
				b.WriteString(" from " + *c.From)
			}
			if c.To != nil {
				b.WriteString(" to " + *c.To)
			}
			if c.Note != "" {
				b.WriteString(": " + c.Note)
			}
			b.WriteString(docRef(c.DocumentID, c.DocTitle, c.PageIdx) + "\n")
		}
	}
	if len(d.Tested) == 0 {
		b.WriteString("Tests: none recorded\n")
	} else {
		b.WriteString("Tests:\n")
		for _, t := range d.Tested {
			b.WriteString("- " + strings.Join(nonEmpty(ds(t.TestedOn), t.Lab, t.Method), " "))
			if t.Result != "" {
				b.WriteString(": " + t.Result)
			}
			if t.IdentifiedAs != nil {
				b.WriteString(" (identified as " + *t.IdentifiedAs + ")")
			}
			if t.PublishedRef != nil {
				b.WriteString("; published: " + *t.PublishedRef)
			}
			b.WriteString(docRef(t.DocumentID, t.DocTitle, t.PageIdx) + "\n")
		}
	}
	for _, s := range d.Docs {
		fmt.Fprintf(&b, "Document: doc %d %q%s", s.DocumentID, s.DocTitle, pageNo(s.PageIdx))
		if s.Note != "" {
			b.WriteString(": " + s.Note)
		}
		b.WriteString("\n")
	}
	for _, r := range d.Linked {
		fmt.Fprintf(&b, "Report: sighting %d: %s\n", r.SightingID, strings.Join(nonEmpty(ds(r.Date), cut(r.Summary, 140)), " "))
	}
	fmt.Fprintf(&b, "Entry by: %s", d.CreatedBy)
	return agent.Truncate(b.String(), 12000), nil
}

func evAdd(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	step := a.Str("step", "item")
	itemID, err := a.Int("item_id", 0)
	if err != nil {
		return "", err
	}
	by := byName(call)
	docID, err := optInt(a, "document_id")
	if err != nil {
		return "", err
	}
	page, err := pageIdx(a)
	if err != nil {
		return "", err
	}
	if docID != nil {
		var ok bool
		env.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM documents WHERE id=$1)", *docID).Scan(&ok)
		if !ok {
			return "", agent.Errorf("no document %d in the library", *docID)
		}
	}
	var item *reg.EvidenceDetail
	if itemID != 0 {
		if item, err = reg.GetEvidence(ctx, env.DB, int64(itemID)); err != nil {
			return "", err
		}
		if item == nil {
			return "", agent.Errorf("no evidence item %d", itemID)
		}
	} else if step != "item" {
		return "", agent.Errorf("step '%s' needs the item_id it adds to", step)
	}
	switch step {
	case "item":
		e := reg.EvidenceItem{}
		if item != nil {
			e = item.EvidenceItem
		}
		set := func(k string, p **string) {
			if a.Has(k) {
				*p = optStr(a, k)
			}
		}
		if a.Has("title") {
			e.Title = a.Str("title", "")
		}
		if a.Has("description") {
			e.Description = a.Str("description", "")
		}
		if a.Has("kind") {
			e.Kind = a.Str("kind", "")
		}
		if a.Has("status") {
			e.Status = a.Str("status", "")
		}
		if a.Has("date_uncertain") {
			e.CollectedUncertain = a.Bool("date_uncertain", false)
		}
		if a.Has("collected_on") {
			e.CollectedOn, e.CollectedYear = optStr(a, "collected_on"), nil
		}
		set("place", &e.Place)
		set("collected_by", &e.CollectedBy)
		set("held_by", &e.HeldBy)
		set("catalogue_no", &e.CatalogueNo)
		set("measurements", &e.Measurements)
		set("dermal_ridges", &e.DermalRidges)
		set("identified_as", &e.IdentifiedAs)
		set("hoax_source", &e.HoaxSource)
		set("status_notes", &e.StatusNotes)
		for k, p := range map[string]**float64{"length_cm": &e.LengthCM, "width_cm": &e.WidthCM} {
			if a.Has(k) {
				if *p, err = optFloat(a, k); err != nil {
					return "", err
				}
			}
		}
		if ref := a.Str("creature", ""); ref != "" {
			c, err := find(ctx, env, ref)
			if err != nil {
				return "", err
			}
			e.CreatureID = &c.ID
		}
		if item == nil {
			e.CreatedBy = by
			if err := reg.InsertEvidence(ctx, env.DB, &e); err != nil {
				return "", agent.Errorf("%s", err.Error())
			}
		} else if err := reg.UpdateEvidence(ctx, env.DB, &e); err != nil {
			return "", agent.Errorf("%s", err.Error())
		}
		var extra []string
		if docID != nil {
			if _, err := reg.AddItemSource(ctx, env.DB, e.ID, *docID, page, a.Str("note", ""), by); err != nil {
				return "", err
			}
			extra = append(extra, fmt.Sprintf("attached doc %d", *docID))
		}
		if sid, _ := a.Int("sighting_id", 0); sid != 0 {
			if err := linkReport(ctx, env, e.ID, int64(sid)); err != nil {
				return "", err
			}
			extra = append(extra, fmt.Sprintf("linked sighting %d", sid))
		}
		verb := "Added"
		if item != nil {
			verb = "Updated"
		}
		out := fmt.Sprintf("%s evidence item #%d %s [%s; %s].", verb, e.ID, e.Title, e.Kind, e.Status)
		if len(extra) > 0 {
			out += " Also " + strings.Join(extra, ", ") + "."
		}
		return out, nil
	case "custody":
		c := reg.Custody{Action: a.Str("custody_action", ""), OnDate: optStr(a, "date"), From: optStr(a, "from"),
			To: optStr(a, "to"), Note: a.Str("note", ""), DocumentID: docID, PageIdx: page, CreatedBy: by}
		if _, err := reg.AddCustody(ctx, env.DB, item.ID, c); err != nil {
			return "", agent.Errorf("%s", err.Error())
		}
		if c.Action == "" {
			c.Action = "transferred"
		}
		if c.To != nil && (c.Action == "collected" || c.Action == "transferred" || c.Action == "returned") {
			// the item is now where the last hand-over put it
			env.DB.Exec(ctx, "UPDATE evidence_items SET held_by=$2, updated_at=now() WHERE id=$1", item.ID, *c.To)
		}
		return fmt.Sprintf("Added a custody step to #%d %s: %s.", item.ID, item.Title,
			strings.Join(nonEmpty(ds(c.OnDate), c.Action), " ")), nil
	case "test":
		t := reg.LabTest{Lab: a.Str("lab", ""), Method: a.Str("method", ""), TestedOn: optStr(a, "date"),
			Result: a.Str("result", ""), IdentifiedAs: optStr(a, "identified_as"), PublishedRef: optStr(a, "published_ref"),
			DocumentID: docID, PageIdx: page, CreatedBy: by}
		if _, err := reg.AddTest(ctx, env.DB, item.ID, t); err != nil {
			return "", agent.Errorf("%s", err.Error())
		}
		return fmt.Sprintf("Added a test to #%d %s: %s. The item's status is still %s: change it with step='item' if "+
			"the result settles it.", item.ID, item.Title, strings.Join(nonEmpty(t.Lab, t.Method), " "), item.Status), nil
	case "document":
		if docID == nil {
			return "", agent.Errorf("step 'document' needs document_id")
		}
		if _, err := reg.AddItemSource(ctx, env.DB, item.ID, *docID, page, a.Str("note", ""), by); err != nil {
			return "", err
		}
		return fmt.Sprintf("Attached doc %d%s to #%d %s.", *docID, pageNo(page), item.ID, item.Title), nil
	case "report":
		sid, err := a.Int("sighting_id", 0)
		if err != nil || sid == 0 {
			return "", agent.Errorf("step 'report' needs sighting_id")
		}
		if err := linkReport(ctx, env, item.ID, int64(sid)); err != nil {
			return "", err
		}
		return fmt.Sprintf("Linked sighting %d to #%d %s.", sid, item.ID, item.Title), nil
	}
	return "", agent.Errorf("unknown step '%s' (one of: item, custody, test, document, report)", step)
}

func linkReport(ctx context.Context, env *agent.NativeEnv, itemID, sid int64) error {
	var ok bool
	env.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM sightings WHERE id=$1)", sid).Scan(&ok)
	if !ok {
		return agent.Errorf("no sighting %d", sid)
	}
	_, err := reg.LinkEvidenceReport(ctx, env.DB, itemID, sid)
	return err
}

func trSearch(ctx context.Context, env *agent.NativeEnv, _ agent.Call, a agent.Args) (string, error) {
	limit, err := a.Int("limit", 25)
	if err != nil {
		return "", err
	}
	if limit <= 0 {
		limit = 25
	}
	f := reg.TraditionFilter{Q: a.Str("query", ""), People: a.Str("people", ""), Region: a.Str("region", ""),
		Language: a.Str("language", ""), Limit: limit + 1}
	var c *reg.Creature
	if ref := a.Str("creature", ""); ref != "" {
		if c, err = find(ctx, env, ref); err != nil {
			return "", err
		}
		f.CreatureID = c.ID
	}
	list, err := reg.ListTraditions(ctx, env.DB, f)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if len(list) == 0 {
		b.WriteString("No tradition in the folklore layer matches.\n")
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	for _, t := range list {
		fmt.Fprintf(&b, "#%d %s tradition", t.ID, t.People)
		if t.CreatureName != "" {
			b.WriteString(" of " + t.CreatureName)
		}
		fmt.Fprintf(&b, " [%s]", t.Tier)
		if len(t.Names) > 0 {
			b.WriteString(" names: " + strings.Join(t.Names, ", "))
		}
		var where []string
		for _, s := range []string{t.Region, t.Language} {
			if s != "" {
				where = append(where, s)
			}
		}
		if len(where) > 0 {
			b.WriteString(" (" + strings.Join(where, "; ") + ")")
		}
		if t.Recorded != nil {
			b.WriteString("; first recorded " + *t.Recorded)
			if t.RecordedUncertain {
				b.WriteString(" (uncertain)")
			}
		}
		b.WriteString("\n")
		if t.Summary != "" {
			b.WriteString("   " + t.Summary + "\n")
		}
		if t.IdentificationNote != nil {
			b.WriteString("   Identification: " + *t.IdentificationNote + "\n")
		}
		if t.SourceTexts != "" {
			b.WriteString("   Recorded in: " + t.SourceTexts + docRef(t.DocumentID, t.DocTitle, t.PageIdx) + "\n")
		}
	}
	if more {
		b.WriteString("(more match: narrow the search or raise limit)\n")
	}
	if a.Bool("timeline", false) {
		if c == nil {
			return "", agent.Errorf("timeline needs a creature")
		}
		st, err := clijobs.CreatureStory(ctx, env.DB, c.ID)
		if err != nil {
			return "", err
		}
		b.WriteString("\n" + clijobs.DescribeStory(c, st, 60))
	}
	return agent.Truncate(strings.TrimRight(b.String(), "\n"), 14000), nil
}

func trAdd(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	c, err := find(ctx, env, a.Str("creature", ""))
	if err != nil {
		return "", err
	}
	docID, err := optInt(a, "document_id")
	if err != nil {
		return "", err
	}
	page, err := pageIdx(a)
	if err != nil {
		return "", err
	}
	if docID != nil {
		var ok bool
		env.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM documents WHERE id=$1)", *docID).Scan(&ok)
		if !ok {
			return "", agent.Errorf("no document %d in the library", *docID)
		}
	}
	t := reg.Tradition{CreatureID: &c.ID, People: a.Str("people", ""), Region: a.Str("region", ""),
		Language: a.Str("language", ""), Names: a.StrList("names"), Summary: a.Str("summary", ""),
		IdentificationNote: optStr(a, "identification_note"), SourceTexts: a.Str("source_texts", ""), DocumentID: docID,
		PageIdx: page, Recorded: optStr(a, "recorded"), RecordedUncertain: a.Bool("recorded_uncertain", false),
		Tier: a.Str("tier", ""), CreatedBy: byName(call)}
	if err := reg.InsertTradition(ctx, env.DB, &t); err != nil {
		return "", agent.Errorf("%s", err.Error())
	}
	return fmt.Sprintf("Added tradition #%d: %s tradition of %s (#%d) [%s].", t.ID, t.People, c.Name, c.ID, t.Tier), nil
}
