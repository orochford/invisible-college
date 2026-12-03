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
