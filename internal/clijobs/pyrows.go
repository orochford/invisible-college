package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// queryDicts is `[dict(r) for r in await c.fetch(sql)]` as it ends up in a job result
// (json.dumps(default=str)): integers, floats (REAL widened to double, as asyncpg does), jsonb as its text,
// timestamps as str(datetime), arrays as lists, columns in select order (pyObj keeps the order for the CLI's
// own JSON; the job result goes through jsonb, which sorts keys anyway).
func queryDicts(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) ([]map[string]any, error) {
	rs, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	fds := rs.FieldDescriptions()
	out := []map[string]any{}
	for rs.Next() {
		vals, err := rs.Values()
		if err != nil {
			return nil, err
		}
		raw := rs.RawValues()
		m := make(map[string]any, len(vals))
		for i, v := range vals {
			m[fds[i].Name] = pyResultValue(fds[i], raw[i], v)
		}
		out = append(out, m)
	}
	return out, rs.Err()
}

const (
	oidJSON  = 114
	oidJSONB = 3802
	oidDate  = 1082
	oidTS    = 1114
)

func pyResultValue(fd pgconn.FieldDescription, raw []byte, v any) any {
	if v == nil {
		return nil
	}
	switch fd.DataTypeOID {
	case oidJSON:
		return string(raw)
	case oidJSONB:
		if fd.Format == 1 && len(raw) > 0 && raw[0] == 1 {
			return string(raw[1:])
		}
		return string(raw)
	}
	return pyConv(fd.DataTypeOID, v)
}

func pyConv(oid uint32, v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64, bool, string:
		return x
	case float32:
		return PyFloat(float64(x))
	case float64:
		return PyFloat(x)
	case time.Time:
		switch oid {
		case oidDate:
			return PyDate(x)
		case oidTS:
			s := x.Format("2006-01-02 15:04:05")
			if us := x.Nanosecond() / 1000; us != 0 {
				s += fmt.Sprintf(".%06d", us)
			}
			return s
		}
		return PyDatetime(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = pyConv(0, e)
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = e
		}
		return out
	case map[string]any:
		return x
	}
	return fmt.Sprint(v)
}

// pyStr is str(v) for a value from queryDicts (None for nil).
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case int64:
		return fmt.Sprint(x)
	case PyFloat:
		return PyFloatRepr(float64(x))
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

// pyTruthy is Python's truth value for a value from queryDicts.
func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case int64:
		return x != 0
	case int:
		return x != 0
	case float64:
		return x != 0
	case PyFloat:
		return x != 0
	case bool:
		return x
	case []any:
		return len(x) > 0
	}
	return true
}

// orQ is f"{v or '?'}".
func orQ(v any, alt string) string {
	if pyTruthy(v) {
		return pyStr(v)
	}
	return alt
}

func asInt(v any) int {
	switch x := v.(type) {
	case int64:
		return int(x)
	case int:
		return x
	}
	return 0
}

// jsonDecodePy is json.loads: integers stay integers, other numbers are floats (PyFloat, so they print as Python
// prints them when stored again).
func jsonDecodePy(s string) any {
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return s
	}
	return pyNumbers(v)
}

func pyNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if !strings.ContainsAny(x.String(), ".eE") {
			if n, err := x.Int64(); err == nil {
				return n
			}
		}
		f, _ := x.Float64()
		return PyFloat(f)
	case []any:
		for i := range x {
			x[i] = pyNumbers(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = pyNumbers(x[k])
		}
	}
	return v
}
