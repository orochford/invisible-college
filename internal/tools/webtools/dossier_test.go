package webtools

import "testing"

// The dossier and the lineage themselves are compared with Python in internal/clijobs (dossier_test.go,
// claimsthreads_test.go); these check the tools' wording around them.
func TestDossierAndLineageToolParity(t *testing.T) {
	d := newDB(t)
	d.exec(t, `INSERT INTO entities(id, name, type) VALUES (5, 'The craft was recovered at Roswell', 'claim'), (6, 'Lonnie Zamora', 'person')`)
	d.exec(t, `INSERT INTO events(id, date, year, place, country, n_reports, n_documents, n_collections, summary) VALUES
		(1, '1964-04-24', 1964, 'Socorro, New Mexico', 'USA', 0, 0, 0, 'Socorro landing'),
		(2, '1964-04-26', 1964, 'Socorro, New Mexico', 'USA', 0, 0, 0, 'Socorro again')`)
	calls := []tcall{
		{Name: "claim_lineage", Args: `{"claim":"nothing like this"}`},
		{Name: "claim_lineage", Args: `{"claim":"999"}`},
		{Name: "claim_lineage", Args: `{"claim":"recovered at Roswell","limit":0}`},
		{Name: "claim_lineage", Args: `{"claim":"5","limit":500}`},
		{Name: "claim_lineage", Args: `{"claim":"5","limit":"x"}`},
		{Name: "case_dossier", Args: `{"incident":"s:999"}`},
		{Name: "case_dossier", Args: `{"incident":"e:1"}`},
		{Name: "case_dossier", Args: `{"incident":"Socorro"}`},
		{Name: "case_dossier", Args: `{"incident":"zzqx nothing"}`},
		{Name: "case_dossier", Args: `{}`},
	}
	py := pyRun(t, d, calls, nil)
	gol := goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
}
