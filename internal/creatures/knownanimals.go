package creatures

// The known-animal check (phase 2): for a report with a place, the known animals (and other things) that reports
// of its creature category are often found to be, weighted by GBIF's occurrence records near the place and in
// the season. The result is a list of possible misidentifications for the curator and the naturalist to start
// from, never a verdict: a report keeps its outcome, and nothing here changes it.

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"dixie/internal/gbif"
)

//go:embed lookalikes.json
var lookalikesJSON []byte

// LookAlike is one row of the look-alike table.
type LookAlike struct {
	Taxon  string  `json:"taxon,omitempty"` // a scientific name (species, genus or family), counted in GBIF
	Label  string  `json:"label,omitempty"` // or a thing that is not a taxon
	Kind   string  `json:"kind,omitempty"`  // for a label: human, object, captive
	Common string  `json:"common,omitempty"`
	Prior  float64 `json:"prior"`
	Wide   bool    `json:"wide,omitempty"`
	Why    string  `json:"why"`
}

// LookAlikeTable is the table, by creature category.
type LookAlikeTable struct {
	Version    int                    `json:"version"`
	About      string                 `json:"about"`
	Categories map[string][]LookAlike `json:"categories"`
}

// LookAlikes is the shipped table (lookalikes.json).
func LookAlikes() LookAlikeTable {
	var t LookAlikeTable
	if err := json.Unmarshal(lookalikesJSON, &t); err != nil {
		panic("creatures: lookalikes.json: " + err.Error())
	}
	return t
}

var categoryWords = []struct {
	re  *regexp.Regexp
	cat string
}{
	{regexp.MustCompile(`\b(ape|apeman|ape-man|biped|bigfoot|sasquatch|yeti|yowie|hairy (man|figure|creature)|wild ?man|hominid|skunk ape)\b`), "hominid"},
	{regexp.MustCompile(`\b(lake|loch|sea|river) (monster|serpent|creature)|\b(serpent|sea monster|plesiosaur|hump)`), "lake/sea monster"},
	{regexp.MustCompile(`\b(cat|panther|puma|cougar|lion|leopard|lynx|jaguar)s?\b`), "feline"},
	{regexp.MustCompile(`\b(dog|wolf|wolves|canid|coyote|fox|hound|thylacine|dogman)s?\b`), "canid"},
	{regexp.MustCompile(`\b(bird|winged|wings|flying|flew|pterodactyl|pterosaur|moth ?man|owl)s?\b`), "flying"},
	{regexp.MustCompile(`\b(lizard|dinosaur|reptile|snake|crocodile|dragon)s?\b`), "reptile"},
}

// CategoryOf guesses a category from how a report names its animal ("large black cat": feline). "" when the
// words say nothing.
func CategoryOf(text string) string {
	t := strings.ToLower(text)
	for _, w := range categoryWords {
		if w.re.MatchString(t) {
			return w.cat
		}
	}
	return ""
}

// Months is the report's month and its neighbours (month ±1), from an ISO-style date; nil when it has none.
func Months(date string) []int {
	if len(date) < 7 || date[4] != '-' {
		return nil
	}
	var m int
	if _, err := fmt.Sscanf(date[5:7], "%d", &m); err != nil || m < 1 || m > 12 {
		return nil
	}
	return []int{(m+10)%12 + 1, m, m%12 + 1}
}

// Candidate is one possible misidentification of a report.
type Candidate struct {
	TaxonKey   *int64   `json:"taxon_key,omitempty"`
	Name       string   `json:"name"`
	Common     string   `json:"common,omitempty"`
	Category   string   `json:"category"`
	Score      float64  `json:"score"`
	Basis      string   `json:"basis"` // gbif, table
	Kind       string   `json:"kind,omitempty"`
	Records    *int64   `json:"n_records,omitempty"` // in the season (nil: no month, or counted in the wide ring only)
	RecordsAll *int64   `json:"n_records_year,omitempty"`
	NearestKM  *float64 `json:"nearest_km,omitempty"`
	RadiusKM   float64  `json:"radius_km,omitempty"`
	InRange    *bool    `json:"in_range,omitempty"`
	Why        string   `json:"why"`
}

// CheckInput is one report to check.
type CheckInput struct {
	SightingID int64
	Lat, Lon   float64
	Categories []string
	Months     []int
	RadiusKM   float64 // default 50
	NearKM     float64 // the inner ring (default 5)
	MaxTaxa    int     // candidates per taxon row's species, best first (default 3)
}

// CheckResult is the candidates and what they rest on.
type CheckResult struct {
	Candidates []Candidate
	Datasets   []gbif.Dataset
	Licences   map[string]int64
	Citation   string
	Requests   []string // the API requests behind it
}

// nearFactor weighs a candidate by how close its nearest record is.
func nearFactor(nearestKM, radiusKM float64) float64 {
	switch {
	case nearestKM <= 5:
		return 1
	case nearestKM <= 15:
		return 0.85
	case nearestKM <= radiusKM:
		return 0.7
	}
	return 0.5
}

// recordWeight grows with the records near the place, saturating at a few hundred.
func recordWeight(n int64) float64 { return math.Min(1, math.Log10(1+float64(n))/math.Log10(201)) }

// Score is a GBIF candidate's weight: the table's prior, scaled by the records found and how near they are.
func Score(prior float64, records int64, nearestKM, radiusKM float64) float64 {
	return math.Round(1000*prior*(0.35+0.65*recordWeight(records))*nearFactor(nearestKM, radiusKM)) / 1000
}

// tableScore is the weight of a row that is not checked against records.
func tableScore(prior float64) float64 { return math.Round(1000*prior*0.5) / 1000 }

// Check runs the check for one report against GBIF (through the client's cache and pause).
func Check(ctx context.Context, c *gbif.Client, tbl LookAlikeTable, in CheckInput, now time.Time) (*CheckResult, error) {
	if in.RadiusKM <= 0 {
		in.RadiusKM = 50
	}
	if in.NearKM <= 0 {
		in.NearKM = 5
	}
	if in.MaxTaxa <= 0 {
		in.MaxTaxa = 3
	}
	res := &CheckResult{Licences: map[string]int64{}}
	type row struct {
		la    LookAlike
		cat   string
		taxon *gbif.Taxon
	}
	var rows []row
	seenTaxon := map[string]bool{}
	for _, cat := range in.Categories {
		for _, la := range tbl.Categories[cat] {
			if la.Taxon == "" {
				res.Candidates = append(res.Candidates, Candidate{Name: la.Label, Category: cat, Score: tableScore(la.Prior),
					Basis: "table", Kind: la.Kind, Why: la.Why})
				continue
			}
			if seenTaxon[la.Taxon] {
				continue
			}
			seenTaxon[la.Taxon] = true
			t, err := c.Match(ctx, la.Taxon)
			if err != nil {
				return nil, fmt.Errorf("GBIF species match %s: %w", la.Taxon, err)
			}
			if t == nil { // not in the backbone as written: the table needs fixing; say so in the list
				res.Candidates = append(res.Candidates, Candidate{Name: la.Taxon, Common: la.Common, Category: cat,
					Score: tableScore(la.Prior), Basis: "table", Why: la.Why + " (GBIF has no exact match for this name)"})
				continue
			}
			rows = append(rows, row{la, cat, t})
		}
	}
	if len(rows) > 0 {
		var all, wide []int64
		for _, r := range rows {
			all = append(all, r.taxon.Key)
			if r.la.Wide {
				wide = append(wide, r.taxon.Key)
			}
		}
		q := gbif.Query{Taxa: all, Lat: in.Lat, Lon: in.Lon, RadiusKM: in.RadiusKM}
		year, err := c.Count(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("GBIF occurrence counts: %w", err)
		}
		res.Requests = append(res.Requests, year.URL)
		season := year
		if len(in.Months) > 0 {
			qs := q
			qs.Months = in.Months
			if season, err = c.Count(ctx, qs); err != nil {
				return nil, fmt.Errorf("GBIF occurrence counts: %w", err)
			}
			res.Requests = append(res.Requests, season.URL)
		}
		qn := q
		qn.RadiusKM = in.NearKM
		near, err := c.Count(ctx, qn)
		if err != nil {
			return nil, fmt.Errorf("GBIF occurrence counts: %w", err)
		}
		res.Requests = append(res.Requests, near.URL)
		mid := &gbif.Counts{BySpecies: map[int64]int64{}}
		if in.RadiusKM > 15 && in.NearKM < 15 {
			qm := q
			qm.RadiusKM = 15
			if mid, err = c.Count(ctx, qm); err != nil {
				return nil, fmt.Errorf("GBIF occurrence counts: %w", err)
			}
			res.Requests = append(res.Requests, mid.URL)
		}
		far := &gbif.Counts{BySpecies: map[int64]int64{}}
		if len(wide) > 0 {
			qw := gbif.Query{Taxa: wide, Lat: in.Lat, Lon: in.Lon, RadiusKM: 2 * in.RadiusKM}
			if far, err = c.Count(ctx, qw); err != nil {
				return nil, fmt.Errorf("GBIF occurrence counts: %w", err)
			}
			res.Requests = append(res.Requests, far.URL)
		}
		// the species counted, each under the table row whose taxon holds it
		byRow := map[int][]int64{}
		names := map[int64]*gbif.Taxon{}
		counted := map[int64]bool{}
		for k := range year.BySpecies {
			counted[k] = true
		}
		for k := range far.BySpecies {
			counted[k] = true
		}
		keys := make([]int64, 0, len(counted))
		for k := range counted {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		for _, k := range keys {
			sp, err := c.Species(ctx, k)
			if err != nil {
				return nil, fmt.Errorf("GBIF species %d: %w", k, err)
			}
			names[k] = sp
			for i, r := range rows {
				if r.taxon.Key == k || taxonHolds(r.taxon, sp) {
					byRow[i] = append(byRow[i], k)
					break
				}
			}
		}
		for i, r := range rows {
			ks := byRow[i]
			sort.Slice(ks, func(a, b int) bool {
				ya, yb := year.BySpecies[ks[a]]+far.BySpecies[ks[a]], year.BySpecies[ks[b]]+far.BySpecies[ks[b]]
				if ya != yb {
					return ya > yb
				}
				return ks[a] < ks[b]
			})
			if len(ks) > in.MaxTaxa {
				ks = ks[:in.MaxTaxa]
			}
			for _, k := range ks {
				sp := names[k]
				n, nAll := season.BySpecies[k], year.BySpecies[k]
				radius := in.RadiusKM
				nearest := in.RadiusKM
				switch {
				case near.BySpecies[k] > 0:
					nearest = in.NearKM
				case mid.BySpecies[k] > 0:
					nearest = 15
				}
				seasonal := len(in.Months) > 0
				if nAll == 0 && far.BySpecies[k] > 0 { // only in the wider ring, counted in any month
					nearest, radius = 2*in.RadiusKM, 2*in.RadiusKM
					n, nAll, seasonal = far.BySpecies[k], far.BySpecies[k], false
				}
				if nAll == 0 {
					continue
				}
				key := k
				common := sp.Vernacular
				if common == "" || r.taxon.Key == k {
					common = r.la.Common
				}
				name := sp.Name
				if name == "" {
					name = sp.Scientific
				}
				na, ne := nAll, nearest
				var inSeason *int64 // nil: no season to count in (no month, or only the wide ring)
				if seasonal {
					nn := n
					inSeason = &nn
				}
				res.Candidates = append(res.Candidates, Candidate{TaxonKey: &key, Name: name, Common: common, Category: r.cat,
					Score: Score(r.la.Prior, n, nearest, in.RadiusKM), Basis: "gbif", Records: inSeason, RecordsAll: &na,
					NearestKM: &ne, RadiusKM: radius, Why: r.la.Why})
			}
		}
		// the datasets behind the counts, with their licences
		ds := map[string]int64{}
		for k, n := range year.ByDataset {
			ds[k] += n
		}
		for k, n := range far.ByDataset {
			if _, ok := year.ByDataset[k]; !ok {
				ds[k] += n
			}
		}
		dkeys := make([]string, 0, len(ds))
		for k := range ds {
			dkeys = append(dkeys, k)
		}
		sort.Slice(dkeys, func(i, j int) bool {
			if ds[dkeys[i]] != ds[dkeys[j]] {
				return ds[dkeys[i]] > ds[dkeys[j]]
			}
			return dkeys[i] < dkeys[j]
		})
		for i, k := range dkeys {
			d := &gbif.Dataset{Key: k}
			if i < 10 { // the 10 largest are named; the rest count under their licence as "not looked up"
				if d, err = c.DatasetInfo(ctx, k); err != nil {
					return nil, fmt.Errorf("GBIF dataset %s: %w", k, err)
				}
			}
			d.Records = ds[k]
			res.Datasets = append(res.Datasets, *d)
			lic := gbif.LicenceName(d.License)
			if i >= 10 {
				lic = "not looked up"
			}
			res.Licences[lic] += ds[k]
		}
		res.Citation = gbif.Citation(now, year.Portal)
	}
	sort.SliceStable(res.Candidates, func(i, j int) bool { return res.Candidates[i].Score > res.Candidates[j].Score })
	return res, nil
}

// taxonHolds reports whether species sp lies inside the table's (higher) taxon t.
func taxonHolds(t, sp *gbif.Taxon) bool {
	n := t.Name
	if n == "" {
		return false
	}
	switch strings.ToUpper(t.Rank) {
	case "GENUS":
		return sp.Genus == n
	case "FAMILY":
		return sp.Family == n
	case "ORDER":
		return sp.Order == n
	case "CLASS":
		return sp.Class == n
	}
	return sp.Name == n
}
