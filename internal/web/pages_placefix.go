package web

// Fixing a report's place by hand (the "Fix the place…" dialog, webassets/placefix.html, on the incident page and
// the Atlas card):
//
//	GET  /sighting/place/search?q=        up to six OpenStreetMap matches: {results: [{lat, lon, label, kind}]}
//	POST /sighting/<id>/place {lat, lon, label}   put the report there (label optional: the coordinates)
//	POST /sighting/<id>/place {none: true}        the report can't be placed: take it off the map
//	POST /sighting/<id>/place {undo: true}        put back the place before the last fix by hand
//
// A place set here is marked geo_source 'researcher', which the geocoder never changes. The old values go into
// review_prev like a Review fix, so Review's undo puts them back too. The report's sky check is deleted (the next
// sky-check run redoes it), and the incident it belongs to is moved to its new centre straight away; whether the
// report still belongs with the incident's other reports is decided at the next Incidents run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/placefind"
)

func (s *Server) registerPlaceFix() {
	s.Handle("/sighting/", http.HandlerFunc(s.placeFixRoute))
}

func (s *Server) placeFixRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/sighting/")
	if rest == "place/search" {
		if !newsIsGet(r) {
			s.notServed(w, r)
			return
		}
		hits, err := placefind.Search(r.Context(), r.URL.Query().Get("q"), 6)
		if err != nil {
			nwBad(w, r, http.StatusBadGateway, err.Error())
			return
		}
		if hits == nil {
			hits = []placefind.Hit{}
		}
		nwWriteJSON(w, r, http.StatusOK, map[string]any{"results": hits})
		return
	}
	id, ok := strings.CutSuffix(rest, "/place")
	sid, err := strconv.ParseInt(id, 10, 32)
	if !ok || err != nil {
		s.notServed(w, r)
		return
	}
	if r.Method != http.MethodPost {
		fxMethodNotAllowed(w, "POST")
		return
	}
	var in struct {
		Lat, Lon *float64
		Label    string
		None     bool
		Undo     bool
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		nwBad(w, r, http.StatusBadRequest, "send JSON")
		return
	}
	res, err := s.placeFix(r.Context(), sid, in.Lat, in.Lon, in.Label, in.None, in.Undo)
	var bad *reviewBadRequest
	if errors.As(err, &bad) {
		nwBad(w, r, http.StatusBadRequest, bad.msg)
		return
	}
	if err != nil {
		fxServerError(w, r, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, res)
}

func (s *Server) placeFix(ctx context.Context, sid int64, lat, lon *float64, label string, none, undo bool) (map[string]any, error) {
	sg, err := s.reviewSighting(ctx, sid)
	if err != nil {
		return nil, err
	}
	if sg == nil {
		return nil, reviewBad("no sighting %d", sid)
	}
	if undo {
		prev, _ := sg.get("review_prev").([]any)
		var last grObj
		if len(prev) > 0 {
			last, _ = prev[len(prev)-1].(grObj)
		}
		if f, _ := last.get("fields").([]any); len(f) != 1 || f[0] != "place" {
			return nil, reviewBad("the last change to this report wasn't a place set by hand; undo it in Review")
		}
		if _, err := s.reviewAct(ctx, sid, "undo", nil, false); err != nil {
			return nil, err
		}
	} else {
		var vals []any
		switch {
		case none:
			vals = []any{nil, nil, nil, "none"}
		case lat == nil || lon == nil || math.IsNaN(*lat) || math.IsNaN(*lon) || *lat < -90 || *lat > 90 || *lon < -180 || *lon > 180:
			return nil, reviewBad("give a latitude from -90 to 90 and a longitude from -180 to 180")
		default:
			prec := "place"
			label = strings.TrimSpace(label)
			if label == "" {
				label = fmt.Sprintf("%.5f, %.5f", *lat, *lon)
				prec = "coordinates"
			}
			if len(label) > 300 {
				label = label[:300]
			}
			vals = []any{*lat, *lon, label, prec}
		}
		old := grObj{}
		for _, k := range []string{"lat", "lon", "geo_label", "geo_precision", "geo_source"} {
			old = append(old, grKV{k, sg.get(k)})
		}
		prev, _ := sg.get("review_prev").([]any)
		prev = append(append([]any{}, prev...), grObj{{"at", time.Now().UTC().Format("2006-01-02T15:04:05") + "+00:00"},
			{"review", sg.get("review")}, {"values", old}, {"fields", []any{"place"}}})
		if _, err := s.Pool.Exec(ctx, `UPDATE sightings SET lat=$2, lon=$3, geo_label=$4, geo_precision=$5,
			geo_source='researcher', review_prev=$6::jsonb WHERE id=$1`, sid, vals[0], vals[1], vals[2], vals[3],
			pyDumpsC(prev, true)); err != nil {
			return nil, err
		}
	}
	if _, err := s.Pool.Exec(ctx, "DELETE FROM sky_checks WHERE sighting_id=$1", sid); err != nil {
		return nil, err
	}
	if v, ok := gsCache.Load(s); ok { // the Atlas rebuilds its index on the next request
		h := v.(*gsHolder)
		h.mu.Lock()
		if h.idx != nil {
			h.idx.at = time.Time{}
		}
		h.mu.Unlock()
	}
	moved, err := s.placeRecentre(ctx, sid)
	if err != nil {
		return nil, err
	}
	var out struct {
		Lat, Lon         *float64
		Label, Prec, Src *string
	}
	if err := s.Pool.QueryRow(ctx, "SELECT lat::float8, lon::float8, geo_label, geo_precision, geo_source FROM sightings WHERE id=$1", sid).
		Scan(&out.Lat, &out.Lon, &out.Label, &out.Prec, &out.Src); err != nil {
		return nil, err
	}
	return map[string]any{"sighting": sid, "lat": out.Lat, "lon": out.Lon, "label": out.Label, "precision": out.Prec,
		"by_hand": incStr(out.Src) == "researcher", "incident_moved": moved}, nil
}

// placeRecentre moves the incident the sighting belongs to (if any) to the centre of its reports, by the events
// job's rule: precisely placed reports if there are any, otherwise every placed one.
func (s *Server) placeRecentre(ctx context.Context, sid int64) (bool, error) {
	var eid int64
	err := s.Pool.QueryRow(ctx, "SELECT event_id FROM event_sightings WHERE sighting_id=$1 LIMIT 1", sid).Scan(&eid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT s.lat::float8, s.lon::float8, coalesce(s.geo_precision, '') FROM event_sightings es
		JOIN sightings s ON s.id = es.sighting_id WHERE es.event_id=$1 AND s.lat IS NOT NULL AND s.lon IS NOT NULL ORDER BY s.id`, eid)
	if err != nil {
		return false, err
	}
	var all, prec [2][]float64
	for rows.Next() {
		var la, lo float64
		var p string
		if err := rows.Scan(&la, &lo, &p); err != nil {
			rows.Close()
			return false, err
		}
		all[0], all[1] = append(all[0], la), append(all[1], lo)
		if p == "place" || p == "grid" || p == "coordinates" {
			prec[0], prec[1] = append(prec[0], la), append(prec[1], lo)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	pool := prec
	if len(pool[0]) == 0 {
		pool = all
	}
	var la, lo *float64
	if a, b, ok := placefind.Centre(pool[0], pool[1]); ok {
		la, lo = &a, &b
	}
	tag, err := s.Pool.Exec(ctx, "UPDATE events SET lat=$2, lon=$3 WHERE id=$1 AND (lat IS DISTINCT FROM $2 OR lon IS DISTINCT FROM $3)", eid, la, lo)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
