package meta

import (
	"encoding/hex"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

// decode turns PostgreSQL's text format into what node-postgres, as upstream
// configures it, hands to JSON.stringify. Types not listed stay text.
func decode(oid uint32, s string) any {
	switch oid {
	case pgtype.Int8OID:
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > -(1<<53) && n < 1<<53 {
			return float64(n)
		}
		return s
	case pgtype.Int2OID, pgtype.Int4OID, pgtype.OIDOID, pgtype.Float4OID, pgtype.Float8OID:
		return float(s)
	case pgtype.BoolOID:
		return s == "t"
	case pgtype.JSONOID, pgtype.JSONBOID:
		return jsonValue(s)
	case pgtype.ByteaOID:
		return buffer(s)
	case pgtype.CircleOID:
		return circle(s)
	case pgtype.BoolArrayOID:
		return array(s, func(s string) any { return s == "t" })
	case pgtype.Int2ArrayOID, pgtype.Int4ArrayOID, pgtype.OIDArrayOID, pgtype.Float4ArrayOID,
		pgtype.Float8ArrayOID, pgtype.NumericArrayOID:
		return array(s, float)
	case pgtype.JSONArrayOID, pgtype.JSONBArrayOID:
		return array(s, jsonValue)
	case pgtype.ByteaArrayOID:
		return array(s, buffer)
	case pgtype.IntervalArrayOID:
		return array(s, interval)
	case pgtype.Int8ArrayOID, pgtype.CIDRArrayOID, pgtype.BPCharArrayOID, pgtype.VarcharArrayOID,
		pgtype.TextArrayOID, macaddrArrayOID, pgtype.InetArrayOID, pgtype.TimestampArrayOID,
		pgtype.DateArrayOID, pgtype.TimestamptzArrayOID, pgtype.UUIDArrayOID, moneyArrayOID,
		pgtype.TimeArrayOID, pgtype.TimetzArrayOID, pgtype.NumrangeArrayOID:
		return array(s, func(s string) any { return s })
	}
	return s
}

const (
	moneyArrayOID   = 791
	macaddrArrayOID = 1040
)

func float(s string) any {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !math.IsInf(f, 0) {
		return math.NaN()
	}
	return f
}

func jsonValue(s string) any {
	v, err := parse([]byte(s))
	if err != nil {
		return raw(s)
	}
	return v
}

// buffer prints like Node's Buffer.
func buffer(s string) any {
	data, err := hex.DecodeString(strings.TrimPrefix(s, `\x`))
	if err != nil {
		return s
	}
	b := []byte(`{"type":"Buffer","data":[`)
	for i, c := range data {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendUint(b, uint64(c), 10)
	}
	return raw(append(b, "]}"...))
}

func circle(s string) any {
	p := strings.Split(strings.NewReplacer("<", "", ">", "", "(", "", ")", "").Replace(s), ",")
	if len(p) != 3 {
		return nil
	}
	o := &object{}
	o.set("x", float(p[0]))
	o.set("y", float(p[1]))
	o.set("radius", float(p[2]))
	return o
}

var intervalText = regexp.MustCompile(`^(?:([+-]?\d+)\s+years?)?\s*(?:([+-]?\d+)\s+mons?)?\s*(?:([+-]?\d+)\s+days?)?\s*(?:([+-])?(\d*):(\d\d):(\d\d)\.?(\d{1,6})?)?`)

func interval(s string) any {
	m := intervalText.FindStringSubmatch(s)
	o := &object{}
	if m == nil {
		return o
	}
	for i, name := range []string{"years", "months", "days", "", "hours", "minutes", "seconds", "milliseconds"} {
		v := m[i+1]
		if name == "" || v == "" {
			continue
		}
		if name == "milliseconds" {
			v += strings.Repeat("0", 6-len(v))
		}
		n, _ := strconv.ParseFloat(v, 64)
		if name == "milliseconds" {
			n /= 1000
		}
		if n == 0 {
			continue
		}
		if i > 3 && m[4] == "-" {
			n = -n
		}
		o.set(name, n)
	}
	return o
}

// array parses an array literal. Elements that are NULL stay nil.
func array(s string, elem func(string) any) any {
	if strings.HasPrefix(s, "[") { // explicit bounds: [0:1]={…}
		_, s, _ = strings.Cut(s, "=")
	}
	out, _ := arrayItems(s, elem)
	return out
}

func arrayItems(s string, elem func(string) any) ([]any, string) {
	out := []any{}
	s = strings.TrimPrefix(s, "{")
	for s != "" && s[0] != '}' {
		switch s[0] {
		case ',':
			s = s[1:]
		case '{':
			var sub []any
			sub, s = arrayItems(s, elem)
			out = append(out, sub)
		case '"':
			var b strings.Builder
			i := 1
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				b.WriteByte(s[i])
			}
			out, s = append(out, elem(b.String())), s[min(i+1, len(s)):]
		default:
			i := strings.IndexAny(s, ",}")
			if i < 0 {
				i = len(s)
			}
			if s[:i] == "NULL" {
				out = append(out, nil)
			} else {
				out = append(out, elem(s[:i]))
			}
			s = s[i:]
		}
	}
	return out, strings.TrimPrefix(s, "}")
}
