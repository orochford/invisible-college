// Package gbif asks GBIF's public API (api.gbif.org, no account needed for searches) which species have
// occurrence records near a place: the occurrence search's facet counts by species and by dataset, within a
// distance of a point and optionally in some months, plus the taxonomy (species match, species detail) and the
// datasets' titles and licences. Every request goes through geo.Fetcher: the honest User-Agent, a pause between
// requests (one a second by default) and a bounded disk cache, so a report checked twice asks GBIF once.
//
// The counts are what GBIF has, not what lives there: sampling is uneven (roads, towns, keen recorders), and a
// species with no records nearby may still be present. Pages say so.
package gbif

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"dixie/internal/geo"
)

// API is the base of the public API (tests point it at httptest).
var API = "https://api.gbif.org/v1"

// Portal is the base of the website's search page, for citations and links.
var Portal = "https://www.gbif.org"

// Cache ages: occurrence counts change as datasets are published; taxonomy and dataset metadata rarely.
const (
	countsAge = 90 * 24 * time.Hour
	metaAge   = 365 * 24 * time.Hour
	maxBody   = 4 << 20
)

// Client is the API with a fetcher.
type Client struct {
	F *geo.Fetcher
}

func (c *Client) get(ctx context.Context, path string, q url.Values, age time.Duration, out any) (string, error) {
	u := API + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	b, err := c.F.Get(ctx, u, age, maxBody)
	if err != nil {
		return u, err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return u, fmt.Errorf("GBIF %s: %w", path, err)
	}
	return u, nil
}

// Taxon is a backbone taxon.
type Taxon struct {
	Key        int64  `json:"key"`
	Name       string `json:"canonicalName"`
	Scientific string `json:"scientificName"`
	Rank       string `json:"rank"`
	Vernacular string `json:"vernacularName"`
	Class      string `json:"class"`
	Order      string `json:"order"`
	Family     string `json:"family"`
	Genus      string `json:"genus"`
}

// Match is the backbone taxon of a scientific name in the animal kingdom (an exact match only: a fuzzy match, or
// a higher rank than the name asked for, is not the taxon the table meant, and is reported as no match).
func (c *Client) Match(ctx context.Context, name string) (*Taxon, error) {
	var m struct {
		UsageKey    int64  `json:"usageKey"`
		Canonical   string `json:"canonicalName"`
		Scientific  string `json:"scientificName"`
		Rank        string `json:"rank"`
		MatchType   string `json:"matchType"`
		Class       string `json:"class"`
		Kingdom     string `json:"kingdom"`
		Status      string `json:"status"`
		AcceptedKey int64  `json:"acceptedUsageKey"`
	}
	if _, err := c.get(ctx, "/species/match", url.Values{"name": {name}, "kingdom": {"Animalia"}, "strict": {"true"}}, metaAge, &m); err != nil {
		return nil, err
	}
	// a genus or family asked for by its own name comes back as HIGHERRANK with that name: the taxon meant
	exact := m.MatchType == "EXACT" || (m.MatchType == "HIGHERRANK" && strings.EqualFold(m.Canonical, strings.TrimSpace(name)))
	if !exact || m.UsageKey == 0 || (m.Kingdom != "" && m.Kingdom != "Animalia") {
		return nil, nil
	}
	key := m.UsageKey
	if m.AcceptedKey != 0 { // a synonym: count the accepted taxon's records
		key = m.AcceptedKey
	}
	return &Taxon{Key: key, Name: m.Canonical, Scientific: m.Scientific, Rank: m.Rank, Class: m.Class}, nil
}

// Species is a taxon's detail (names, rank, higher taxa).
func (c *Client) Species(ctx context.Context, key int64) (*Taxon, error) {
	var t Taxon
	if _, err := c.get(ctx, "/species/"+strconv.FormatInt(key, 10), nil, metaAge, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// Dataset is a dataset's title and licence.
type Dataset struct {
	Key     string `json:"key"`
	Title   string `json:"title"`
	License string `json:"license"`
	// Records is how many of the counted records came from it (set by the caller)
	Records int64 `json:"records,omitempty"`
}

// LicenceName turns GBIF's licence URL into its short name ("CC BY 4.0").
func LicenceName(u string) string {
	l := strings.ToLower(u)
	switch {
	case strings.Contains(l, "publicdomain/zero"), strings.Contains(l, "cc0"):
		return "CC0 1.0"
	case strings.Contains(l, "by-nc"):
		return "CC BY-NC 4.0"
	case strings.Contains(l, "licenses/by/"), strings.HasSuffix(l, "cc_by_4_0"):
		return "CC BY 4.0"
	case u == "":
		return "not stated"
	}
	return u
}

// DatasetInfo is a dataset's title and licence.
func (c *Client) DatasetInfo(ctx context.Context, key string) (*Dataset, error) {
	var d Dataset
	if _, err := c.get(ctx, "/dataset/"+url.PathEscape(key), nil, metaAge, &d); err != nil {
		return nil, err
	}
	d.Key = key
	return &d, nil
}

// Query is one occurrence count: records of these taxa within RadiusKM of a point, in these months (none: all).
type Query struct {
	Taxa     []int64
	Lat, Lon float64
	RadiusKM float64
	Months   []int
}

// Counts are the facet counts of one query.
type Counts struct {
	Total     int64
	BySpecies map[int64]int64
	ByDataset map[string]int64
	URL       string // the API request (cached by it)
	Portal    string // the same search on gbif.org, for the citation
}

func (q Query) values() url.Values {
	v := url.Values{}
	v.Set("geoDistance", fmt.Sprintf("%.5f,%.5f,%skm", q.Lat, q.Lon, strconv.FormatFloat(q.RadiusKM, 'f', -1, 64)))
	taxa := append([]int64{}, q.Taxa...)
	sort.Slice(taxa, func(i, j int) bool { return taxa[i] < taxa[j] })
	for _, t := range taxa {
		v.Add("taxonKey", strconv.FormatInt(t, 10))
	}
	months := append([]int{}, q.Months...)
	sort.Ints(months)
	for _, m := range months {
		v.Add("month", strconv.Itoa(m))
	}
	v.Set("hasCoordinate", "true")
	v.Set("hasGeospatialIssue", "false")
	v.Set("occurrenceStatus", "PRESENT")
	return v
}

// PortalURL is the query as a gbif.org occurrence search link.
func (q Query) PortalURL() string {
	v := url.Values{}
	v.Set("geo_distance", fmt.Sprintf("%.5f,%.5f,%skm", q.Lat, q.Lon, strconv.FormatFloat(q.RadiusKM, 'f', -1, 64)))
	taxa := append([]int64{}, q.Taxa...)
	sort.Slice(taxa, func(i, j int) bool { return taxa[i] < taxa[j] })
	for _, t := range taxa {
		v.Add("taxon_key", strconv.FormatInt(t, 10))
	}
	months := append([]int{}, q.Months...)
	sort.Ints(months)
	for _, m := range months {
		v.Add("month", strconv.Itoa(m))
	}
	v.Set("occurrence_status", "present")
	return Portal + "/occurrence/search?" + v.Encode()
}

// Count runs one query: the record count, and the counts by species and by dataset.
func (c *Client) Count(ctx context.Context, q Query) (*Counts, error) {
	if len(q.Taxa) == 0 {
		return nil, errors.New("gbif: no taxa to count")
	}
	v := q.values()
	v.Set("limit", "0")
	v.Add("facet", "speciesKey")
	v.Add("facet", "datasetKey")
	v.Set("facetLimit", "300")
	v.Set("facetMincount", "1")
	var r struct {
		Count  int64 `json:"count"`
		Facets []struct {
			Field  string `json:"field"`
			Counts []struct {
				Name  string `json:"name"`
				Count int64  `json:"count"`
			} `json:"counts"`
		} `json:"facets"`
	}
	u, err := c.get(ctx, "/occurrence/search", v, countsAge, &r)
	if err != nil {
		return nil, err
	}
	out := &Counts{Total: r.Count, BySpecies: map[int64]int64{}, ByDataset: map[string]int64{}, URL: u, Portal: q.PortalURL()}
	for _, f := range r.Facets {
		for _, x := range f.Counts {
			switch f.Field {
			case "SPECIES_KEY":
				if k, err := strconv.ParseInt(x.Name, 10, 64); err == nil {
					out.BySpecies[k] = x.Count
				}
			case "DATASET_KEY":
				out.ByDataset[x.Name] = x.Count
			}
		}
	}
	return out, nil
}

// Citation is the citation GBIF asks for when occurrence search results are used without a download: the
// search, with the date it was run. (A download, which needs an account, gives a DOI to cite instead.)
func Citation(at time.Time, portalURL string) string {
	return fmt.Sprintf("GBIF.org (%s) GBIF Occurrence Search %s", at.UTC().Format("2 January 2006"), portalURL)
}
