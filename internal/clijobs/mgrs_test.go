package clijobs

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os/exec"
	"strings"
	"testing"
)

// TestMGRSAgainstPython converts random grid references with Python's mgrs (GeoTrans) and with Go, and wants the
// same errors and positions within 1e-7 degrees (about a centimetre).
func TestMGRSAgainstPython(t *testing.T) {
	py := venvPython(t)
	r := rand.New(rand.NewSource(7))
	letters := "ABCDEFGHJKLMNPQRSTUVWXYZ"
	bands := "CDEFGHJKLMNPQRSTUVWX"
	var refs []string
	for i := 0; i < 3000; i++ {
		zone := 1 + r.Intn(60)
		if i%50 == 0 {
			zone = r.Intn(70)
		}
		prec := r.Intn(6)
		d := ""
		for j := 0; j < 2*prec; j++ {
			d += string(rune('0' + r.Intn(10)))
		}
		if i%40 == 1 {
			d += "1" // odd digit count
		}
		refs = append(refs, fmt.Sprintf("%d%c%c%c%s", zone, bands[r.Intn(len(bands))], letters[r.Intn(len(letters))],
			letters[r.Intn(len(letters))], d))
	}
	refs = append(refs, "37SFU271345", "18SUJ2337106519", "4QFJ12345678", "31NAA6602100000", "1CAA0000000000", "33XVG1234")
	in, _ := json.Marshal(refs)
	cmd := exec.Command(py, "-W", "ignore", "-c", `
import json, sys, mgrs
m = mgrs.MGRS()
out = []
for s in json.loads(sys.stdin.read()):
    try:
        out.append(list(m.toLatLon(s)))
    except Exception:
        out.append(None)
print(json.dumps(out))
`)
	cmd.Stdin = strings.NewReader(string(in))
	b, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var want [][]float64
	json.Unmarshal(b, &want)
	bad := 0
	for i, s := range refs {
		lat, lon, err := mgrsToLatLon(s)
		w := want[i]
		switch {
		case w == nil && err == nil:
			t.Errorf("%s: Python fails, Go gives %f,%f", s, lat, lon)
		case w != nil && err != nil:
			t.Errorf("%s: Go fails, Python gives %v", s, w)
		case w != nil && (math.Abs(w[0]-lat) > 1e-7 || math.Abs(w[1]-lon) > 1e-7):
			t.Errorf("%s: py %v, go %.10f,%.10f", s, w, lat, lon)
		default:
			continue
		}
		if bad++; bad > 15 {
			t.FailNow()
		}
	}
}
