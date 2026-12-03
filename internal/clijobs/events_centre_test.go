package clijobs

import (
	"math"
	"testing"
)

func TestEventCentre(t *testing.T) {
	at := func(la, lo float64) *sighting { return &sighting{lat: &la, lon: &lo} }
	// Five reports near Mount Rainier, three geocoded to Washington DC, one to the middle of the US.
	pool := []*sighting{at(38.895, -77.036), at(46.85, -121.76), at(46.85, -121.76), at(38.895, -77.036), at(46.72, -122.19),
		at(39.78, -100.45), at(46.85, -121.76), at(38.895, -77.036), at(46.80, -121.90)}
	la, lo, ok := eventCentre(pool)
	if !ok || kmBetween(la, lo, 46.85, -121.76) > 30 {
		t.Errorf("centre %.3f, %.3f: should be near Mount Rainier", la, lo)
	}
	if _, _, ok := eventCentre(nil); ok {
		t.Error("no reports, no centre")
	}
	la, lo, _ = eventCentre([]*sighting{at(10, 20)})
	if math.Abs(la-10) > 1e-9 || math.Abs(lo-20) > 1e-9 {
		t.Errorf("one report: %v %v", la, lo)
	}
}

func TestInState(t *testing.T) {
	s := func(v string) *string { return &v }
	us := s("United States")
	for _, c := range []struct {
		label, loc, region string
		country            *string
		ok                 bool
	}{
		{"2020, Boyd Street, Dallas, Dallas County, Texas, 75224, United States", "Indianapolis, Indiana (South-Central part), 2020 Boyd St", "Indiana", us, false},
		{"Indianapolis, Marion County, Indiana, United States", "Indianapolis, Indiana", "Indiana", us, true},
		{"Baseball Stadium, Tampa, Hillsborough County, Florida, 33620, United States", "Great Falls, Montana, baseball stadium", "", us, false},
		{"Washington, United States", "Maury Island", "State of Washington", us, true},
		{"Kingston, South Kingstown, Rhode Island, 02881, United States", "Kingston", "Washington", us, false},
		{"Califórnia, Paraná, Brazil", "Duas Pontes", "California", s("Brazil"), true},
		{"Some Town, Ohio, United States", "Some Town", "", us, true}, // names no state
		{"West Virginia, United States", "x", "Virginia", us, false},
		{"United States", "Washington", "", us, true}, // the country itself
	} {
		if got := inState(c.label, s(c.loc), s(c.region), c.country); got != c.ok {
			t.Errorf("%q for %q/%q: %v, want %v", c.label, c.loc, c.region, got, c.ok)
		}
	}
}

func TestNamedIn(t *testing.T) {
	for _, c := range []struct {
		label, place string
		ok           bool
	}{
		{"Rendlesham Forest, East Suffolk, Suffolk, England, United Kingdom", "Rendlesham Forest", true},
		{"Adler Planetarium, 1300, South Lake Shore Drive, Chicago", "Adler Planetarium, Chicago, Illinois", true},
		{"Sixty Café, Via delle Cave, Rome, Italy", "sixty-five miles from Rome", false},
		{"His Atrium, 214, West Main Street", "his home (bathroom window, facing west)", false},
		{"Flight, Columbus People Trail, Columbus", "in flight", false}, // one word: too weak
	} {
		if got := namedIn(c.label, c.place); got != c.ok {
			t.Errorf("namedIn(%q, %q) = %v", c.label, c.place, got)
		}
	}
}
