package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"dixie/internal/config"
)

// visible is what a research area with these features shows of each map: routes, menu entries, commands, job
// kinds, schedules, presets and tools, one sorted line per entry.
func visible(f Features) string {
	var lines []string
	for what, m := range map[string]map[string]string{"route": Routes, "nav": NavSlugs, "command": Commands,
		"kind": JobKinds, "schedule": Schedules, "preset": Presets, "tool": Tools} {
		for k, v := range m {
			if f.Has(v) {
				lines = append(lines, what+" "+k)
			}
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// Moving report families, resemblance and flaps into the uap-stats module must leave the UAP area (Invisible
// College) with exactly what it had: the same routes, menu, commands, kinds, schedules, presets and tools.
func TestUAPAreaKeepsEverything(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Config{Repo: filepath.Join("..", ".."), DatabaseURL: "postgresql://u:p@h:1/dixie_osint"}
	ic, err := Load(cfg, "invisible-college")
	if err != nil {
		t.Fatal(err)
	}
	v := visible(ic.Features)
	// added since, to every area (core): System → Analyses, the Add page's other sources, the nightly analyses
	added := map[string]bool{"route /system/analyses": true, "route /system/analyses/download": true, "route /add/source": true,
		"kind analyses.nightly": true, "schedule analyses.nightly": true,
		"preset sources": true, // the Source builder's tools
		// the Chronicle (internal/chronicle): its page, command, hourly job and schedule
		"route /chronicle": true, "route /chronicle/": true, "command chronicle": true, "kind chronicle.cycle": true,
		"schedule chronicle.cycle": true,
		// research notes: the dossier's own additions, /notes, and entering a sighting by hand (sightings module)
		"route /dossier/items/": true, "route /notes": true, "route /notes/": true, "tool sighting_add_manual": true,
		// System → Data sets and its sky-context download
		"route /system/datasets": true, "command skydata": true,
		// the graph explorer and the embedding map (with its embed-map analysis)
		"route /graph/explore": true, "route /graph/explore/": true, "route /map": true, "route /map/": true, "command embed-map": true,
		"command embed-map-describe": true, // its region names
		// Add documents: whether a file larger than the limit is the missing file of a document
		"route /add/check": true}
	var kept []string
	for _, l := range strings.Split(v, "\n") {
		if added[l] {
			delete(added, l)
			continue
		}
		kept = append(kept, l)
	}
	if len(added) > 0 {
		t.Errorf("not visible in the UAP area: %v", added)
	}
	// taken out since: the OSINT module (off by default) holds the recon tools and the osint preset
	for _, l := range []string{"preset osint", "tool dns_lookup", "tool email_headers", "tool ip_info", "tool js_secrets",
		"tool leak_check", "tool rdap_lookup", "tool reverse_ip", "tool subdomains", "tool username_search", "tool web_fingerprint"} {
		if strings.Contains("\n"+v+"\n", "\n"+l+"\n") {
			t.Errorf("still visible in the UAP area with the OSINT module off: %s", l)
		}
	}
	kept = append(kept, "preset osint") // was core; the tools were core too, so not in the Tools map before
	sort.Strings(kept)
	v = strings.Join(kept, "\n")
	sum := sha256.Sum256([]byte(v))
	if got := hex.EncodeToString(sum[:]); got != uapVisibleSHA {
		t.Fatalf("the UAP area's routes/menu/commands/tools changed (sha256 %s):\n%s", got, v)
	}
}

// the sha256 of visible(invisible-college) before the uap-stats module existed (core, sightings, sky), plus the
// core routes and command added since: /news/sources, /news/source, /news/source/, /news/pack, /add/url/list,
// /add/url/import and urlimport (was 9adba337…4c5e), then /news/img/ and /news/images (the cached card pictures;
// was 3691d89e…cb33), then /news/tile/, /news/icon/ and /news/feedicon/ (source tiles and logos; was 81d15a28…ebd8),
// then /atlas/api/ and /geo/base/ (the Atlas map's data in pieces, the maps' base layers; was effe853c…9f27),
// then /incident and /incident/ (one incident's page; was a4b5148b…af24), then /sighting/ (fixing a report's
// place by hand; was b36f4321…d367)
const uapVisibleSHA = "f37e078de8a5db436451750d63ec8bf1b45f0b43f2a0a8574a153089989f6f4e"

// The Bestiary has none of the UAP-tuned statistics: no families, resemblance or flaps pages, menu entries or
// commands.
func TestBestiaryHasNoUAPStats(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Config{Repo: filepath.Join("..", ".."), DatabaseURL: "postgresql://u:p@h:1/dixie_osint"}
	cz, err := Load(cfg, "cryptozoology")
	if err != nil {
		t.Fatal(err)
	}
	if cz.Features.Has(UAPStats) {
		t.Fatal("the Bestiary has uap-stats")
	}
	v := visible(cz.Features)
	for _, gone := range []string{"route /families", "route /flaps/", "route /resemblance", "nav families", "nav flaps",
		"nav resemblance", "command families", "command flaps", "command resemblance"} {
		if strings.Contains(v+"\n", gone+"\n") {
			t.Errorf("the Bestiary still has %s", gone)
		}
	}
	for _, kept := range []string{"route /atlas", "nav retellings", "command sightings", "command knownanimals", "command habitat",
		"tool creature_candidates"} {
		if !strings.Contains(v+"\n", kept+"\n") {
			t.Errorf("the Bestiary lacks %s", kept)
		}
	}
	if err := cz.RefuseCommand("families"); err == nil || !strings.Contains(err.Error(), "UAP statistics module") {
		t.Errorf("families in the Bestiary: %v", err)
	}
}
