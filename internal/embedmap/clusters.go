package embedmap

// Cluster labels for the map: k-means on the laid-out 3-D points (so the regions are the ones a reader sees), then
// each cluster's distinctive words by class-based TF-IDF over its passages' text (a word counts once per passage).
// No model is called. The page assigns every point to its nearest centre, so only the centres are stored.

import (
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"unicode"
)

// Cluster is one region of the map: its centre, size and the words that set it apart.
type Cluster struct {
	ID    int       `json:"id"`
	X     float32   `json:"x"`
	Y     float32   `json:"y"`
	Z     float32   `json:"z"`
	N     int       `json:"n"`
	Label string    `json:"label"`
	Terms []string  `json:"terms"`
	R     float32   `json:"r"` // the median distance of its points from the centre
	Score []float64 `json:"-"`
	// Written by a language model from sample passages (describe.go); empty until then.
	Name    string  `json:"name,omitempty"`
	Desc    string  `json:"desc,omitempty"`
	Kind    string  `json:"kind,omitempty"`    // topic, ocr_noise or boilerplate
	Samples []int32 `json:"samples,omitempty"` // the chunks the model was shown
}

// ClusterCount is how many regions a map of n points gets: about √n/8, between 6 and 36.
func ClusterCount(n int) int {
	k := int(math.Round(math.Sqrt(float64(n)) / 8))
	return max(min(k, 36), min(6, n))
}

// KMeans clusters the n 3-D points of pos (n×3) into k groups (k-means++ start, Lloyd steps, a fixed seed): the
// centres (k×3) and each point's group. Empty groups are reseeded at the point farthest from its centre.
func KMeans(pos []float32, n, k, iters int, seed uint64) ([]float32, []int32) {
	if n == 0 || k <= 0 {
		return nil, nil
	}
	k = min(k, n)
	rng := rand.New(rand.NewPCG(seed, 0x51ed270b2f3a))
	cent := make([]float32, k*3)
	d2 := func(i int, c []float32, j int) float32 {
		dx, dy, dz := pos[i*3]-c[j*3], pos[i*3+1]-c[j*3+1], pos[i*3+2]-c[j*3+2]
		return dx*dx + dy*dy + dz*dz
	}
	// k-means++
	first := rng.IntN(n)
	copy(cent[0:3], pos[first*3:first*3+3])
	best := make([]float32, n)
	for i := range best {
		best[i] = d2(i, cent, 0)
	}
	for c := 1; c < k; c++ {
		sum := 0.0
		for _, v := range best {
			sum += float64(v)
		}
		pick := n - 1
		if sum > 0 {
			r := rng.Float64() * sum
			for i, v := range best {
				if r -= float64(v); r <= 0 {
					pick = i
					break
				}
			}
		} else {
			pick = rng.IntN(n)
		}
		copy(cent[c*3:c*3+3], pos[pick*3:pick*3+3])
		for i := range best {
			best[i] = min(best[i], d2(i, cent, c))
		}
	}
	assign := make([]int32, n)
	sums := make([]float64, k*3)
	counts := make([]int, k)
	for it := 0; it < max(1, iters); it++ {
		changed := 0
		parallel(n, 4096, func(lo, hi int) {
			for i := lo; i < hi; i++ {
				bj, bd := int32(0), float32(math.MaxFloat32)
				for j := 0; j < k; j++ {
					if d := d2(i, cent, j); d < bd {
						bj, bd = int32(j), d
					}
				}
				assign[i] = bj
				best[i] = bd
			}
		})
		clear(sums)
		clear(counts)
		for i, a := range assign {
			counts[a]++
			for c := 0; c < 3; c++ {
				sums[int(a)*3+c] += float64(pos[i*3+c])
			}
		}
		for j := 0; j < k; j++ {
			if counts[j] == 0 { // reseed at the worst-served point
				far := 0
				for i := range best {
					if best[i] > best[far] {
						far = i
					}
				}
				copy(cent[j*3:j*3+3], pos[far*3:far*3+3])
				best[far] = 0
				changed++
				continue
			}
			for c := 0; c < 3; c++ {
				v := float32(sums[j*3+c] / float64(counts[j]))
				if v != cent[j*3+c] {
					changed++
				}
				cent[j*3+c] = v
			}
		}
		if changed == 0 {
			break
		}
	}
	return cent, assign
}

// Nearest is the index of the centre nearest (x, y, z).
func Nearest(cent []float32, x, y, z float32) int {
	bj, bd := 0, float32(math.MaxFloat32)
	for j := 0; j < len(cent)/3; j++ {
		dx, dy, dz := x-cent[j*3], y-cent[j*3+1], z-cent[j*3+2]
		if d := dx*dx + dy*dy + dz*dz; d < bd {
			bj, bd = j, d
		}
	}
	return bj
}

// ── words ──

var stop = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a about above after again against all also although am among an and any are aren as at be
		because been before being below between both but by can cannot could couldn did didn do does doesn doing don down during
		each either etc even ever every few for from further get got had has have having he her here hers herself him himself his
		how however i if in into is isn it its itself just least less like made make many may me might more most much must my
		myself neither no nor not now of off on once one only or other others otherwise our ours ourselves out over own per
		perhaps quite rather really said same say says see seem seemed seems shall she should since so some such than that the
		their theirs them themselves then there therefore these they this those though through thus to too under until up upon
		us use used using very was wasn way we well were weren what whatever when where whether which while who whom whose why
		will with within without would yet you your yours yourself also two three four five six seven eight nine ten first
		second new old time times page pages chapter part see also www http https com org html pdf unclassified classified
		mr mrs dr st jan feb mar apr jun jul aug sep sept oct nov dec january february march april june july august september
		october november december one's it's i'm don't can't won't didn't there's that's he's she's they're we're you're
		another around back came come comes did does going gone good great know known last long look looked looking much never
		next often part place put right saw seen several show shown still take taken tell think thought told took toward towards
		went whole yes report reported reports case cases document documents information file files subject date dated
		les des une dans est pour par que qui avec sur pas sont aux ces cette été ont mais comme plus tout leur nous vous elle ils
		del los las por para con una que sus como más pero este esta der die das und den dem nicht ist mit von auf für eine sich
		ein auch dass wie bei aus nach oder wurde d'un d'une vers deux très sans dont même aussi peut était fait entre l'on qu'il
		c'est n'est tion tions ment ments ness ings ally sion`) {
		stop[w] = true
	}
}

// Words is the distinct words of text worth counting: lower case, letters (and inner apostrophes or hyphens), three
// to 24 letters, no stopwords, no words without a vowel (OCR debris), each word once.
func Words(text string) []string {
	seen := map[string]bool{}
	var out []string
	var b strings.Builder
	flush := func() {
		w := strings.Trim(b.String(), "'-")
		b.Reset()
		if n := len([]rune(w)); n < 3 || n > 24 || stop[w] || seen[w] {
			return
		}
		if !strings.ContainsAny(w, "aeiouy") {
			return
		}
		seen[w] = true
		out = append(out, w)
	}
	for _, r := range text {
		switch {
		case unicode.IsLetter(r):
			b.WriteRune(unicode.ToLower(r))
		case (r == '\'' || r == '’') && b.Len() > 0:
			b.WriteRune('\'')
		case r == '-' && b.Len() > 0:
			b.WriteRune('-')
		default:
			flush()
		}
	}
	flush()
	return out
}

// TermCounter counts, per group, how many passages use each word.
type TermCounter struct {
	vocab  map[string]int32
	words  []string
	df     []int32           // passages using the word, all groups
	groups []map[int32]int32 // per group: word -> passages
	sizes  []int             // passages per group
}

// NewTermCounter is a counter for k groups.
func NewTermCounter(k int) *TermCounter {
	t := &TermCounter{vocab: map[string]int32{}, groups: make([]map[int32]int32, k), sizes: make([]int, k)}
	for i := range t.groups {
		t.groups[i] = map[int32]int32{}
	}
	return t
}

// Add counts one passage's text for group g.
func (t *TermCounter) Add(g int, text string) {
	if g < 0 || g >= len(t.groups) {
		return
	}
	t.sizes[g]++
	for _, w := range Words(text) {
		id, ok := t.vocab[w]
		if !ok {
			id = int32(len(t.words))
			t.vocab[w] = id
			t.words = append(t.words, w)
			t.df = append(t.df, 0)
		}
		t.df[id]++
		t.groups[g][id]++
	}
}

// Top is group g's n most distinctive words: class-based TF-IDF (the word's share of the group's passages times
// log(1 + average group size / passages using it anywhere)), among words in at least minShare of the group's
// passages (and at least two).
func (t *TermCounter) Top(g, n int, minShare float64) []string {
	if g < 0 || g >= len(t.groups) || t.sizes[g] == 0 {
		return nil
	}
	total, groups := 0, 0
	for _, s := range t.sizes {
		if s > 0 {
			total += s
			groups++
		}
	}
	avg := float64(total) / float64(max(groups, 1))
	need := max(2, int32(math.Ceil(minShare*float64(t.sizes[g]))))
	type ws struct {
		w string
		s float64
	}
	var all []ws
	for id, c := range t.groups[g] {
		if c < need {
			continue
		}
		tf := float64(c) / float64(t.sizes[g])
		all = append(all, ws{t.words[id], tf * math.Log(1+avg/float64(t.df[id]))})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].s != all[j].s {
			return all[i].s > all[j].s
		}
		return all[i].w < all[j].w
	})
	var out []string
	for _, x := range all {
		if len(out) >= n {
			break
		}
		// skip a word that is a plural or extension of one already taken ("light" / "lights")
		dup := false
		for _, o := range out {
			if strings.HasPrefix(x.w, o) && len(x.w)-len(o) <= 2 || strings.HasPrefix(o, x.w) && len(o)-len(x.w) <= 2 {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, x.w)
		}
	}
	return out
}

// Label is a short name from the top words: the first three, joined, preferring words of four letters or more
// (three-letter words are often abbreviations or OCR fragments) unless there are too few of them.
func Label(terms []string) string {
	var long, short []string
	for _, t := range terms {
		if len([]rune(t)) >= 4 {
			long = append(long, t)
		} else {
			short = append(short, t)
		}
	}
	pick := append(long, short...)
	if len(pick) > 3 {
		pick = pick[:3]
	}
	return strings.Join(pick, " · ")
}

// Clusters makes the map's regions: k-means centres, sizes and median radii, labels from text(i) for each point
// (text may return "" for a point whose passage is gone). k <= 0 picks ClusterCount(n).
func Clusters(pos []float32, n, k int, seed uint64, text func(i int) string) []Cluster {
	if n == 0 {
		return nil
	}
	if k <= 0 {
		k = ClusterCount(n)
	}
	cent, assign := KMeans(pos, n, k, 40, seed)
	k = len(cent) / 3
	tc := NewTermCounter(k)
	dists := make([][]float32, k)
	for i := 0; i < n; i++ {
		g := int(assign[i])
		dx, dy, dz := pos[i*3]-cent[g*3], pos[i*3+1]-cent[g*3+1], pos[i*3+2]-cent[g*3+2]
		dists[g] = append(dists[g], float32(math.Sqrt(float64(dx*dx+dy*dy+dz*dz))))
		if text != nil {
			tc.Add(g, text(i))
		}
	}
	return clustersOf(cent, dists, tc)
}

// ClustersFrom is Clusters when the text arrives in a stream: the caller has the centres and assignments
// (KMeans) and feeds a TermCounter; this adds sizes, radii and labels.
func ClustersFrom(pos []float32, cent []float32, assign []int32, tc *TermCounter) []Cluster {
	k := len(cent) / 3
	dists := make([][]float32, k)
	for i, g := range assign {
		dx, dy, dz := pos[i*3]-cent[g*3], pos[i*3+1]-cent[g*3+1], pos[i*3+2]-cent[g*3+2]
		dists[g] = append(dists[g], float32(math.Sqrt(float64(dx*dx+dy*dy+dz*dz))))
	}
	return clustersOf(cent, dists, tc)
}

func clustersOf(cent []float32, dists [][]float32, tc *TermCounter) []Cluster {
	k := len(cent) / 3
	out := make([]Cluster, 0, k)
	for g := 0; g < k; g++ {
		if len(dists[g]) == 0 {
			continue
		}
		d := dists[g]
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		c := Cluster{ID: g, X: cent[g*3], Y: cent[g*3+1], Z: cent[g*3+2], N: len(d), R: d[len(d)/2]}
		if tc != nil {
			c.Terms = tc.Top(g, 8, 0.03)
			c.Label = Label(c.Terms)
		}
		if c.Terms == nil {
			c.Terms = []string{}
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].N > out[j].N })
	return out
}

// Compare is the words that set passages a apart from passages b, and b from a (n each): each word's share of
// one group's passages times the log of how much commoner it is there than in the other (smoothed), among words in
// at least 2% of that group's passages.
func Compare(a, b []string, n int) ([]string, []string) {
	tc := NewTermCounter(2)
	for _, t := range a {
		tc.Add(0, t)
	}
	for _, t := range b {
		tc.Add(1, t)
	}
	return tc.distinct(0, 1, n), tc.distinct(1, 0, n)
}

func (t *TermCounter) distinct(g, o, n int) []string {
	if t.sizes[g] == 0 {
		return []string{}
	}
	need := int32(math.Ceil(0.02 * float64(t.sizes[g])))
	if t.sizes[g] >= 20 {
		need = max(need, 2) // a word in one passage of many says little
	}
	sg, so := float64(t.sizes[g]), float64(max(t.sizes[o], 1))
	type ws struct {
		w string
		s float64
	}
	var all []ws
	for id, c := range t.groups[g] {
		if c < need {
			continue
		}
		pg, po := (float64(c)+0.5)/(sg+1), (float64(t.groups[o][id])+0.5)/(so+1)
		if pg <= po {
			continue
		}
		all = append(all, ws{t.words[id], pg * math.Log(pg/po)})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].s != all[j].s {
			return all[i].s > all[j].s
		}
		return all[i].w < all[j].w
	})
	out := []string{}
	for _, x := range all {
		if len(out) >= n {
			break
		}
		out = append(out, x.w)
	}
	return out
}

// LabelClusters is Clusters for points identified by ids (their passages' ids), with the text fetched in
// batches: fetch(batch, add) calls add(id, text) for each passage of batch it finds. k <= 0 picks ClusterCount.
func LabelClusters(pos []float32, ids []int32, k int, seed uint64, fetch func(batch []int32, add func(id int32, text string)) error) ([]Cluster, error) {
	n := len(ids)
	if n == 0 || len(pos) < n*3 {
		return []Cluster{}, nil
	}
	if k <= 0 {
		k = ClusterCount(n)
	}
	cent, assign := KMeans(pos, n, k, 40, seed)
	tc := NewTermCounter(len(cent) / 3)
	if fetch != nil {
		at := make(map[int32]int, n)
		for i, id := range ids {
			at[id] = i
		}
		const bs = 2000
		for lo := 0; lo < n; lo += bs {
			err := fetch(ids[lo:min(lo+bs, n)], func(id int32, text string) {
				if i, ok := at[id]; ok {
					tc.Add(int(assign[i]), text)
				}
			})
			if err != nil {
				return nil, err
			}
		}
	}
	return ClustersFrom(pos[:n*3], cent, assign, tc), nil
}
