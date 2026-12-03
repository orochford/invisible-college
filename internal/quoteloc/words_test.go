package quoteloc

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// a page of a sighting table as OCR reads it: column by column
const tablePage = "SIGHTINGS OF UNIDENTIFIED OBJECTS\nObserver's Name\nF. Jo Smith\nL. D. Jamison\nD. A. Houser\n" +
	"R. K. Moore\nJ. P. Wells\nC. E. Dunn\nOccupation\nFarmer\nHousewife\nPolice Officer\nRailroad Employee\nPilot\n" +
	"Student\nObserved from\nAir\nGround\nGround\nAutomobile\nGround\nAir\nTime\n2130\n0945\n1615\n"

const houserQuote = "Observer's Name D. A. Houser Occupation Railroad Employee Observed from Ground"

func TestWordsTableRow(t *testing.T) {
	pages := []Page{{74, "Some covering letter about the enclosed reports."}, {75, tablePage}, {76, "Page 3 of the list."}}
	m, ok := Locate(pages, houserQuote, ip(74))
	if !ok || m.Stage != "words" || m.Page != 75 || m.Score != 1 {
		t.Fatalf("got %+v %v, want words on page 75", m, ok)
	}
	// a number must be there too
	m, ok = Locate(pages, "D. A. Houser, Railroad Employee, observed from Ground at 2130", nil)
	if !ok || m.Stage != "words" || m.Page != 75 {
		t.Fatalf("with a number: %+v %v", m, ok)
	}
	if m, ok := Locate(pages, "D. A. Houser, Railroad Employee, observed from Ground at 2145", nil); ok {
		t.Fatalf("a number not on the page matched: %+v", m)
	}
}

func TestWordsTiesGoToHint(t *testing.T) {
	pages := []Page{{1, tablePage}, {2, tablePage}, {3, tablePage}}
	m, ok := Locate(pages, houserQuote, ip(2))
	if !ok || m.Stage != "words" || m.Page != 2 {
		t.Fatalf("got %+v %v, want page 2", m, ok)
	}
	m, ok = Locate(pages, houserQuote, nil)
	if !ok || m.Page != 1 {
		t.Fatalf("no hint: got %+v %v, want the first page", m, ok)
	}
}

func TestWordsBestShare(t *testing.T) {
	// 10 distinctive words: one plain word may be missing; the page with all of them wins over the hinted one
	q := "The witness Harold Becker said the luminous cigar shaped craft hovered silently above Lake Winnebago"
	full := "Becker Harold\nluminous\ncraft\ncigar shaped\nhovered silently\nabove\nLake Winnebago\nwitness"
	short := strings.Replace(full, "silently", "", 1)
	m, ok := Locate([]Page{{1, short}, {2, full}}, q, ip(1))
	if !ok || m.Stage != "words" || m.Page != 2 || m.Score != 1 {
		t.Fatalf("got %+v %v, want page 2, score 1", m, ok)
	}
	m, ok = Locate([]Page{{1, short}}, q, nil)
	if !ok || m.Stage != "words" || m.Score >= 1 || m.Score < 0.9 {
		t.Fatalf("one plain word missing: got %+v %v", m, ok)
	}
}

func TestWordsNegatives(t *testing.T) {
	cases := []struct {
		name  string
		pages []Page
		quote string
	}{
		{"the right occupation words but a different name",
			[]Page{{75, strings.Replace(tablePage, "D. A. Houser", "R. T. Hoover", 1)}}, houserQuote},
		{"the words split over two pages",
			[]Page{{75, "Observer's Name\nF. Jo Smith\nL. D. Jamison\nD. A. Houser\nR. K. Moore\nJ. P. Wells\nC. E. Dunn\n"},
				{76, "Occupation\nFarmer\nHousewife\nPolice Officer\nRailroad Employee\nPilot\nStudent\nObserved from\nAir\n" +
					"Ground\nGround\nAutomobile\n"}}, houserQuote},
		{"the words split over two pages, the second page's words quoted first",
			[]Page{{75, "Railroad Employee, observed from the Ground near Elkhart"}, {76, "D. A. Houser was the observer"}},
			"D. A. Houser, observer: Railroad Employee near Elkhart, observed from Ground"},
		{"common words only (fewer than five distinctive words)",
			[]Page{{1, "the light was seen in the sky and then it was gone over the hill as they watched it move"}},
			"they watched the light in the sky move over the hill"},
		{"a name but fewer than five distinctive words",
			[]Page{{1, "the light over the hill was seen by Smith"}}, "Smith saw the light over the hill"},
		{"a long page of common words missing one name",
			[]Page{{1, "The witness said that the bright light hovered over the field near the farm for several " +
				"minutes, then moved slowly toward the river and vanished. Police officers and neighbours also " +
				"reported strange sounds and a smell of sulphur near the barn that evening."}},
			"Police officers said the bright light hovered over the field near the Kowalski farm then vanished toward the river"},
		{"the words thinly spread over a long page",
			[]Page{{1, "D. A. Houser " + strings.Repeat("filler ", 200) + "Railroad Employee " + strings.Repeat("filler ", 250) +
				"Observer's Name Occupation observed from Ground"}}, houserQuote},
		{"a short quote with one plain word missing",
			[]Page{{1, "railroad employee observed ground farmer"}},
			"Railroad employee observed from the ground at the farmhouse"},
	}
	for _, c := range cases {
		if m, ok := Locate(c.pages, c.quote, nil); ok {
			t.Errorf("%s: matched %+v", c.name, m)
		}
	}
}

func TestWordsOf(t *testing.T) {
	got := map[string]bool{}
	for _, w := range wordsOf("The object hovered. Then Mr. Houser saw it over Ely at 9 pm; Observer's Name: Smith") {
		got[w.t] = w.required
	}
	want := map[string]bool{"object": false, "hovered": false, "houser": true, "ely": true, "9": true,
		"observer": false, "name": false, "smith": true}
	for k, v := range want {
		if r, ok := got[k]; !ok || r != v {
			t.Errorf("%s: got %v (present %v), want required %v", k, r, ok, v)
		}
	}
	for _, k := range []string{"the", "then", "saw", "over", "mr", "pm"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s should not be a distinctive word", k)
		}
	}
}

// a dense catalogue page: every word of the quote is there, in other rows (dates, states, shapes repeat)
func TestWordsCataloguePage(t *testing.T) {
	cities := []string{"Columbus, OH", "Post Falls, ID", "North Myrtle Beach, SC", "Chicago, IL", "Salem, OR",
		"Austin, TX", "Tacoma, WA", "Denver, CO", "Orlando, FL", "Boulder, CO", "Nashua, NH", "Globe, AZ"}
	shapes := []string{"light", "changing", "triangle", "circle", "orb", "fireball", "disk"}
	r := rand.New(rand.NewPCG(1, 2))
	pick := func(xs ...string) string { return xs[r.IntN(len(xs))] }
	two := func(n int) string { return fmt.Sprintf("%02d", 1+r.IntN(n)) }
	var b strings.Builder
	for i := 0; i < 150; i++ {
		b.WriteString(pick("2013", "2014") + "-" + two(12) + "-" + two(28) + " · " + two(23) + ":" + pick("00", "15", "30", "45") +
			" · " + cities[r.IntN(len(cities))] + ", United States · " + shapes[r.IntN(len(shapes))] + " · " +
			pick("30 minutes", "5 minutes", "2 minutes", "1 hour") + " — " +
			pick("Orange lights in the sky", "Bright light moving fast", "Three objects hovering", "Lights over the town") + "\n")
	}
	page := b.String()
	q := "2014-06-11 · 02:30 · Myrtle Beach, SC, United States · triangle · 30 minutes — Orange lights over Myrtle Beach."
	d := NewDoc([]Page{{6, page}})
	if m, ok := d.Locate(q, nil); ok {
		t.Errorf("matched a catalogue page by chance: %+v", m)
	}
	// it is the chance test that turns it away, not the span or a missing word
	ws := wordsOf(q)
	idx := map[string]int{}
	for i, w := range ws {
		idx[w.t] = i
		if len(d.tokPos[w.t]) == 0 {
			t.Fatalf("%q is not on the page; the test page is wrong", w.t)
		}
	}
	span := d.wordsSpan(0, idx, len(ws))
	if span > WordsMaxSpan || d.wordsChance(0, idx, span) <= WordsChanceMax {
		t.Errorf("span %d, chance %g", span, d.wordsChance(0, idx, span))
	}
}

// The real page lost a column label to the scan ("Observed from" is missing): a label is printed once per column,
// so a missing label doesn't count against the quote; a missing name still does.
func TestWordsMissingLabel(t *testing.T) {
	page := strings.Replace(tablePage, "Observed from\n", "", 1)
	pages := []Page{{75, page}}
	if m, ok := Locate(pages, houserQuote, nil); !ok || m.Stage != "words" || m.Page != 75 {
		t.Fatalf("missing label: %+v %v", m, ok)
	}
	noName := strings.Replace(page, "D. A. Houser\n", "", 1)
	if m, ok := Locate([]Page{{75, noName}}, houserQuote, nil); ok {
		t.Fatalf("matched without the name: %+v", m)
	}
}
