package creatures

// The stored results of the known-animal check (report_checks, report_candidates) and of the habitat sampling
// (report_habitat), migration 0009, for the pages, the creature_candidates tool and the commands.

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/gbif"
)

// Light is the sun and moon at a report's time and place, as context (no verdict on what was seen).
type Light struct {
	UTC     string   `json:"utc,omitempty"`  // the time used, UTC
	Basis   string   `json:"basis"`          // how the time was read (or why there is none)
	Zone    string   `json:"zone,omitempty"` // the time zone used
	SunAlt  *float64 `json:"sun_alt,omitempty"`
	Light   string   `json:"light,omitempty"` // day, civil/nautical/astronomical twilight, night
	MoonAlt *float64 `json:"moon_alt,omitempty"`
	MoonLit *int     `json:"moon_lit,omitempty"` // % illuminated
	Sunrise string   `json:"sunrise,omitempty"`  // local times that day, when no time was given
	Sunset  string   `json:"sunset,omitempty"`
	Summary string   `json:"summary"`
}

// ReportCheck is one stored known-animal check.
type ReportCheck struct {
	SightingID   int64
	Status       string
	Categories   []string
	Lat, Lon     *float64
	Months       []int
	RadiusKM     *float64
	Light        *Light
	Datasets     []gbif.Dataset
	Licences     map[string]int64
	Citation     *string
	Error        *string
	TableVersion *int
	ComputedAt   time.Time
	Candidates   []Candidate
}

// SaveCheck replaces a report's check and candidates.
func SaveCheck(ctx context.Context, db DB, c *ReportCheck) error {
	light, _ := json.Marshal(c.Light)
	if c.Light == nil {
		light = nil
	}
	ds, _ := json.Marshal(nonNilDS(c.Datasets))
	lic, _ := json.Marshal(c.Licences)
	if c.Licences == nil {
		lic = []byte("{}")
	}
	if _, err := db.Exec(ctx, "DELETE FROM report_candidates WHERE sighting_id=$1", c.SightingID); err != nil {
		return err
	}
	cats := c.Categories
	if cats == nil {
		cats = []string{}
	}
	months := c.Months
	if months == nil {
		months = []int{}
	}
	if _, err := db.Exec(ctx, `INSERT INTO report_checks(sighting_id, status, categories, lat, lon, months, radius_km, light,
		datasets, licences, citation, error, table_version, computed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9::jsonb,$10::jsonb,
		$11,$12,$13,now())
		ON CONFLICT (sighting_id) DO UPDATE SET status=EXCLUDED.status, categories=EXCLUDED.categories, lat=EXCLUDED.lat,
		lon=EXCLUDED.lon, months=EXCLUDED.months, radius_km=EXCLUDED.radius_km, light=EXCLUDED.light, datasets=EXCLUDED.datasets,
		licences=EXCLUDED.licences, citation=EXCLUDED.citation, error=EXCLUDED.error, table_version=EXCLUDED.table_version,
		computed_at=now()`, c.SightingID, c.Status, cats, c.Lat, c.Lon, months, c.RadiusKM, nullJSON(light), string(ds),
		string(lic), c.Citation, c.Error, c.TableVersion); err != nil {
		return err
	}
	for _, k := range c.Candidates {
		var radius *float64
		if k.RadiusKM > 0 {
			r := k.RadiusKM
			radius = &r
		}
		var kind *string
		if k.Kind != "" {
			kind = &k.Kind
		}
		var common *string
		if k.Common != "" {
			common = &k.Common
		}
		if _, err := db.Exec(ctx, `INSERT INTO report_candidates(sighting_id, taxon_key, name, common_name, category, score, basis,
			kind, n_records, n_records_year, nearest_km, radius_km, in_range, why) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (sighting_id, name) DO NOTHING`, c.SightingID, k.TaxonKey, k.Name, common, k.Category, k.Score, k.Basis,
			kind, k.Records, k.RecordsAll, k.NearestKM, radius, k.InRange, k.Why); err != nil {
			return err
		}
	}
	return nil
}

func nonNilDS(d []gbif.Dataset) []gbif.Dataset {
	if d == nil {
		return []gbif.Dataset{}
	}
	return d
}

func nullJSON(b []byte) any {
	if b == nil {
		return nil
	}
	return string(b)
}

// GetCheck is a report's check with its candidates, best first (nil when it was never checked).
func GetCheck(ctx context.Context, db DB, sightingID int64) (*ReportCheck, error) {
	c := &ReportCheck{SightingID: sightingID}
	var light, ds, lic []byte
	var months []int32
	err := db.QueryRow(ctx, `SELECT status, categories, lat, lon, months, radius_km::float8, light, datasets, licences, citation,
		error, table_version, computed_at FROM report_checks WHERE sighting_id=$1`, sightingID).Scan(&c.Status, &c.Categories,
		&c.Lat, &c.Lon, &months, &c.RadiusKM, &light, &ds, &lic, &c.Citation, &c.Error, &c.TableVersion, &c.ComputedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, m := range months {
		c.Months = append(c.Months, int(m))
	}
	if light != nil {
		c.Light = &Light{}
		json.Unmarshal(light, c.Light)
	}
	json.Unmarshal(ds, &c.Datasets)
	json.Unmarshal(lic, &c.Licences)
	c.Candidates, err = candidates(ctx, db, "WHERE sighting_id=$1", sightingID)
	return c, err
}

func candidates(ctx context.Context, db DB, where string, args ...any) ([]Candidate, error) {
	rows, err := db.Query(ctx, `SELECT taxon_key, name, coalesce(common_name, ''), coalesce(category, ''), score::float8, basis,
		coalesce(kind, ''), n_records::int8, n_records_year::int8, nearest_km::float8, coalesce(radius_km, 0)::float8, in_range,
		coalesce(why, '') FROM report_candidates `+where+` ORDER BY score DESC, name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var k Candidate
		if err := rows.Scan(&k.TaxonKey, &k.Name, &k.Common, &k.Category, &k.Score, &k.Basis, &k.Kind, &k.Records, &k.RecordsAll,
			&k.NearestKM, &k.RadiusKM, &k.InRange, &k.Why); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// CreatureCandidate is one look-alike over a creature's linked reports.
type CreatureCandidate struct {
	Name, Common, Basis, Kind, Why string
	TaxonKey                       *int64
	Reports                        int64   // linked reports it is listed for
	Best                           float64 // its highest weight
	Records                        int64   // GBIF records (any month) summed over those reports
}

// CreatureCandidates are the possible misidentifications listed across a creature's linked reports, by how
// many reports list them, then by weight.
func CreatureCandidates(ctx context.Context, db DB, creatureID int64, limit int) ([]CreatureCandidate, int64, error) {
	if limit <= 0 {
		limit = 15
	}
	var checked int64
	if err := db.QueryRow(ctx, `SELECT count(*) FROM report_checks rc JOIN creature_sightings cs ON cs.sighting_id = rc.sighting_id
		WHERE cs.creature_id = $1 AND rc.status = 'done'`, creatureID).Scan(&checked); err != nil {
		return nil, 0, err
	}
	rows, err := db.Query(ctx, `SELECT rc.name, coalesce(max(rc.common_name), ''), rc.basis, coalesce(max(rc.kind), ''),
		coalesce(max(rc.why), ''), max(rc.taxon_key), count(DISTINCT rc.sighting_id), max(rc.score)::float8,
		coalesce(sum(rc.n_records_year), 0)::int8
		FROM report_candidates rc JOIN creature_sightings cs ON cs.sighting_id = rc.sighting_id
		JOIN sightings s ON s.id = rc.sighting_id WHERE cs.creature_id = $1 AND s.review IS DISTINCT FROM 'dropped'
		GROUP BY rc.name, rc.basis ORDER BY count(DISTINCT rc.sighting_id) DESC, max(rc.score) DESC, rc.name LIMIT $2`, creatureID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []CreatureCandidate
	for rows.Next() {
		var k CreatureCandidate
		if err := rows.Scan(&k.Name, &k.Common, &k.Basis, &k.Kind, &k.Why, &k.TaxonKey, &k.Reports, &k.Best, &k.Records); err != nil {
			return nil, 0, err
		}
		out = append(out, k)
	}
	return out, checked, rows.Err()
}

// TopCandidates are the best few candidates of each of these reports (for the reports table).
func TopCandidates(ctx context.Context, db DB, ids []int64, per int) (map[int64][]Candidate, error) {
	out := map[int64][]Candidate{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.Query(ctx, `SELECT sighting_id, name, coalesce(common_name, ''), basis, score::float8 FROM (
		SELECT *, row_number() OVER (PARTITION BY sighting_id ORDER BY score DESC, name) n FROM report_candidates
		WHERE sighting_id = ANY($1)) x WHERE n <= $2 ORDER BY sighting_id, n`, ids, per)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var k Candidate
		if err := rows.Scan(&id, &k.Name, &k.Common, &k.Basis, &k.Score); err != nil {
			return nil, err
		}
		out[id] = append(out[id], k)
	}
	return out, rows.Err()
}

// HabitatSource is one field's dataset as stored.
type HabitatSource struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Licence     string `json:"licence"`
	Attribution string `json:"attribution"`
	DOI         string `json:"doi,omitempty"`
	Checked     bool   `json:"checked"`
	Note        string `json:"note,omitempty"`
}

// HabitatRow is a report's stored habitat.
type HabitatRow struct {
	SightingID    int64
	Lat, Lon      float64
	WaterKM       *float64
	WaterMaxKM    *float64
	LandCover     *string
	LandCoverCode *int
	TreeShare     *float64
	TreeRadiusM   *float64
	ElevationM    *float64
	PopulationKM2 *float64
	Protected     *bool
	ProtectedName *string
	Sources       map[string]HabitatSource
	Notes         []string
	ComputedAt    time.Time
}

// SaveHabitat stores (replaces) a report's habitat.
func SaveHabitat(ctx context.Context, db DB, h *HabitatRow) error {
	src, _ := json.Marshal(h.Sources)
	if h.Sources == nil {
		src = []byte("{}")
	}
	notes := h.Notes
	if notes == nil {
		notes = []string{}
	}
	_, err := db.Exec(ctx, `INSERT INTO report_habitat(sighting_id, lat, lon, water_km, water_max_km, land_cover, land_cover_code,
		tree_share, tree_radius_m, elevation_m, population_km2, protected, protected_name, sources, notes, computed_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14::jsonb,$15,now())
		ON CONFLICT (sighting_id) DO UPDATE SET lat=EXCLUDED.lat, lon=EXCLUDED.lon, water_km=EXCLUDED.water_km,
		water_max_km=EXCLUDED.water_max_km, land_cover=EXCLUDED.land_cover, land_cover_code=EXCLUDED.land_cover_code,
		tree_share=EXCLUDED.tree_share, tree_radius_m=EXCLUDED.tree_radius_m, elevation_m=EXCLUDED.elevation_m,
		population_km2=EXCLUDED.population_km2, protected=EXCLUDED.protected, protected_name=EXCLUDED.protected_name,
		sources=EXCLUDED.sources, notes=EXCLUDED.notes, computed_at=now()`, h.SightingID, h.Lat, h.Lon, h.WaterKM, h.WaterMaxKM,
		h.LandCover, h.LandCoverCode, h.TreeShare, h.TreeRadiusM, h.ElevationM, h.PopulationKM2, h.Protected, h.ProtectedName,
		string(src), notes)
	return err
}

// GetHabitat is a report's habitat (nil when not sampled).
func GetHabitat(ctx context.Context, db DB, sightingID int64) (*HabitatRow, error) {
	h := &HabitatRow{SightingID: sightingID}
	var src []byte
	var code *int32
	err := db.QueryRow(ctx, `SELECT lat, lon, water_km::float8, water_max_km::float8, land_cover, land_cover_code, tree_share::float8,
		tree_radius_m::float8, elevation_m::float8, population_km2::float8, protected, protected_name, sources, notes, computed_at
		FROM report_habitat WHERE sighting_id=$1`, sightingID).Scan(&h.Lat, &h.Lon, &h.WaterKM, &h.WaterMaxKM, &h.LandCover, &code,
		&h.TreeShare, &h.TreeRadiusM, &h.ElevationM, &h.PopulationKM2, &h.Protected, &h.ProtectedName, &src, &h.Notes, &h.ComputedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if code != nil {
		c := int(*code)
		h.LandCoverCode = &c
	}
	json.Unmarshal(src, &h.Sources)
	return h, nil
}

// HabitatSummary is a creature's linked reports' habitat in numbers.
type HabitatSummary struct {
	Sampled                       int64
	NearWater                     int64 // within 1 km of open water
	MedianElevation, MedianPeople *float64
	MeanTreeShare                 *float64
	Protected, ProtectedKnown     int64
	LandCover                     map[string]int64
}

// CreatureHabitat sums the habitat of a creature's linked reports.
func CreatureHabitat(ctx context.Context, db DB, creatureID int64) (*HabitatSummary, error) {
	h := &HabitatSummary{LandCover: map[string]int64{}}
	err := db.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE rh.water_km <= 1),
		percentile_cont(0.5) WITHIN GROUP (ORDER BY rh.elevation_m), percentile_cont(0.5) WITHIN GROUP (ORDER BY rh.population_km2),
		avg(rh.tree_share)::float8, count(*) FILTER (WHERE rh.protected), count(rh.protected)
		FROM report_habitat rh JOIN creature_sightings cs ON cs.sighting_id = rh.sighting_id JOIN sightings s ON s.id = rh.sighting_id
		WHERE cs.creature_id = $1 AND s.review IS DISTINCT FROM 'dropped'`, creatureID).Scan(&h.Sampled, &h.NearWater,
		&h.MedianElevation, &h.MedianPeople, &h.MeanTreeShare, &h.Protected, &h.ProtectedKnown)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(ctx, `SELECT coalesce(rh.land_cover, 'unknown'), count(*) FROM report_habitat rh
		JOIN creature_sightings cs ON cs.sighting_id = rh.sighting_id WHERE cs.creature_id = $1 GROUP BY 1`, creatureID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		h.LandCover[k] = n
	}
	return h, rows.Err()
}
