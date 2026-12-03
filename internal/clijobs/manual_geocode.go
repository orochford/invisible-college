package clijobs

// The geocoder for sightings entered by hand (dossierchat.Geocode): without the network, as a researcher types a
// place in. Coordinates or a grid reference written in the text are converted; otherwise the places `dixie
// geocode` has already looked up on OpenStreetMap (geocache) are used. A place found in neither stays unplaced,
// and the next `dixie geocode` run looks it up.

import (
	"context"

	"dixie/internal/dossierchat"
)

func init() {
	dossierchat.Geocode = func(ctx context.Context, q dossierchat.Querier, place, country string) (*dossierchat.Place, error) {
		if h, ok := fromText(place); ok {
			return &dossierchat.Place{Lat: h.lat, Lon: h.lon, Label: h.label, Precision: h.precision, Source: h.source}, nil
		}
		var cp *string
		if country != "" {
			cp = &country
		}
		for _, g := range geoQueries(&place, nil, cp) {
			var lat, lon *float64
			var label, prec, source, cat *string
			err := q.QueryRow(ctx, "SELECT lat, lon, label, precision, source, category FROM geocache WHERE query=$1", PyLower(g.q)).
				Scan(&lat, &lon, &label, &prec, &source, &cat)
			if err != nil || lat == nil || lon == nil {
				continue
			}
			h := &geoHit{lat: *lat, lon: *lon, label: strp(label), precision: strp(prec), source: strp(source), category: cat}
			if !acceptable(h, g.q, cp) || !inState(h.label, &place, nil, cp) {
				continue
			}
			if h.precision == "" {
				h.precision = g.precision
			}
			return &dossierchat.Place{Lat: h.lat, Lon: h.lon, Label: h.label, Precision: h.precision, Source: h.source + " (cached)"}, nil
		}
		return nil, nil
	}
}
