package web

import (
	"fmt"
	"strings"
	"testing"
)

func TestTimelineWarnings(t *testing.T) {
	f := func(rel, basis string, y int) *tlFact { return &tlFact{Rel: rel, Basis: basis, Start: y, End: y} }
	facts := []*tlFact{f("works_for", "explicit", 1660), f("works_for", "explicit", 1952), f("works_for", "explicit", 1955),
		f("witnessed", "case", 1957), f("located_in", "explicit", 1960), f("works_for", "explicit", 1990), f("authored", "quote", 1900)}
	ws := tlWarnings("person", grObj{{"born", "1910"}}, "died in 1986", facts)
	var kinds []string
	for _, w := range ws {
		kinds = append(kinds, w.Kind)
	}
	if strings.Join(kinds, ",") != "before birth,after death,implausible span" { // as Python gives
		t.Errorf("warnings: %v", kinds)
	}
	more := append(append([]*tlFact{}, facts...), f("works_for", "explicit", 1953), f("works_for", "explicit", 1954),
		f("works_for", "explicit", 1956), f("works_for", "explicit", 1958))
	kinds = nil
	for _, w := range tlWarnings("person", nil, "", more) {
		kinds = append(kinds, w.Kind)
	}
	if strings.Join(kinds, ",") != "out of era,implausible span" {
		t.Errorf("warnings: %v", kinds)
	}
	if got := tlActiveRange(facts); fmt.Sprint(got) != "[1660 1990]" {
		t.Errorf("active: %v", got)
	}
	if tlCaseYear(nil, "Socorro", nil, []string{"1964-04-24", "1964", "1965"}) != 1964 ||
		tlCaseYear(nil, "Socorro", nil, []string{"1964", "1965"}) != 0 {
		t.Error("case year")
	}
	if tlQuoteYear("in 1966 and 1966", 0) != 1966 || tlQuoteYear("1966 or 1967", 0) != 0 || tlQuoteYear("1966 or 1990", 1970) != 1966 {
		t.Error("quote year")
	}
}
