package clijobs

// skydata: download again the reference files the sky checks read, so a check of a recent report sees recent
// launches and fireballs. The checks fetch each file only when it is missing (the launch log) or a week old (the
// fireballs), so without this an install keeps the copy from its first check. Each file is checked before it
// replaces the old one (a failed or truncated download leaves the old copy), and the in-process copies are
// dropped so the next check reads the new files.
//   - NASA/JPL CNEOS fireball data (ssd-api.jpl.nasa.gov/fireball.api): US Government work.
//   - GCAT launch log and launch sites (Jonathan McDowell, planet4589.org/space/gcat): CC BY 4.0, credited as
//     "data from GCAT (J. McDowell, planet4589.org/space/gcat)".

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func init() {
	register(&Command{Name: "skydata", Opts: []Opt{Bool("--dry-run")}, Run: runSkydata})
}

type skyFile struct {
	Name, URL, What string
	Check           func(b []byte) (rows int, newest string, err error)
}

func skyFiles() []skyFile {
	return []skyFile{
		{"cneos-fireballs.json", cneosURL, "CNEOS fireballs", checkFireballs},
		{"launchlog.tsv", gcatURL, "GCAT launch log", checkLaunchLog},
		{"sites.tsv", gcatSitesURL, "GCAT launch sites", checkTSVRows},
	}
}

func checkFireballs(b []byte) (int, string, error) {
	var doc struct {
		Fields []string    `json:"fields"`
		Data   [][]*string `json:"data"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return 0, "", fmt.Errorf("not the fireball API's JSON: %v", err)
	}
	di := -1
	for i, f := range doc.Fields {
		if f == "date" {
			di = i
		}
	}
	if di < 0 || len(doc.Data) == 0 {
		return 0, "", fmt.Errorf("no fireballs in the answer (fields %v)", doc.Fields)
	}
	newest := ""
	for _, r := range doc.Data {
		if di < len(r) && r[di] != nil && *r[di] > newest {
			newest = *r[di]
		}
	}
	return len(doc.Data), naraClip(newest, 10), nil
}

func tsvDataRows(b []byte) ([][]string, error) {
	text := strings.ToValidUTF8(string(b), "�")
	if !strings.HasPrefix(text, "#") {
		return nil, fmt.Errorf("not a GCAT table (no # header line)")
	}
	var rows [][]string
	for _, l := range strings.Split(text, "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		rows = append(rows, strings.Split(l, "\t"))
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("the table has no rows")
	}
	return rows, nil
}

func checkTSVRows(b []byte) (int, string, error) {
	rows, err := tsvDataRows(b)
	return len(rows), "", err
}

func checkLaunchLog(b []byte) (int, string, error) {
	rows, err := tsvDataRows(b)
	if err != nil {
		return 0, "", err
	}
	newest := ""
	for _, r := range rows {
		if len(r) < 2 {
			continue
		}
		if m := reLaunchDate.FindStringSubmatch(strings.TrimSpace(r[1])); m != nil {
			if mon, ok := monthNumbers[m[2]]; ok {
				d := fmt.Sprintf("%s-%02d-%02d", m[1], mon, atoiPy(m[3]))
				if d > newest {
					newest = d
				}
			}
		}
	}
	return len(rows), newest, nil
}

func runSkydata(ctx context.Context, env *Env, a Args) (any, error) {
	dir := skyDir()
	c := &http.Client{Timeout: 300 * time.Second}
	var parts []string
	res := jdict{}
	newest := ""
	for _, f := range skyFiles() {
		env.Sayf("downloading %s (%s)…", f.What, f.URL)
		b, err := httpGetBytes(ctx, c, f.URL, 256<<20)
		if err != nil {
			return nil, fmt.Errorf("%s: %v; the copy already there is kept", f.What, err)
		}
		n, last, err := f.Check(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %v; the copy already there is kept", f.What, err)
		}
		line := fmt.Sprintf("%s: %d rows", f.What, n)
		if last != "" {
			line += ", newest " + last
			if last > newest {
				newest = last
			}
		}
		env.Say(line)
		parts = append(parts, line)
		res = append(res, jkv{f.Name, jdict{{"rows", n}, {"newest", last}, {"url", f.URL}}})
		if a.Bool("dry_run") {
			continue
		}
		p := filepath.Join(dir, f.Name)
		if err := os.WriteFile(p+".part", b, 0o644); err != nil {
			return nil, err
		}
		if err := os.Rename(p+".part", p); err != nil {
			return nil, err
		}
	}
	if !a.Bool("dry_run") {
		fbMu.Lock()
		fbOK, fbList = false, nil
		fbMu.Unlock()
		launchMu.Lock()
		launchList, launchSites = nil, nil
		launchMu.Unlock()
		env.Sayf("saved in %s; the next sky checks use them", dir)
	}
	summary := strings.Join(parts, "; ")
	env.Say(summary)
	return append(jdict{{"summary", summary}, {"source_updated", newest}}, res...), nil
}
