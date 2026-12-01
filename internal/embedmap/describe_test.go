package embedmap

import (
	"slices"
	"strings"
	"testing"
)

// The grounding check: names and numbers in an answer must appear in the samples; generic words may begin a
// sentence; a decade needs a year of that decade.
func TestUngrounded(t *testing.T) {
	src := strings.ToLower(`Navy pilots off San Diego tracked a Tic Tac object in 2004. The F/A-18 crews reported it again in 2021.
		Report of the Nimitz carrier group 1958`)
	for _, c := range []struct {
		text string
		bad  []string
	}{
		{"Navy pilot encounters, 2004–2021. Accounts by Navy crews of a Tic Tac object near San Diego.", nil},
		{"Mostly scanning debris. Garbled text with a few readable words.", nil},
		{"Navy encounters of the 1950s. Pilots describe objects.", nil},
		{"Navy encounters of the 1960s. Pilots describe objects.", []string{"1960s"}},
		{"Roswell crash accounts, 1947. Accounts of the Roswell crash.", []string{"1947", "Roswell"}},
		{"Navy pilots and AARO. Reports to AARO by Navy pilots.", []string{"AARO"}},
		{"Mostly French text. Readable French passages.", nil},
		{"Nimitz carrier reports. The Nimitz group's reports.", nil},
		{"Tracked objects, 12 cases. Twelve objects.", []string{"12", "Twelve"}},
		{"Hynek's classification. Interviews.", []string{"Hynek's"}},
		// ordinary words may begin a sentence; names and acronyms may not
		{"Declassified Navy files. Heavily garbled scans; Exotic objects. Internal memos. Sensor video. Timestamped frames.", nil},
		{"Patterson film. CIA memos.", []string{"Patterson", "CIA"}},
	} {
		if got := Ungrounded(c.text, src); !slices.Equal(got, c.bad) {
			t.Errorf("Ungrounded(%q) = %v, want %v", c.text, got, c.bad)
		}
	}
}

func TestParseDescription(t *testing.T) {
	d, ok := ParseDescription("<think>hmm</think>```json\n{\"name\": \"Mostly copyright pages\", \"description\": \"Publishers' notices.\", \"kind\": \"boilerplate\"}\n```")
	if !ok || d.Name != "Mostly copyright pages" || d.Kind != KindBoilerplate {
		t.Fatalf("%+v %v", d, ok)
	}
	if d, ok = ParseDescription(`{"name": "X y", "description": "Z.", "kind": "weird"}`); !ok || d.Kind != KindTopic {
		t.Fatalf("%+v %v", d, ok)
	}
	for _, bad := range []string{"no json", `{"name": "", "description": "x"}`, `{"name": "one two three four five six seven eight", "description": "x"}`,
		`{"name": "x y", "description": ""}`} {
		if _, ok := ParseDescription(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestGarbled(t *testing.T) {
	if Garbled("The witness saw a bright light moving slowly over the hills before it vanished.") {
		t.Error("clean text called garbled")
	}
	if !Garbled("t;h ,,e wi~ ##s %% 1l1 rn ^^ fjq ~~ .' xz ;; |l| -- ~~ th") {
		t.Error("debris not called garbled")
	}
}

// Samples: the nearest first, at most perDoc from one document, then spread ones further out; dead points skipped.
func TestRegionSamples(t *testing.T) {
	var pos []float32
	var docs []int32
	for i := 0; i < 40; i++ { // one region along x: point i at distance i
		pos = append(pos, float32(i), 0, 0)
		docs = append(docs, int32(i/3)) // three points per document
	}
	cl := []Cluster{{X: 0}}
	got := RegionSamples(pos, docs, cl, 4, 2, 2, func(i int) bool { return i != 1 })
	if len(got) != 1 {
		t.Fatal(got)
	}
	want := []int{0, 2, 3, 4} // 1 is dead; document 0 = points 0-2, so at most two of them
	if !slices.Equal(got[0][:4], want) || len(got[0]) != 6 || got[0][4] < 10 || got[0][5] < 30 {
		t.Fatalf("samples %v", got[0])
	}
	if p := DescribePrompt([]string{"orb"}, []Sample{{Title: "T", Year: 1997, Text: "a  b\n c"}}); !strings.Contains(p, "[1] \"T\" (1997)\na b c") ||
		!strings.Contains(p, "orb") {
		t.Fatalf("prompt: %s", p)
	}
}
