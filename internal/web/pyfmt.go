package web

// Python-compatible formatting shared by the ports that write JSON the way Starlette's JSONResponse (or
// json.dumps(..., separators=(",", ":"))) does, and do Python's float arithmetic the same way. The pretty
// json.dumps (default separators), repr(float) and string quoting live in pages_graph.go (grDumps, grFloat,
// grQuote) and are reused here.

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// pyDumpsC is json.dumps(v, ensure_ascii=ascii, separators=(",", ":")): Starlette's JSONResponse body when ascii
// is false. Objects are grObj (keys in order); numbers print as Python prints them (float repr).
func pyDumpsC(v any, ascii bool) string {
	var b strings.Builder
	pyDumpC(&b, v, ascii)
	return b.String()
}

func pyDumpC(b *strings.Builder, v any, ascii bool) {
	q := func(s string) {
		if ascii {
			pyQuoteASCII(b, s)
		} else {
			grQuote(b, s)
		}
	}
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case int:
		b.WriteString(strconv.Itoa(x))
	case int32:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		b.WriteString(grFloat(x))
	case json.Number:
		b.WriteString(grNumStr(x))
	case string:
		q(x)
	case []string:
		b.WriteByte('[')
		for i, s := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			q(s)
		}
		b.WriteByte(']')
	case []int:
		b.WriteByte('[')
		for i, n := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Itoa(n))
		}
		b.WriteByte(']')
	case []int64:
		b.WriteByte('[')
		for i, n := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.FormatInt(n, 10))
		}
		b.WriteByte(']')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pyDumpC(b, e, ascii)
		}
		b.WriteByte(']')
	case []grObj:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pyDumpC(b, e, ascii)
		}
		b.WriteByte(']')
	case grObj:
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			q(kv.K)
			b.WriteByte(':')
			pyDumpC(b, kv.V, ascii)
		}
		b.WriteByte('}')
	default:
		j, _ := json.Marshal(x)
		b.Write(j)
	}
}

// pyQuoteASCII is json.dumps's string quoting with ensure_ascii=True: everything outside ' '..'~' as \uXXXX
// (surrogate pairs above the BMP).
func pyQuoteASCII(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r >= ' ' && r <= '~':
			b.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800|(r>>10)&0x3ff, 0xdc00|r&0x3ff)
		default:
			fmt.Fprintf(b, `\u%04x`, r)
		}
	}
	b.WriteByte('"')
}

// pyRound is Python's round(x, nd) for a float: the correctly rounded decimal (ties to even), back as a float.
func pyRound(x float64, nd int) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	f, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', nd, 64), 64)
	return f
}

// pySum is Python 3.12's sum() over floats (Neumaier-compensated, as CPython does it).
func pySum(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s, c := xs[0], 0.0
	for _, x := range xs[1:] {
		t := s + x
		if math.Abs(s) >= math.Abs(x) {
			c += (s - t) + x
		} else {
			c += (x - t) + s
		}
		s = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		s += c
	}
	return s
}

// pyCommas0 is f"{x:,.0f}".
func pyCommas0(x float64) string {
	s := strconv.FormatFloat(x, 'f', 0, 64)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// pyCut is s[:n] on code points.
func pyCut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := 0
	for p := range s {
		if i == n {
			return s[:p]
		}
		i++
	}
	return s
}

// pyWriteJSON writes a Starlette JSONResponse body (compact, ensure_ascii=False), gzipped when the client takes
// it (the Python UI's GZipMiddleware compresses everything over 1 kB).
func pyWriteJSON(w http.ResponseWriter, r *http.Request, v any) {
	w.Header().Set("Content-Type", "application/json")
	pyWriteMaybeGzip(w, r, []byte(pyDumpsC(v, false)))
}

// pyWriteMaybeGzip writes body, gzip-compressed (level 5, as the Python UI) when it's over 1 kB and the client
// accepts gzip.
func pyWriteMaybeGzip(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Add("Vary", "Accept-Encoding")
	if len(body) < 1024 || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Write(body)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	zw, _ := gzip.NewWriterLevel(w, 5)
	zw.Write(body)
	zw.Close()
}

// ---- request helpers (news/review/add and the doc reader use these)

// pyLastQ is Starlette's request.query_params.get(k, def): the last value given, def when the key is missing.
func pyLastQ(r *http.Request, k, def string) string {
	if vs, ok := r.URL.Query()[k]; ok && len(vs) > 0 {
		return vs[len(vs)-1]
	}
	return def
}

// pyDigits is `v.isdigit()` then int(v) for ASCII digits, saturating at the int64 range (callers clamp).
func pyDigits(v string) (int64, bool) {
	if v == "" {
		return 0, false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 1<<63 - 1, true
	}
	return n, true
}

// pyPathInt is a Starlette {x:int} path segment ("[0-9]+") that also fits Postgres' integer; ok=false is a 404
// (no such route in Python either, or an id asyncpg would have refused with a 500).
func pyPathInt(seg string) (int64, bool) {
	n, ok := pyDigits(seg)
	return n, ok && n <= 1<<31-1
}

// notServed answers a request no handler serves under a route Go owns: 405 for a method the route doesn't take,
// else 404 (what the Python web UI answered for these before it was removed).
func (s *Server) notServed(w http.ResponseWriter, r *http.Request) {
	w.Header().Del("Content-Security-Policy")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	http.NotFound(w, r)
}

// ---- rows and timestamps as asyncpg + Python give them (news/review and the doc reader use these)

// pyCSP is the Content-Security-Policy the Python web UI sends with every response (webui.py headers).
const pyCSP = "default-src 'none'; script-src 'unsafe-inline' https://cdnjs.cloudflare.com; " +
	"style-src 'unsafe-inline' https://fonts.googleapis.com; " +
	"font-src 'self' https://fonts.gstatic.com; img-src 'self' data:; media-src 'self'; " +
	"connect-src 'self'"

// pyTimeFmt chooses how a timestamp becomes text: dt.isoformat() (the pages' _jsonable) or str(dt)
// (json.dumps(default=str)).
type pyTimeFmt int

const (
	pyISOTime pyTimeFmt = iota
	pyStrTime
)

// pyDatetime formats a timestamp as asyncpg + Python do: timestamptz in UTC with "+00:00", timestamp without an
// offset, microseconds only when not zero.
func pyDatetime(t time.Time, withTZ bool, f pyTimeFmt) string {
	sep := "T"
	if f == pyStrTime {
		sep = " "
	}
	if withTZ {
		t = t.UTC()
	}
	s := t.Format("2006-01-02") + sep + t.Format("15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += "." + strconv.Itoa(1000000 + us)[1:]
	}
	if withTZ {
		s += "+00:00"
	}
	return s
}

// pyValue converts a pgx value to what the JSON writers print as Python would (ints as int64, floats as float64,
// arrays as lists, timestamps as text).
func pyValue(v any, oid uint32, f pyTimeFmt) any {
	switch x := v.(type) {
	case nil, string, bool, int64, float64:
		return x
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int:
		return int64(x)
	case float32:
		return float64(x)
	case time.Time:
		switch oid {
		case 1082: // date
			return x.Format("2006-01-02")
		case 1114: // timestamp
			return pyDatetime(x, false, f)
		}
		return pyDatetime(x, true, f)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = pyValue(e, 0, f)
		}
		return out
	case []byte:
		return string(x)
	}
	return v
}

// pyRowObjs reads every row as an ordered object (the SELECT's column order). json/jsonb columns come back as
// their text, as asyncpg gives them without a codec.
func pyRowObjs(rows pgx.Rows, f pyTimeFmt) ([]grObj, error) {
	defer rows.Close()
	var out []grObj
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		raw := rows.RawValues()
		o := grObj{}
		for i, fd := range rows.FieldDescriptions() {
			var v any
			switch fd.DataTypeOID {
			case 114, 3802: // json, jsonb
				if b := raw[i]; b != nil {
					if fd.Format == 1 && fd.DataTypeOID == 3802 && len(b) > 0 && b[0] == 1 {
						b = b[1:]
					}
					v = string(b)
				}
			default:
				v = pyValue(vals[i], fd.DataTypeOID, f)
			}
			o = append(o, grKV{fd.Name, v})
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
