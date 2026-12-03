// Package placefind serves the "Fix the place" dialog: it looks a place up on OpenStreetMap's Nominatim and
// returns the first few matches for a person to choose from, and it works out an incident's position from its
// reports' positions (Centre, which the events job uses too).
//
// Nominatim's usage policy allows one request a second with an identifying User-Agent and no contact details
// unless the user sets DIXIE_CONTACT; Search keeps to both.
package placefind

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// URL is Nominatim's search endpoint; tests point it at a fake server.
var URL = "https://nominatim.openstreetmap.org/search"

// Hit is one match.
type Hit struct {
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	Label string  `json:"label"`
	Kind  string  `json:"kind"` // OpenStreetMap's category and type, such as "place/town" or "leisure/park"
}

var (
	mu   sync.Mutex
	last time.Time
	// Client is the HTTP client Search uses.
	Client = &http.Client{Timeout: 20 * time.Second}
)

func userAgent() string {
	ua := "Dixie-InvisibleCollege/1.0 (research workbench"
	if c := strings.TrimSpace(os.Getenv("DIXIE_CONTACT")); c != "" {
		ua += "; " + c
	}
	return ua + ")"
}

// Search returns up to limit matches for q, most relevant first.
func Search(ctx context.Context, q string, limit int) ([]Hit, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 10 {
		limit = 6
	}
	mu.Lock()
	if wait := 1100*time.Millisecond - time.Since(last); wait > 0 {
		time.Sleep(wait)
	}
	last = time.Now()
	mu.Unlock()
	v := url.Values{"q": {q}, "format": {"jsonv2"}, "limit": {strconv.Itoa(limit)}, "accept-language": {"en"}}
	req, err := http.NewRequestWithContext(ctx, "GET", URL+"?"+v.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent())
	resp, err := Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("OpenStreetMap couldn't be reached: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("OpenStreetMap answered %d; try again in a minute", resp.StatusCode)
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("OpenStreetMap sent an answer that isn't JSON")
	}
	var out []Hit
	for _, r := range rows {
		str := func(k string) string { s, _ := r[k].(string); return s }
		la, err1 := strconv.ParseFloat(str("lat"), 64)
		lo, err2 := strconv.ParseFloat(str("lon"), 64)
		if err1 != nil || err2 != nil {
			continue
		}
		cat := str("category")
		if cat == "" {
			cat = str("class")
		}
		kind := cat
		if t := str("type"); t != "" {
			kind += "/" + t
		}
		out = append(out, Hit{Lat: la, Lon: lo, Label: str("display_name"), Kind: kind})
	}
	return out, nil
}

// KmBetween is the great-circle distance.
func KmBetween(lat1, lon1, lat2, lon2 float64) float64 {
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	p1, p2 := rad(lat1), rad(lat2)
	dp, dl := p2-p1, rad(lon2-lon1)
	h := math.Pow(math.Sin(dp/2), 2) + math.Cos(p1)*math.Cos(p2)*math.Pow(math.Sin(dl/2), 2)
	return 6371 * 2 * math.Asin(math.Sqrt(h))
}

// Centre is where most of the points agree: the point with the most others within 75 km (the first such point
// on a tie), and the mean of it and those neighbours. A plain mean let one badly placed report pull an incident
// hundreds of kilometres away.
func Centre(lats, lons []float64) (float64, float64, bool) {
	if len(lats) == 0 || len(lats) != len(lons) {
		return 0, 0, false
	}
	best, bestN := 0, -1
	for i := range lats {
		n := 0
		for j := range lats {
			if KmBetween(lats[i], lons[i], lats[j], lons[j]) <= 75 {
				n++
			}
		}
		if n > bestN {
			best, bestN = i, n
		}
	}
	var sl, so float64
	k := 0
	for j := range lats {
		if KmBetween(lats[best], lons[best], lats[j], lons[j]) <= 75 {
			sl += lats[j]
			so += lons[j]
			k++
		}
	}
	return sl / float64(k), so / float64(k), true
}

// ParseCoords reads "46.85, -121.76", "46.85 -121.76" or "46.85N 121.76W" (decimal degrees).
func ParseCoords(s string) (float64, float64, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	f := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' || r == '\t' })
	if len(f) != 2 {
		return 0, 0, false
	}
	num := func(x string, pos, neg byte) (float64, bool) {
		x = strings.TrimSuffix(x, "°")
		sign := 1.0
		if n := len(x); n > 0 && (x[n-1] == pos || x[n-1] == neg) {
			if x[n-1] == neg {
				sign = -1
			}
			x = strings.TrimSuffix(x[:n-1], "°")
		}
		v, err := strconv.ParseFloat(x, 64)
		return v * sign, err == nil
	}
	la, ok1 := num(f[0], 'N', 'S')
	lo, ok2 := num(f[1], 'E', 'W')
	if !ok1 || !ok2 || la < -90 || la > 90 || lo < -180 || lo > 180 {
		return 0, 0, false
	}
	return la, lo, true
}
