package library

import "testing"

func seedSightings(t *testing.T, d *tdb) {
	t.Helper()
	d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, case_ref, date, year, time_of_day, location, region, country, lat, lon,
		duration, object_count, shape, color, witnesses, witness_kind, sensors, behavior, outcome, explanation, summary, quote,
		quote_located, geo_label, geo_precision, source_class, review) VALUES
		(1, 2, 0, 'B-1', '1962-05-12', 1962, '21:30', 'Budapest', 'Pest', 'Hungary', 47.4979, 19.0402, '10 minutes', '1', 'disc', 'bright white',
		 'two witnesses', 'civilian', '{visual}', 'hovered then climbed', 'unresolved', NULL, 'A bright disc hovered over the river.',
		 'Two witnesses saw a bright disc.', true, 'Budapest, Hungary', 'city', NULL, NULL),
		(2, 1, 1, NULL, '1972', 1972, NULL, 'Dexter, Michigan', 'Michigan', 'United States', NULL, NULL, NULL, NULL, 'lights', NULL,
		 'farmers', 'civilian', '{}', NULL, 'resolved', 'swamp gas', 'Lights over a swamp.', '', false, NULL, NULL, 'B', NULL),
		(3, 4, 0, NULL, '1956-01-01', 1956, 'dusk', 'Wright-Patterson AFB', 'Ohio', 'United States', 39.8261, -84.0483, NULL, '3', 'oval', 'silver',
		 'military pilot', 'military pilot', '{radar,visual}', 'paced the aircraft', 'insufficient data', NULL, 'Three ovals paced a jet.',
		 'three silver ovals paced the aircraft for several minutes before they accelerated away at great speed beyond the radar range of the base', true, 'Wright-Patterson AFB, Ohio', 'site', 'Project Blue Book: unidentified', NULL),
		(4, 4, 1, NULL, NULL, NULL, NULL, 'Nowhere', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, '{}', NULL, NULL, NULL, '', '', false, NULL, NULL, NULL, 'dropped'),
		(5, 2, 0, NULL, '1962-05', 1962, NULL, 'Budapest', NULL, 'Hungary', 47.5, 19.04, NULL, NULL, 'disc', NULL, NULL, 'police', '{camera}', NULL, 'unresolved', NULL, 'Police photographed a disc.', '', false, 'Budapest', 'city', 'D1', NULL)`)
	d.exec(t, `INSERT INTO events(id, date, year, place, country, lat, lon, n_reports, n_documents, n_collections, has_record, earliest_document_id, outcome, summary, match_basis) VALUES
		(1, '1962-05-12', 1962, 'Budapest', 'Hungary', 47.5, 19.04, 2, 2, 2, true, 2, 'unresolved', 'A bright disc over Budapest, also photographed by police.', 'same date and place'),
		(2, '1956-01-01', 1956, NULL, 'United States', NULL, NULL, 1, 1, 1, false, 4, NULL, 'Three ovals paced a jet.', ''),
		(3, NULL, NULL, 'Dexter', NULL, NULL, NULL, 3, 3, 1, false, NULL, 'resolved', 'Swamp gas lights.', 'case reference')`)
	d.exec(t, `INSERT INTO event_sightings(event_id, sighting_id) VALUES (1, 1), (1, 5), (2, 3), (3, 2)`)
	d.exec(t, `INSERT INTO sky_checks(sighting_id, utc, time_basis, summary, data) VALUES
		(1, '1962-05-12 20:30:00+00', 'stated 21:30 [Europe/Budapest]', 'Night. Moon 40% lit, low in the SE. Venus bright in the W.',
		 '{"light": "night", "launches": [{"vehicle": "R-7", "payload": "Kosmos 5", "site": "Baikonur", "km": 3100.5, "hours_before": 7}, {"vehicle": "Thor", "payload": "x", "site": "Vandenberg", "km": 9000, "hours_before": 22.25}]}')`)
}

func TestSightingsParity(t *testing.T) {
	d := newDB(t)
	seedLibrary(t, d)
	seedSightings(t, d)
	calls := []tcall{
		call("sighting_search", ""),
		call("sighting_search", `{"country": "united", "limit": 1}`),
		call("sighting_search", `{"collection": "pursue releases", "sensor": "cam"}`),
		call("sighting_search", `{"year_from": 1960, "year_to": "1970", "text": "disc", "outcome": "unres"}`),
		call("sighting_search", `{"document_id": 4, "source_class": "project"}`),
		call("sighting_search", `{"corroborated": 2, "shape": "", "color": null, "bogus": "ignored"}`),
		call("sighting_search", `{"country": "Atlantis"}`),
		call("sighting_search", `{"year_from": "soon"}`),
		call("sighting_stats", `{"group_by": "country"}`),
		call("sighting_stats", `{"group_by": "decade"}`),
		call("sighting_stats", `{"group_by": "year", "limit": 1}`),
		call("sighting_stats", `{"group_by": "sensor"}`),
		call("sighting_stats", `{"group_by": "light"}`),
		call("sighting_stats", `{"group_by": "source_class", "country": "united"}`),
		call("sighting_stats", `{"group_by": "collection"}`),
		call("sighting_stats", `{"group_by": "planet"}`),
		call("sighting_stats", `{"group_by": "shape", "country": "Atlantis"}`),
		call("sighting_stats", `{}`),
		call("event_search", ""),
		call("event_search", `{"min_documents": 0}`),
		call("event_search", `{"min_documents": 1, "text": "disc", "year_from": 1900, "year_to": 2000, "cross_collection": true, "limit": 1}`),
		call("event_search", `{"text": "nothing like it"}`),
		call("event_get", `{"event_id": 1}`),
		call("event_get", `{"event_id": 3}`),
		call("event_get", `{"event_id": 9}`),
		call("sky_check", `{"sighting_id": 1}`),
		call("sky_check", `{"sighting_id": 2}`),
		call("sky_check", `{"sighting_id": 99}`),
		call("sky_check", `{"sighting_id": 3}`),
		call("sky_check", `{"sighting_id": 5}`),
	}
	gol := goTools(t, d, calls)
	py := pyTools(t, d, calls, "")
	same(t, calls, py, gol)
}
