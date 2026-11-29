package clijobs

// The graph in an area with the creatures module (Env.Creatures, the Bestiary). The extraction prompt gets the
// entity type "creature" and one rule for it, and an extracted name that matches the creature register (name,
// alias or regional name) lands on that creature's own graph node (internal/creatures: type creature,
// attrs.creature_id), whatever type the model gave it. `creature-graph` merges the nodes made before that (a
// `concept` or `artifact` named "Nessie") into the register's nodes, with --dry-run to list them first.
//
// An area without the module never takes these paths: its prompt and type list stay Python's (pinned by
// TestGraphUAPPromptUnchanged).

import (
	"context"
	"strings"

	"dixie/internal/creatures"
)

func init() {
	register(&Command{
		Name: "creature-graph",
		Opts: []Opt{Bool("--dry-run"), Str("--types", "concept,artifact,creature")},
		Run:  runCreatureGraph,
	})
}

// creatureRule is the extraction prompt's extra rule in an area with the creatures module.
const creatureRule = `- An animal that is reported but not described by science, or a creature of folklore told of as an animal ` +
	`(Bigfoot, a lake monster, a black dog, the thylacine as a survivor), is type "creature"; use its usual name. ` +
	`A known species named as such is a "concept".`

// graphTypes is the extraction's type list: Python's, plus "creature" with the creatures module.
func (e *Env) graphTypes() []string {
	if !e.Creatures {
		return entityTypes
	}
	return append(append([]string{}, entityTypes...), creatures.EntityType)
}

// graphPrompt is the extraction prompt for one unit of text (before {text} is filled).
func (e *Env) graphPrompt() string {
	p := strings.NewReplacer("{types}", strings.Join(e.graphTypes(), ", "), "{rels}", strings.Join(suggestedRelations, ", ")).
		Replace(extractPrompt)
	if e.Creatures {
		p = strings.Replace(p, "\n\nTEXT:\n", "\n"+creatureRule+"\n\nTEXT:\n", 1)
	}
	return p
}

// crGraph resolves extracted names to register creatures during one extraction (the register read once).
type crGraph struct {
	e        *Env
	register []creatures.Creature
	loaded   bool
}

// match is the register creature an extracted entity names: any name of the creature as a whole word inside a
// "creature" entity's name ("the Patterson Bigfoot"), or exactly (name or one of its aliases) for any other type,
// so that "Yeti expedition of 1951" stays an event.
func (g *crGraph) match(ctx context.Context, name, typ string, aliases []string) (*creatures.Creature, error) {
	if g == nil {
		return nil, nil
	}
	if !g.loaded {
		all, err := creatures.List(ctx, g.e.Pool, creatures.Filter{})
		if err != nil {
			return nil, err
		}
		g.register, g.loaded = all, true
	}
	if typ == creatures.EntityType {
		return creatures.Match(g.register, name), nil
	}
	if typ != "concept" && typ != "artifact" {
		return nil, nil
	}
	for _, n := range append([]string{name}, aliases...) {
		if c := creatures.MatchExact(g.register, n); c != nil {
			return c, nil
		}
	}
	return nil, nil
}

// upsert puts an extracted name on the creature's graph node: the node made if it has none, the name and
// aliases added to its aliases.
func (g *crGraph) upsert(ctx context.Context, c *creatures.Creature, name string, aliases []string, by string) (*gEntity, error) {
	id, err := creatureEntity(ctx, g.e, c, by)
	if err != nil {
		return nil, err
	}
	ent, err := g.e.gGet(ctx, id)
	if err != nil || ent == nil {
		return ent, err
	}
	var add []string
	for _, a := range append([]string{name}, aliases...) {
		if n := gNorm(a); n != "" {
			add = append(add, n)
		}
	}
	merged := gDedupe(append(append([]string{}, ent.Aliases...), add...), ent.Name)
	if strings.Join(merged, "\x00") != strings.Join(ent.Aliases, "\x00") {
		if _, err := g.e.Pool.Exec(ctx, "UPDATE entities SET aliases=$2, updated_at=now() WHERE id=$1", id, merged); err != nil {
			return nil, err
		}
		ent.Aliases = merged
	}
	return ent, nil
}

// creatureEntity is the creature's graph node id, made (creatures.EnsureEntity) when it has none or it was deleted.
func creatureEntity(ctx context.Context, e *Env, c *creatures.Creature, by string) (int64, error) {
	if c.EntityID != nil {
		var ok bool
		if err := e.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM entities WHERE id=$1)", *c.EntityID).Scan(&ok); err != nil {
			return 0, err
		}
		if ok {
			return *c.EntityID, nil
		}
	}
	return creatures.EnsureEntity(ctx, e.Pool, c, by)
}

// crMergePair is one node `creature-graph` merges (or would merge) into a register creature's node.
type crMergePair struct {
	EntityID   int64  `json:"entity_id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	CreatureID int64  `json:"creature_id"`
	Creature   string `json:"creature"`
	Into       int64  `json:"into"`
}

func runCreatureGraph(ctx context.Context, env *Env, a Args) (any, error) {
	dry := a.Bool("dry_run")
	var types []string
	for _, t := range strings.Split(a.Str("types"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			types = append(types, t)
		}
	}
	reg, err := creatures.List(ctx, env.Pool, creatures.Filter{})
	if err != nil {
		return nil, err
	}
	if len(reg) == 0 {
		env.Say("the creature register is empty: nothing to merge into")
		return map[string]any{"merged": 0, "dry_run": dry, "pairs": []crMergePair{}}, nil
	}
	own := map[int64]bool{} // the register's own nodes are never merged away
	for _, c := range reg {
		if c.EntityID != nil {
			own[*c.EntityID] = true
		}
	}
	rows, err := env.Pool.Query(ctx, `SELECT id, name, type, aliases, coalesce(attrs->>'creature_id', '') FROM entities
		WHERE type = ANY($1) ORDER BY id`, types)
	if err != nil {
		return nil, err
	}
	type cand struct {
		id          int64
		name, typ   string
		aliases     []string
		creatureRef string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.name, &c.typ, &c.aliases, &c.creatureRef); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pairs := []crMergePair{}
	for _, c := range cands {
		if own[c.id] || (c.typ == creatures.EntityType && c.creatureRef != "") {
			continue
		}
		var hit *creatures.Creature
		for _, n := range append([]string{c.name}, c.aliases...) {
			if hit = creatures.MatchExact(reg, n); hit != nil {
				break
			}
		}
		if hit == nil {
			continue
		}
		p := crMergePair{EntityID: c.id, Name: c.name, Type: c.typ, CreatureID: hit.ID, Creature: hit.Name}
		if hit.EntityID != nil {
			p.Into = *hit.EntityID
		}
		if !dry {
			into, err := creatureEntity(ctx, env, hit, "creature-graph")
			if err != nil {
				return nil, err
			}
			p.Into = into
			if into == c.id {
				continue
			}
			ok, err := mergeEntities(ctx, env, into, c.id)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		verb := "merged"
		if dry {
			verb = "would merge"
		}
		env.Sayf("%s #%d %q (%s) into the register's %s (creature #%d)", verb, c.id, c.name, c.typ, hit.Name, hit.ID)
		pairs = append(pairs, p)
	}
	if dry {
		env.Sayf("dry run: %d node(s) would be merged into register creatures; nothing changed", len(pairs))
	} else {
		env.Sayf("%d node(s) merged into register creatures", len(pairs))
	}
	return map[string]any{"merged": len(pairs), "dry_run": dry, "pairs": pairs}, nil
}
