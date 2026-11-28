package clijobs

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// pyPure runs a Python snippet that reads JSON on stdin and prints JSON: pure functions only (difflib, the
// text helpers of dixie.retelling / graph_audit), no database, no .env.
func pyPure(t *testing.T, code string, in any) any {
	t.Helper()
	b, _ := json.Marshal(in)
	cmd := exec.Command(venvPython(t), "-c", "import sys, json\n"+code)
	cmd.Dir = repoDir()
	cmd.Stdin = bytes.NewReader(b)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s", err, errb.String())
	}
	var v any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatalf("python output: %v\n%s", err, out.String())
	}
	return v
}

func randWords(r *rand.Rand, n, vocab int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = string(rune('a' + r.Intn(vocab)))
		if r.Intn(4) == 0 {
			out[i] += "x"
		}
	}
	return out
}

func TestSequenceMatcherParity(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	type pair struct {
		A, B     []string
		Autojunk bool
	}
	var cases []pair
	for i := 0; i < 300; i++ {
		na, nb := r.Intn(60), r.Intn(60)
		if i%10 == 0 {
			na, nb = 150+r.Intn(300), 200+r.Intn(300) // long enough for autojunk's popular elements
		}
		v := 2 + r.Intn(8)
		a, b := randWords(r, na, v), randWords(r, nb, v)
		if i%3 == 0 && na > 10 { // a shared run
			b = append(append(b[:len(b)/2:len(b)/2], a[2:min(len(a), 2+r.Intn(30))]...), b[len(b)/2:]...)
		}
		cases = append(cases, pair{a, b, i%2 == 0})
	}
	got := pyPure(t, `
from difflib import SequenceMatcher
out = []
for c in json.load(sys.stdin):
    sm = SequenceMatcher(None, c["A"], c["B"], autojunk=c["Autojunk"])
    m = sm.find_longest_match(0, len(c["A"]), 0, len(c["B"]))
    out.append({"m": list(m), "blocks": [list(x) for x in sm.get_matching_blocks()], "ratio": sm.ratio()})
print(json.dumps(out))`, cases).([]any)
	for i, c := range cases {
		sm := newSeqMatcher(c.A, c.B, c.Autojunk)
		m := sm.findLongestMatch(0, len(c.A), 0, len(c.B))
		var blocks []any
		for _, x := range sm.matchingBlocks() {
			blocks = append(blocks, []any{float64(x.a), float64(x.b), float64(x.size)})
		}
		want := got[i].(map[string]any)
		if !reflect.DeepEqual(want["m"], []any{float64(m.a), float64(m.b), float64(m.size)}) ||
			!reflect.DeepEqual(want["blocks"], blocks) || want["ratio"] != sm.ratio() {
			t.Fatalf("case %d: py %v\n go m=%v blocks=%v ratio=%v", i, want, m, blocks, sm.ratio())
		}
	}
}

var textSamples = []string{
	"The object was seen at l952 hours by Capt. Ruppelt; it hovered 1O minutes over the|field.",
	"Zamora saw a shiny ob-\n  ject near Socorro, New Mexico — “egg shaped”, with two small figures in white coveralls.",
	"Ça s'est passé à Valensole, près de Digne: M. Masse a vu un engin ovoïde. Ｆｕｌｌｗｉｄｔｈ ﬁne ½",
	"Keyhoe (1953) wrote that the Air Force had   evidence; see Keyhoe, Flying Saucers from Outer Space, 1953, p. 12.",
	"İstanbul 1979 report: the lights l2 l 3 lO 5O 50O ÖO 1O_ x1O.",
	"",
}

func TestRetellingTextHelpersParity(t *testing.T) {
	type in struct{ Texts []string }
	got := pyPure(t, `
from dixie import retelling as rt
from dixie.graph_audit import fold
texts = json.load(sys.stdin)["Texts"]
out = {"norm": [rt.norm_words(x) for x in texts], "fold": [fold(x) for x in texts],
       "window": [rt.window(x * 40, "the Air Force had evidence; see Keyhoe, Flying Saucers") for x in texts],
       "excerpt": [rt._excerpt(x, " ".join(rt.norm_words(x)[2:9])) for x in texts],
       "cmp": [rt.compare(a, b) for a in texts for b in texts]}
print(json.dumps(out))`, in{textSamples}).(map[string]any)
	for i, x := range textSamples {
		if w := normWords(x); !reflect.DeepEqual(toAny(w), anyList(got["norm"].([]any)[i])) {
			t.Errorf("normWords(%q):\n py %v\n go %v", x, got["norm"].([]any)[i], w)
		}
		if f := fold(x); f != got["fold"].([]any)[i] {
			t.Errorf("fold(%q):\n py %q\n go %q", x, got["fold"].([]any)[i], f)
		}
		if w := passageWindow(strings.Repeat(x, 40), "the Air Force had evidence; see Keyhoe, Flying Saucers"); w != got["window"].([]any)[i] {
			t.Errorf("window %d differs", i)
		}
		nw := normWords(x)
		run := strings.Join(nw[min(2, len(nw)):min(9, len(nw))], " ")
		if e := excerpt(x, run); e != got["excerpt"].([]any)[i] {
			t.Errorf("excerpt %d:\n py %q\n go %q", i, got["excerpt"].([]any)[i], e)
		}
	}
	k := 0
	for _, a := range textSamples {
		for _, b := range textSamples {
			c := comparePassages(a, b)
			w := got["cmp"].([]any)[k].(map[string]any)
			if w["words"] != float64(c.words) || w["score"] != c.score || w["text"] != c.text {
				t.Errorf("compare %d: py %v go %+v", k, w, c)
			}
			k++
		}
	}
}

func toAny(xs []string) []any {
	out := []any{}
	for _, x := range xs {
		out = append(out, x)
	}
	return out
}

func anyList(v any) []any {
	if v == nil {
		return []any{}
	}
	return v.([]any)
}

var auditEntities = []map[string]any{
	{"name": "Michael Collins", "type": "person", "aliases": []string{"Mike Levine", "Collins, Michael", "M. Collins", "the witness", "he"}},
	{"name": "Neil Armstrong", "type": "person", "aliases": []string{"Mary Lou Armstrong", "N. Armstrong", "Armstrong, Neil"}},
	{"name": "J. Allen Hynek", "type": "person", "aliases": []string{"Dr. Hynek", "Josef Allen Hynek", "Hynek, J. Allen", "Allen Hynek"}},
	{"name": "Jacques Vallée", "type": "person", "aliases": []string{"Jacques Vallee", "J. Valle", "Jacques Valée", "ten-year old boy"}},
	{"name": "the committee", "type": "org", "aliases": []string{"Condon Committee", "Robertson Panel", "Durant Report", "Project Sign Staff"}},
	{"name": "Subject", "type": "person", "aliases": []string{"Bob Lazar", "Robert Lazar", "Travis Walton", "Betty Hill"}},
	{"name": "Project Blue Book", "type": "program", "aliases": []string{"Grudge", "Project Sign", "Twinkle", "Saucer study", "Air Force study",
		"Moon Dust", "Magnet", "Mogul", "Stork", "Bear", "BB", "Battelle"}},
	{"name": "Donald Keyhoe", "type": "person", "aliases": []string{"Keyhoe", "Major Keyhoe", "Kehoe, Donald", "Donald E. Keyhoi"}},
	{"name": "AATIP", "type": "program", "aliases": []string{"Advanced Aerospace Threat Identification Program", "AAWSAP"}},
	{"name": "unknown pilot", "type": "person", "aliases": []string{"Swedish Air Force pilot", "the pilots", "an observer"}},
}

func TestCheckEntityParity(t *testing.T) {
	got := pyPure(t, `
from dixie.graph_audit import check_entity, person_name, same_surname
out = []
for e in json.load(sys.stdin):
    out.append({"problems": check_entity(e), "names": [person_name(n) for n in [e["name"]] + e["aliases"]],
                "same": [same_surname(e["name"], n) for n in e["aliases"]]})
print(json.dumps(out))`, auditEntities).([]any)
	for i, e := range auditEntities {
		ae := auditEntity{e["name"].(string), e["type"].(string), e["aliases"].([]string)}
		g := jsonRound(checkEntity(ae))
		w := got[i].(map[string]any)
		if !reflect.DeepEqual(anyList(g), anyList(w["problems"])) {
			t.Errorf("%s:\n py %v\n go %v", ae.name, w["problems"], g)
		}
		for j, n := range append([]string{ae.name}, ae.aliases...) {
			p, ok := personName(n)
			var gv any
			if ok {
				gv = []any{p.first, p.sur}
			}
			if !reflect.DeepEqual(gv, w["names"].([]any)[j]) {
				t.Errorf("person_name(%q): py %v go %v", n, w["names"].([]any)[j], gv)
			}
		}
		for j, n := range ae.aliases {
			if sameSurname(ae.name, n) != w["same"].([]any)[j] {
				t.Errorf("same_surname(%q, %q) differs", ae.name, n)
			}
		}
	}
}
