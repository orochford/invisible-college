package creatures

// Phase 2 of the creatures module's tools: creature_candidates, the known-animal check and habitat context of a
// report (or summed over a creature's reports), as the `knownanimals` and `habitat` commands stored them.

import (
	"context"
	_ "embed"
	"fmt"
	"sort"
	"strings"

	"dixie/internal/agent"
	reg "dixie/internal/creatures"
)

//go:embed specs_phase2.json
var specs2JSON []byte

func init() {
	spec := agent.SpecsFromJSON(specs2JSON)["creature_candidates"]
	agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
		if env == nil || env.DB == nil || (env.Has != nil && !env.Has(Module)) {
			return nil
		}
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			a, err := agent.PyArgs(spec, call)
			if err != nil {
				return "", err
			}
			return candidatesTool(ctx, env, a)
		})
	}})
}

func candLine(k reg.Candidate) string {
	name := k.Name
	if k.Common != "" {
		name = k.Common + " (" + k.Name + ")"
	}
	var rec string
	if k.Basis == "gbif" && k.RecordsAll != nil {
		rec = fmt.Sprintf("%d GBIF record(s) in any month within %g km", *k.RecordsAll, k.RadiusKM)
		if k.Records != nil {
			rec = fmt.Sprintf("%d GBIF record(s) in season, %d in any month within %g km", *k.Records, *k.RecordsAll, k.RadiusKM)
		}
		if k.NearestKM != nil {
			rec += fmt.Sprintf(", nearest within %g km", *k.NearestKM)
		}
		if k.InRange != nil {
			rec += map[bool]string{true: ", inside its IUCN range", false: ", outside its IUCN range"}[*k.InRange]
		}
	} else {
		rec = "from the look-alike table, not checked against records"
	}
	return fmt.Sprintf("- %s [%s; weight %.3f]: %s. %s", name, k.Category, k.Score, rec, k.Why)
}

func candidatesTool(ctx context.Context, env *agent.NativeEnv, a agent.Args) (string, error) {
	limit, err := a.Int("limit", 12)
	if err != nil {
		return "", err
	}
	if limit <= 0 {
		limit = 12
	}
	sid, err := a.Int("sighting_id", 0)
	if err != nil {
		return "", err
	}
	if sid == 0 {
		ref := strings.TrimSpace(a.Str("creature", ""))
		if ref == "" {
			return "", agent.Errorf("give a sighting_id or a creature")
		}
		c, err := find(ctx, env, ref)
		if err != nil {
			return "", err
		}
		cands, checked, err := reg.CreatureCandidates(ctx, env.DB, c.ID, limit)
		if err != nil {
			return "", err
		}
		if checked == 0 {
			return fmt.Sprintf("None of the reports linked to %s has had the known-animal check yet (the command knownanimals).", c.Name), nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Possible misidentifications across %d checked report(s) of %s (candidates, never a verdict):\n", checked, c.Name)
		for _, k := range cands {
			src := "from the table"
			if k.Basis == "gbif" {
				src = fmt.Sprintf("%d GBIF record(s) near them (any month)", k.Records)
			}
			name := k.Name
			if k.Common != "" {
				name = k.Common + " (" + k.Name + ")"
			}
			fmt.Fprintf(&b, "- %s: listed for %d report(s), best weight %.3f, %s. %s\n", name, k.Reports, k.Best, src, k.Why)
		}
		if h, err := reg.CreatureHabitat(ctx, env.DB, c.ID); err == nil && h.Sampled > 0 {
			fmt.Fprintf(&b, "Habitat of %d sampled report(s): %d within 1 km of open water", h.Sampled, h.NearWater)
			if h.MedianElevation != nil {
				fmt.Fprintf(&b, ", median elevation %.0f m", *h.MedianElevation)
			}
			if h.MedianPeople != nil {
				fmt.Fprintf(&b, ", median %.1f people per km² (2020)", *h.MedianPeople)
			}
			if h.ProtectedKnown > 0 {
				fmt.Fprintf(&b, ", %d of %d in a protected area", h.Protected, h.ProtectedKnown)
			}
			b.WriteString(".\n")
		}
		return strings.TrimRight(b.String(), "\n"), nil
	}
	chk, err := reg.GetCheck(ctx, env.DB, int64(sid))
	if err != nil {
		return "", err
	}
	hab, err := reg.GetHabitat(ctx, env.DB, int64(sid))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	switch {
	case chk == nil:
		fmt.Fprintf(&b, "Report %d has not had the known-animal check (the command knownanimals checks reports with a place).\n", sid)
	case chk.Status != "done":
		fmt.Fprintf(&b, "Report %d: the check ended with status %q", sid, chk.Status)
		if chk.Error != nil {
			b.WriteString(": " + *chk.Error)
		}
		b.WriteString(".\n")
	default:
		fmt.Fprintf(&b, "Report %d, possible misidentifications (category %s; candidates, never a verdict):\n", sid,
			strings.Join(chk.Categories, ", "))
		for i, k := range chk.Candidates {
			if i == limit {
				fmt.Fprintf(&b, "(%d more)\n", len(chk.Candidates)-limit)
				break
			}
			b.WriteString(candLine(k) + "\n")
		}
		if len(chk.Licences) > 0 {
			var ks []string
			for k := range chk.Licences {
				ks = append(ks, fmt.Sprintf("%s %d", k, chk.Licences[k]))
			}
			sort.Strings(ks)
			b.WriteString("GBIF records by licence: " + strings.Join(ks, ", ") + ".\n")
		}
		if chk.Citation != nil {
			b.WriteString("Cite: " + *chk.Citation + "\n")
		}
	}
	if chk != nil && chk.Light != nil {
		b.WriteString("Light: " + chk.Light.Summary + "\n")
	}
	if hab != nil {
		var parts []string
		if hab.LandCover != nil {
			parts = append(parts, "land cover "+*hab.LandCover)
		}
		if hab.WaterKM != nil {
			parts = append(parts, fmt.Sprintf("open water %.2f km", *hab.WaterKM))
		} else if hab.WaterMaxKM != nil {
			parts = append(parts, fmt.Sprintf("no open water within %g km", *hab.WaterMaxKM))
		}
		if hab.TreeShare != nil {
			parts = append(parts, fmt.Sprintf("tree cover %.0f%% around", 100**hab.TreeShare))
		}
		if hab.ElevationM != nil {
			parts = append(parts, fmt.Sprintf("elevation %.0f m", *hab.ElevationM))
		}
		if hab.PopulationKM2 != nil {
			parts = append(parts, fmt.Sprintf("%.1f people per km² (2020)", *hab.PopulationKM2))
		}
		if hab.Protected != nil {
			if *hab.Protected {
				parts = append(parts, "in a protected area: "+strings.TrimSpace(deref(hab.ProtectedName)))
			} else {
				parts = append(parts, "not in a protected area")
			}
		}
		b.WriteString("Habitat: " + strings.Join(parts, "; ") + ".\n")
		var src []string
		seen := map[string]bool{}
		for _, s := range hab.Sources {
			if !seen[s.Name] {
				seen[s.Name] = true
				src = append(src, s.Name+" ("+s.Licence+")")
			}
		}
		sort.Strings(src)
		if len(src) > 0 {
			b.WriteString("Habitat sources: " + strings.Join(src, "; ") + ".\n")
		}
	} else {
		b.WriteString("Habitat: not sampled (the command habitat).\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
