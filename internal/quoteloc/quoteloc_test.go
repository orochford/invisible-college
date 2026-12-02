package quoteloc

import (
	"strings"
	"testing"
)

func ip(i int) *int { return &i }

func TestStages(t *testing.T) {
	book := []Page{
		{0, "Chapter One\n\nThe report reached the base at dawn."},
		{1, "On the night of 12 May the farmer saw a “bright, oval light” hovering over the barn for ten minutes. " +
			"His wife con-\nfirmed the sighting the next day, and the sheriff’s deputy—who arrived later—found nothing."},
		{2, "The object was described as consistingofdarkgraystationarytopand a rotating lower part, about thirty feet across."},
		{3, "Witnesses at the lake said the craft rose slowly above the trees and then, without a sound, it shot away to the\n"},
		{4, "north at tremendous speed, leaving a faint glow behind it in the evening sky.\nPage 5"},
		{5, "Th e pilot repor ted that the obj ect paced his aircraft for sev eral min utes before it turned east."},
		{6, "The newspaper wrote that hundreds of people watched the lights. The mayor gave a short speech about the town's " +
			"new library and the budget. Later that evening the lights returned over the harbour and hovered there for an hour."},
	}
	cases := []struct {
		name, quote   string
		hint          *int
		stage, via    string
		page, endPage int
		minScore      float64
	}{
		{"exact", "The report reached the base at dawn.", nil, "exact", "", 0, 0, 1},
		{"exact on the hinted page first", "the farmer saw", ip(1), "exact", "", 1, 1, 1},
		{"curly quotes, dashes and case", `the farmer saw a "bright, oval light" HOVERING over the barn`, nil, "normalised", "", 1, 1, 1},
		{"hyphenated line break", "His wife confirmed the sighting the next day", nil, "normalised", "", 1, 1, 1},
		{"apostrophe and dash", "the sheriff's deputy - who arrived later - found nothing", nil, "normalised", "", 1, 1, 1},
		{"lost word spaces", "consisting of dark gray stationary top and a rotating lower part", nil, "squashed", "", 2, 2, 1},
		{"spaces inside words (OCR)", "The pilot reported that the object paced his aircraft for several minutes", nil, "squashed", "", 5, 5, 1},
		{"over a page break", "it shot away to the north at tremendous speed", nil, "pagebreak", "normalised", 3, 4, 1},
		{"a few words differ", "witnesses at the lake said the craft rose very slowly above the tall trees and then without any sound", nil, "tokens", "", 3, 3, 0.8},
		{"ellipsis segments", "hundreds of people watched the lights … Later that evening the lights returned over the harbour", nil, "tokens", "", 6, 6, 0.99},
		{"three-dot ellipsis", "hundreds of people watched the lights... the lights returned over the harbour and hovered there", nil, "tokens", "", 6, 6, 0.99},
		{"a sentence left out without an ellipsis", "The newspaper wrote that hundreds of people watched the lights. Later that evening the lights returned over the harbour.", nil, "tokens", "", 6, 6, 0.99},
	}
	d := NewDoc(book)
	for _, c := range cases {
		m, ok := d.Locate(c.quote, c.hint)
		if !ok {
			t.Errorf("%s: not found", c.name)
			continue
		}
		if m.Stage != c.stage || m.Via != c.via || m.Page != c.page || m.EndPage != c.endPage || m.Score < c.minScore {
			t.Errorf("%s: got %+v, want stage %s/%s page %d-%d score >= %.2f", c.name, m, c.stage, c.via, c.page, c.endPage, c.minScore)
		}
	}
}

func TestSpans(t *testing.T) {
	pages := []Page{{7, "Intro. On 3 June a “silver disc” was seen over Ely. End."}}
	m, ok := Locate(pages, `a "silver disc" was seen over ely`, nil)
	if !ok || m.Stage != "normalised" {
		t.Fatalf("%+v %v", m, ok)
	}
	if got := string([]rune(pages[0].Text)[m.Start:m.End]); got != "a “silver disc” was seen over Ely" {
		t.Errorf("span %q", got)
	}
	m, ok = Locate(pages, "silver disc", nil)
	if !ok || m.Stage != "exact" || string([]rune(pages[0].Text)[m.Start:m.End]) != "silver disc" {
		t.Errorf("exact span %+v", m)
	}
	if m.Fuzzy() {
		t.Error("an exact match is not fuzzy")
	}
	// over a page break: starts on the first page, ends on the second
	pb := []Page{{0, "the object hovered above"}, {1, "the water tower for an hour"}}
	m, ok = Locate(pb, "hovered above the water tower", nil)
	if !ok || m.Stage != "pagebreak" || m.Page != 0 || m.EndPage != 1 || pb[0].Text[m.Start:] != "hovered above" || pb[1].Text[:m.End] != "the water tower" {
		t.Errorf("page break %+v", m)
	}
}

func TestHintPreferred(t *testing.T) {
	pages := []Page{{0, "a light hovered over the field near the river"}, {1, "x"}, {2, "a light hovered over the field near the river"}}
	for _, h := range []int{0, 2} {
		m, ok := Locate(pages, "A light hovered over the field near the river!", &h)
		if !ok || m.Page != h {
			t.Errorf("hint %d: %+v", h, m)
		}
	}
}

// Near misses: none of these may count as found.
func TestNegatives(t *testing.T) {
	pages := []Page{
		{0, "The witness said that the light was very bright and that it moved slowly to the west over the hills."},
		{1, "In 1952 the Air Force received many reports from pilots who saw lights over Washington at night."},
		{2, "sudden dis 3 appearance i page 20 the l ght w s ver bri ht ov r the hil s 4 , . ; 7 ii"},
		{3, "Lights were seen over the base on 12 March 1967. It was watched for more than two hours by the guards."},
	}
	cases := []struct{ name, quote string }{
		{"different content, common words", "the witness said that the object was very large and that it hovered over the lake"},
		{"words present but scattered", "the light moved over the Air Force pilots at night"},
		{"same words, other order", "west the to slowly moved it that and bright very was light the"},
		{"OCR debris page", "the light was very bright over the hills and then suddenly disappeared from view"},
		{"short phrase that recurs elsewhere", "lights over Paris"},
		{"short quote, fuzzy not allowed", "Lights seen over base"},
		{"other date and place", "Lights were seen over the airfield on 14 April 1968."},
		{"half the words", "In 1957 the Navy received several reports from sailors who saw objects over Norfolk by day."},
		{"short paraphrase of a common phrase", "remained for more than two hours"},
		{"one long-enough segment missing, the rest too short", "Lights were seen ... above ... the airfield"},
		{"empty", "   "},
		{"punctuation only", "… — …"},
	}
	d := NewDoc(pages)
	for _, c := range cases {
		if m, ok := d.Locate(c.quote, nil); ok {
			t.Errorf("%s: found %+v", c.name, m)
		}
	}
	if _, ok := Locate(nil, "anything at all here", nil); ok {
		t.Error("no pages: found")
	}
}

func TestMinimumLength(t *testing.T) {
	// a short quote is found exactly or normalised, but never loosely
	pages := []Page{{0, "a bright light appeared"}}
	if _, ok := Locate(pages, "bright light", nil); !ok {
		t.Error("exact short quote not found")
	}
	if _, ok := Locate(pages, "a brite light appeared", nil); ok {
		t.Error("a short quote matched loosely")
	}
	if _, ok := Locate([]Page{{0, "abrightlightappeared"}}, "a bright light", nil); ok {
		t.Error("a short quote matched with spaces squashed")
	}
	if _, ok := Locate([]Page{{0, "abrightlightappearedoverthehill"}}, "a bright light appeared over the hill", nil); !ok {
		t.Error("a long enough quote should match with spaces squashed")
	}
}

func TestNormalise(t *testing.T) {
	for in, want := range map[string]string{
		"The ﬁre—“bright”":     "the fire bright",
		"sight-\ning":          "sighting",
		"Smith-\nJones":        "smith jones",
		"well-known":           "well known",
		"  Ｆｕｌｌ  width­ text ": "full width text",
	} {
		if got := Normalise(in); got != want {
			t.Errorf("Normalise(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRankPages(t *testing.T) {
	pages := []Page{{0, "the the the and of"}, {1, "Socorro patrolman Zamora saw a flame"}, {2, "nothing here about it"},
		{3, "Zamora reported the egg shaped craft at Socorro"}}
	got := NewDoc(pages).RankPages("Lonnie Zamora saw an egg-shaped craft near Socorro", 3)
	if len(got) == 0 || got[0] != 3 {
		t.Errorf("RankPages = %v", got)
	}
	for _, p := range got {
		if p == 0 || p == 2 {
			t.Errorf("RankPages picked page %d: %v", p, got)
		}
	}
}

func TestFragments(t *testing.T) {
	table := "DOW-UAP-D17 ~ ' . : NO. LOCATION\nI 3 ;\n1 1949 ' 08 .\nUnk\nrn lt Ft. Knox Ky 12\n2 ob-\njocts\nWESTWARD lO MPH\nfaded from\nnone stated cl\nsilver\nBRIGHT orange tl\nview\n7 . i"
	pages := []Page{{57, "Other page about something else entirely."}, {58, table}, {59, "silver view faded from Unk"}}
	m, ok := Locate(pages, "Unk 2 ob- jects ... faded from ... silver ... view", nil)
	if !ok || m.Stage != "fragments" || m.Page != 58 || m.Score < 0.9 || !m.Fuzzy() {
		t.Fatalf("table row: %+v %v", m, ok)
	}
	if got := string([]rune(table)[m.Start:m.End]); !strings.HasPrefix(got, "Unk") || !strings.HasSuffix(got, "view") {
		t.Errorf("span %q", got)
	}
	// the stored text of the real page (sighting 12831): cells among OCR debris, "view" read as "Jvicw"
	real := "Page 37\n-- ··-\n.....,- .... ....\nUnk\n2 ob-\nI.;xccssive\nI.\n!'\n•jH ev1 Hox i e o\n!!above\n.\nIj\njocts\n!mts\ni\n" +
		"dime at\nto jet\n!faded from\nj\n•\nI\n•\n•~\n.· .......-...1..·····.......... l ...........11:·.. -·..·· - ....\n10\nr\n1\n" +
		"zon.....,.!.·--· ·-·-·....·..·-······· .silver ............... L ...........-.J·-·- ..- ,\nI\n" +
		"............. ~.~~ '.s ..l en-.... fli.gh~-·····-·Jvicw __.................J. .............\n21 Ear 1300! 1 IUnk"
	if m, ok := Locate([]Page{{57, "x"}, {58, real}}, "Unk 2 ob- jects ... faded from ... silver ... view", nil); !ok || m.Stage != "fragments" || m.Page != 58 {
		t.Errorf("real table row: %+v %v", m, ok)
	}
	// pipes as separators, a number that must match exactly
	if m, ok := Locate([]Page{{0, "Case 47\nnear Dayton\nOhio\nround object\nred"}}, "Case 47 | near Dayton | round object | red", nil); !ok || m.Stage != "fragments" && m.Stage != "tokens" {
		t.Errorf("pipes: %+v %v", m, ok)
	}

	far := strings.Repeat("filler words here ", 120) // about 2,000 characters
	for _, c := range []struct {
		name  string
		pages []Page
		quote string
	}{
		{"cells on different pages", []Page{{0, "Unk 2 objects"}, {1, "faded from"}, {2, "silver view"}},
			"Unk 2 ob- jects ... faded from ... silver ... view"},
		{"cells out of order", []Page{{0, "silver\nview\nfaded from\nUnk\n2 objects"}},
			"Unk 2 ob- jects ... faded from ... silver ... view"},
		{"cells beyond the window", []Page{{0, "Unk\n2 objects\n" + far + "faded from\nsilver\nview"}},
			"Unk 2 ob- jects ... faded from ... silver ... view"},
		{"two cells missing", []Page{{0, "Unk\n2 objects\nfaded from\nnothing here"}},
			"Unk 2 ob- jects ... faded from ... silver ... view"},
		{"a cell missing of three", []Page{{0, "Unk\n2 objects\nfaded from\nnothing here"}},
			"Unk 2 ob- jects ... faded from ... silver"},
		{"a number differs", []Page{{0, "Unk\n3 objects\nfaded from\nsilver\nview"}},
			"Unk 2 ob- jects ... faded from ... silver ... view"},
		{"two fragments only", []Page{{0, "bright light\nhovering over the barn"}}, "bright light ... hovering over the barn"},
		{"too few letters", []Page{{0, "a\nb c\nd"}}, "a ... b c ... d"},
		{"mostly loose matches", []Page{{0, "Unk\nobjocts\nfadod frum\nsilvor\nviow"}},
			"Unk ... objects ... faded from ... silver ... view"},
	} {
		// the fragments stage on its own (where the text is clean, an earlier stage may rightly find it)
		if m, ok := NewDoc(c.pages).fragments(c.quote, nil); ok {
			t.Errorf("%s: found %+v", c.name, m)
		}
	}
}
