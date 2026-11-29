package clijobs

// Creature links that a re-extraction must not drop. Extracting a document's sightings again (a redo, `sightings
// --reprocess`, the sighting_reprocess tool) deletes its rows, and the cascade takes their creature links with
// them. Links with basis "extracted" come back with the new rows; the others (made with creature_link by an
// agent, or by hand) are kept: moved to the new row of the same report (same page, and the same place or a
// closely similar summary, as sameSighting decides for the reprocess's own keep_unmatched), or, when the new
// extraction has no such row, the old row is put back with its creature-report fields and all its links.

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type savedLink struct {
	sightingID, creatureID int64
	basis, note, by        string
	at                     time.Time
}

type savedReport struct {
	creature, size, gait, distance, light, habitat, witnessCount, evidence *string
}

// linkMatch is the new row a kept link moves to: the same quote on the same page, else the same page, no
// different place and the most similar summary (at least sameSighting's 0.55). sameSighting alone is too loose
// here (any two reports on a page that name the same place), as it only decides whether a row is missing.
func linkMatch(old *sgStored, now []*sgStored) *sgStored {
	var best *sgStored
	bestScore := 0.0
	for _, n := range now {
		if old.PageIdx != nil && n.PageIdx != nil && *old.PageIdx != *n.PageIdx {
			continue
		}
		score := 0.0
		if q := strp(old.Quote); q != "" && q == strp(n.Quote) {
			score = 2
		} else {
			pa, pb := place8(old), place8(n)
			if pa != "" && pb != "" && !strings.HasPrefix(pa, pb) && !strings.HasPrefix(pb, pa) {
				continue
			}
			sa, sb := PyLower(strp(old.Summary)), PyLower(strp(n.Summary))
			if sa == "" || sb == "" {
				continue
			}
			if score = strRatio(sa, sb); score < 0.55 {
				continue
			}
		}
		if score > bestScore {
			best, bestScore = n, score
		}
	}
	return best
}

// keptLinks are the rows about to be deleted that carry a link not made by the extraction.
type keptLinks struct {
	rows    []*sgStored
	links   map[int64][]savedLink // every link of those rows, by old sighting id
	reports map[int64]*savedReport
}

// snapshotLinks reads them before the delete (window: the pages being replaced, nil for the whole document).
func snapshotLinks(ctx context.Context, tx pgx.Tx, docID int64, window []int) (*keptLinks, error) {
	var win any
	if window != nil {
		win = window
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT s.id FROM creature_sightings cs JOIN sightings s ON s.id = cs.sighting_id
		WHERE s.document_id = $1 AND cs.basis <> 'extracted' AND ($2::int[] IS NULL OR s.page_idx = ANY($2::int[]))`, docID, win)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) == 0 {
		return &keptLinks{}, err
	}
	k := &keptLinks{links: map[int64][]savedLink{}, reports: map[int64]*savedReport{}}
	if k.rows, err = sgFetch(ctx, tx, "SELECT "+sgStoredCols+" FROM sightings WHERE id = ANY($1) ORDER BY id", ids); err != nil {
		return nil, err
	}
	lr, err := tx.Query(ctx, `SELECT sighting_id, creature_id, basis, note, created_by, created_at FROM creature_sightings
		WHERE sighting_id = ANY($1) ORDER BY sighting_id, creature_id`, ids)
	if err != nil {
		return nil, err
	}
	for lr.Next() {
		var l savedLink
		if err := lr.Scan(&l.sightingID, &l.creatureID, &l.basis, &l.note, &l.by, &l.at); err != nil {
			lr.Close()
			return nil, err
		}
		k.links[l.sightingID] = append(k.links[l.sightingID], l)
	}
	lr.Close()
	if err := lr.Err(); err != nil {
		return nil, err
	}
	rr, err := tx.Query(ctx, `SELECT sighting_id, creature, size, gait, distance, light, habitat, witness_count, evidence
		FROM creature_reports WHERE sighting_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rr.Close()
	for rr.Next() {
		var id int64
		var r savedReport
		if err := rr.Scan(&id, &r.creature, &r.size, &r.gait, &r.distance, &r.light, &r.habitat, &r.witnessCount, &r.evidence); err != nil {
			return nil, err
		}
		k.reports[id] = &r
	}
	return k, rr.Err()
}

// restore puts the kept links on the new rows (after the insert, in the same transaction).
func (k *keptLinks) restore(ctx context.Context, tx pgx.Tx, docID int64, window []int) error {
	if k == nil || len(k.rows) == 0 {
		return nil
	}
	var win any
	if window != nil {
		win = window
	}
	now, err := sgFetch(ctx, tx, "SELECT "+sgStoredCols+" FROM sightings WHERE document_id=$1 AND ($2::int[] IS NULL OR "+
		"page_idx = ANY($2::int[]) OR page_idx IS NULL) ORDER BY id", docID, win)
	if err != nil {
		return err
	}
	link := func(sid int64, l savedLink, upgrade bool) error {
		// a kept link wins over the extraction's own link to the same creature (it says more: a note, who made it)
		q := `INSERT INTO creature_sightings(creature_id, sighting_id, basis, note, created_by, created_at)
			VALUES($1, $2, $3, $4, $5, $6) ON CONFLICT (creature_id, sighting_id) DO NOTHING`
		if upgrade {
			q = `INSERT INTO creature_sightings(creature_id, sighting_id, basis, note, created_by, created_at)
			VALUES($1, $2, $3, $4, $5, $6) ON CONFLICT (creature_id, sighting_id) DO UPDATE SET basis=EXCLUDED.basis,
			note=EXCLUDED.note, created_by=EXCLUDED.created_by, created_at=EXCLUDED.created_at`
		}
		_, err := tx.Exec(ctx, q, l.creatureID, sid, l.basis, l.note, l.by, l.at)
		return err
	}
	for _, old := range k.rows {
		match := linkMatch(old, now)
		if match != nil {
			for _, l := range k.links[old.ID] {
				if l.basis != "extracted" {
					if err := link(match.ID, l, true); err != nil {
						return err
					}
				}
			}
			continue
		}
		// the new extraction has no row for this report: the old one comes back, as it was
		id, err := sgInsertID(ctx, tx, docID, *old)
		if err != nil {
			return err
		}
		if r := k.reports[old.ID]; r != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO creature_reports(sighting_id, creature, size, gait, distance, light, habitat,
				witness_count, evidence) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, id, r.creature, r.size, r.gait, r.distance, r.light,
				r.habitat, r.witnessCount, r.evidence); err != nil {
				return err
			}
		}
		for _, l := range k.links[old.ID] {
			if err := link(id, l, false); err != nil {
				return err
			}
		}
		cp := *old
		cp.ID = id
		now = append(now, &cp)
	}
	return nil
}
