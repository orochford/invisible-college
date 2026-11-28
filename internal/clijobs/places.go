package clijobs

import (
	"strings"
)

// Place-name cleaning shared by events and geocode (dixie/geocode.py clean_place).

var (
	reParens   = pyre(`\([^()]*\)`)
	reDistance = pyre(`(?i)\b(?:\d+|one|two|three|four|five|six|seven|eight|nine|ten|twelve|fifteen|twenty|thirty|forty|` +
		`fifty|a few|several)\s*(?:miles?|mi|km|kilometers?|nm|nautical miles?)\s+(?:[NSEW]{1,3}|north|south|east|west|` +
		`north-?east|north-?west|south-?east|south-?west)?\s*(?:of|from)\s+`)
	reSpaces = pyre(`\s+`)
	reLead   = pyre(`(?i)^(?:near|over|above|from|at|off|in|on|around|outside|vicinity of|ivo|the area of|` +
		`approximately|about|some)\s+`)
)

// cleanPlace: 'near Alice, Texas (the Smith farm)' -> 'Alice, Texas'.
func cleanPlace(location string) string {
	t := reParens.ReplaceAllLiteralString(location, " ")
	t = reDistance.ReplaceAllLiteralString(t, "")
	t = strings.Trim(reSpaces.ReplaceAllLiteralString(t, " "), " ,;.")
	for i := 0; i < 3; i++ {
		t = PyStrip(subFirst(reLead, t))
	}
	return t
}

// subFirst is re.sub for a pattern anchored at ^ (one replacement at most).
func subFirst(re interface{ FindStringIndex(string) []int }, s string) string {
	if loc := re.FindStringIndex(s); loc != nil {
		return s[:loc[0]] + s[loc[1]:]
	}
	return s
}

func strp(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
