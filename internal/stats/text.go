package stats

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// CSR is a sparse row-major matrix.
type CSR struct {
	Rows, Cols int
	Ptr        []int // len Rows+1
	Ind        []int
	Val        []float64
}

// Row returns the column indexes and values of row i.
func (m *CSR) Row(i int) ([]int, []float64) {
	return m.Ind[m.Ptr[i]:m.Ptr[i+1]], m.Val[m.Ptr[i]:m.Ptr[i+1]]
}

// SelectRows returns the rows at these indexes, in this order.
func (m *CSR) SelectRows(idx []int) *CSR {
	out := &CSR{Rows: len(idx), Cols: m.Cols, Ptr: make([]int, 1, len(idx)+1)}
	for _, i := range idx {
		ind, val := m.Row(i)
		out.Ind = append(out.Ind, ind...)
		out.Val = append(out.Val, val...)
		out.Ptr = append(out.Ptr, len(out.Ind))
	}
	return out
}

// NormalizeRows returns a copy with every non-empty row scaled to unit L2 length (sklearn.preprocessing.normalize).
func (m *CSR) NormalizeRows() *CSR {
	out := &CSR{Rows: m.Rows, Cols: m.Cols, Ptr: append([]int(nil), m.Ptr...), Ind: append([]int(nil), m.Ind...),
		Val: append([]float64(nil), m.Val...)}
	for i := 0; i < m.Rows; i++ {
		s := 0.0
		for _, v := range out.Val[out.Ptr[i]:out.Ptr[i+1]] {
			s += v * v
		}
		if s == 0 {
			continue
		}
		s = math.Sqrt(s)
		for k := out.Ptr[i]; k < out.Ptr[i+1]; k++ {
			out.Val[k] /= s
		}
	}
	return out
}

// HStack puts b's columns after a's (same row count).
func HStack(a, b *CSR) *CSR {
	if b == nil {
		return a
	}
	out := &CSR{Rows: a.Rows, Cols: a.Cols + b.Cols, Ptr: make([]int, 1, a.Rows+1)}
	for i := 0; i < a.Rows; i++ {
		ai, av := a.Row(i)
		bi, bv := b.Row(i)
		out.Ind = append(out.Ind, ai...)
		out.Val = append(out.Val, av...)
		for _, j := range bi {
			out.Ind = append(out.Ind, j+a.Cols)
		}
		out.Val = append(out.Val, bv...)
		out.Ptr = append(out.Ptr, len(out.Ind))
	}
	return out
}

// Dot is the dot product of row i of a and row j of b (both with sorted column indexes).
func Dot(a *CSR, i int, b *CSR, j int) float64 {
	ai, av := a.Row(i)
	bi, bv := b.Row(j)
	s := 0.0
	for p, q := 0, 0; p < len(ai) && q < len(bi); {
		switch {
		case ai[p] == bi[q]:
			s += av[p] * bv[q]
			p++
			q++
		case ai[p] < bi[q]:
			p++
		default:
			q++
		}
	}
	return s
}

// Vectorizer is sklearn's CountVectorizer / TfidfVectorizer for the options the jobs use: lower case, a token
// regex, 1..NgramMax word n-grams, document-frequency limits, a vocabulary cap by total count, and for TF-IDF
// sublinear tf, smoothed idf and L2-normalised rows.
type Vectorizer struct {
	Token       *regexp.Regexp
	NgramMax    int
	MinDF       int     // documents (absolute)
	MaxDF       float64 // share of documents (1 = no limit)
	MaxFeatures int     // 0 = no limit
	Binary      bool
	TFIDF       bool // sublinear tf × smoothed idf, rows L2-normalised
	Vocab       []string
	index       map[string]int
	IDF         []float64
}

// NewTfidf is TfidfVectorizer(token_pattern, min_df, max_df, max_features, sublinear_tf=True, ngram_range=(1,n)).
func NewTfidf(pattern string, minDF int, maxDF float64, maxFeatures, ngramMax int) *Vectorizer {
	return &Vectorizer{Token: regexp.MustCompile(pattern), NgramMax: ngramMax, MinDF: minDF, MaxDF: maxDF,
		MaxFeatures: maxFeatures, TFIDF: true}
}

// NewBinaryCounts is CountVectorizer(token_pattern, binary=True, min_df=1).
func NewBinaryCounts(pattern string) *Vectorizer {
	return &Vectorizer{Token: regexp.MustCompile(pattern), NgramMax: 1, MinDF: 1, MaxDF: 1, Binary: true}
}

func (v *Vectorizer) terms(doc string) []string {
	toks := v.Token.FindAllString(strings.ToLower(doc), -1)
	out := append([]string(nil), toks...)
	for n := 2; n <= v.NgramMax; n++ {
		for i := 0; i+n <= len(toks); i++ {
			out = append(out, strings.Join(toks[i:i+n], " "))
		}
	}
	return out
}

// ErrEmptyVocabulary is sklearn's "empty vocabulary" ValueError.
type ErrEmptyVocabulary struct{}

func (ErrEmptyVocabulary) Error() string {
	return "empty vocabulary; perhaps the documents only contain stop words"
}

// FitTransform learns the vocabulary (and idf) from docs and returns their matrix. Terms are interned while
// counting, so a large corpus (the report families fit ~100k documents) doesn't hold a map per document.
func (v *Vectorizer) FitTransform(docs []string) (*CSR, error) {
	ids := map[string]int32{}
	var names []string
	var df, tf []int
	type cnt struct {
		id int32
		n  int32
	}
	counts := make([][]cnt, len(docs))
	for i, d := range docs {
		c := map[int32]int32{}
		for _, t := range v.terms(d) {
			id, ok := ids[t]
			if !ok {
				id = int32(len(names))
				ids[t] = id
				names = append(names, t)
				df = append(df, 0)
				tf = append(tf, 0)
			}
			c[id]++
		}
		row := make([]cnt, 0, len(c))
		for id, n := range c {
			row = append(row, cnt{id, n})
			df[id]++
			tf[id] += int(n)
		}
		counts[i] = row
	}
	if len(names) == 0 {
		return nil, ErrEmptyVocabulary{}
	}
	all := make([]int32, len(names))
	for i := range all {
		all[i] = int32(i)
	}
	sort.Slice(all, func(a, b int) bool { return names[all[a]] < names[all[b]] })
	high := v.MaxDF * float64(len(docs))
	var kept []int32
	for _, t := range all {
		if float64(df[t]) <= high && df[t] >= v.MinDF {
			kept = append(kept, t)
		}
	}
	if v.MaxFeatures > 0 && len(kept) > v.MaxFeatures {
		// the most frequent by total count; numpy's unstable argsort breaks ties in an unspecified order, here
		// they go alphabetically
		byCount := append([]int32(nil), kept...)
		sort.SliceStable(byCount, func(i, j int) bool { return tf[byCount[i]] > tf[byCount[j]] })
		keep := map[int32]bool{}
		for _, t := range byCount[:v.MaxFeatures] {
			keep[t] = true
		}
		kept = kept[:0]
		for _, t := range all {
			if keep[t] {
				kept = append(kept, t)
			}
		}
	}
	if len(kept) == 0 {
		return nil, ErrEmptyVocabulary{}
	}
	col := make([]int32, len(names))
	for i := range col {
		col[i] = -1
	}
	v.Vocab = make([]string, len(kept))
	v.index = make(map[string]int, len(kept))
	for i, t := range kept {
		v.Vocab[i] = names[t]
		v.index[names[t]] = i
		col[t] = int32(i)
	}
	if v.TFIDF {
		v.IDF = make([]float64, len(kept))
		n := float64(len(docs))
		for i, t := range kept {
			v.IDF[i] = math.Log((1+n)/(1+float64(df[t]))) + 1
		}
	}
	rows := make([][][2]int, len(docs))
	for i, c := range counts {
		r := make([][2]int, 0, len(c))
		for _, e := range c {
			if j := col[e.id]; j >= 0 {
				r = append(r, [2]int{int(j), int(e.n)})
			}
		}
		rows[i] = r
		counts[i] = nil
	}
	return v.build(rows), nil
}

// Transform maps docs onto the fitted vocabulary (unknown terms are dropped).
func (v *Vectorizer) Transform(docs []string) *CSR {
	rows := make([][][2]int, len(docs))
	for i, d := range docs {
		c := map[int]int{}
		for _, t := range v.terms(d) {
			if j, ok := v.index[t]; ok {
				c[j]++
			}
		}
		r := make([][2]int, 0, len(c))
		for j, n := range c {
			r = append(r, [2]int{j, n})
		}
		rows[i] = r
	}
	return v.build(rows)
}

// build makes the matrix from each document's (column, count) pairs, in any order.
func (v *Vectorizer) build(rows [][][2]int) *CSR {
	m := &CSR{Rows: len(rows), Cols: len(v.Vocab), Ptr: make([]int, 1, len(rows)+1)}
	for _, row := range rows {
		sort.Slice(row, func(a, b int) bool { return row[a][0] < row[b][0] })
		start := len(m.Val)
		for _, e := range row {
			x := float64(e[1])
			switch {
			case v.Binary:
				x = 1
			case v.TFIDF:
				x = (math.Log(x) + 1) * v.IDF[e[0]]
			}
			m.Ind = append(m.Ind, e[0])
			m.Val = append(m.Val, x)
		}
		if v.TFIDF {
			s := 0.0
			for _, x := range m.Val[start:] {
				s += x * x
			}
			if s > 0 {
				s = math.Sqrt(s)
				for k := start; k < len(m.Val); k++ {
					m.Val[k] /= s
				}
			}
		}
		m.Ptr = append(m.Ptr, len(m.Ind))
	}
	return m
}

// VectorizerState is a fitted vectorizer as a model file keeps it (resemblance's saved model).
type VectorizerState struct {
	TokenPattern string    `json:"token_pattern"`
	NgramMax     int       `json:"ngram_max"`
	MinDF        int       `json:"min_df"`
	MaxDF        float64   `json:"max_df"`
	MaxFeatures  int       `json:"max_features"`
	Binary       bool      `json:"binary"`
	TFIDF        bool      `json:"tfidf"`
	Vocab        []string  `json:"vocabulary"`
	IDF          []float64 `json:"idf,omitempty"`
}

// State is the fitted vectorizer's state.
func (v *Vectorizer) State() VectorizerState {
	return VectorizerState{TokenPattern: v.Token.String(), NgramMax: v.NgramMax, MinDF: v.MinDF, MaxDF: v.MaxDF,
		MaxFeatures: v.MaxFeatures, Binary: v.Binary, TFIDF: v.TFIDF, Vocab: v.Vocab, IDF: v.IDF}
}

// FromState rebuilds a fitted vectorizer (Transform works on it as on the original).
func FromState(s VectorizerState) (*Vectorizer, error) {
	re, err := regexp.Compile(s.TokenPattern)
	if err != nil {
		return nil, err
	}
	if s.TFIDF && len(s.IDF) != len(s.Vocab) {
		return nil, fmt.Errorf("vectorizer state: %d idf values for %d terms", len(s.IDF), len(s.Vocab))
	}
	v := &Vectorizer{Token: re, NgramMax: s.NgramMax, MinDF: s.MinDF, MaxDF: s.MaxDF, MaxFeatures: s.MaxFeatures,
		Binary: s.Binary, TFIDF: s.TFIDF, Vocab: s.Vocab, IDF: s.IDF, index: make(map[string]int, len(s.Vocab))}
	for i, t := range s.Vocab {
		v.index[t] = i
	}
	return v, nil
}
