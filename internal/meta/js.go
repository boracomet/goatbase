package meta

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// The values of request bodies, rows and responses are nil, bool, float64,
// string, []any, *object and raw, which is JSON already.
type raw []byte

// undefined is what reading a missing property gives in JavaScript.
type undefined struct{}

// thrown is a panic that stands for a JavaScript exception: the route answers
// 500 with its text.
type thrown string

// object keeps its keys in insertion order, as JavaScript does.
type object struct {
	keys  []string
	vals  []any
	index map[string]int // only for objects with many keys
}

func (o *object) find(k string) int {
	if o == nil {
		return -1
	}
	if o.index != nil {
		if i, ok := o.index[k]; ok {
			return i
		}
		return -1
	}
	return slices.Index(o.keys, k)
}

func (o *object) get(k string) any {
	if i := o.find(k); i >= 0 {
		return o.vals[i]
	}
	return undefined{}
}

func (o *object) set(k string, v any) {
	if i := o.find(k); i >= 0 {
		o.vals[i] = v
		return
	}
	o.keys, o.vals = append(o.keys, k), append(o.vals, v)
	if o.index != nil {
		o.index[k] = len(o.keys) - 1
	} else if len(o.keys) > 16 {
		o.index = make(map[string]int, 32)
		for i, k := range o.keys {
			o.index[k] = i
		}
	}
}

// order lists the positions as JavaScript enumerates them: keys that look like
// array indexes come first, ascending.
func (o *object) order() []int {
	out := make([]int, len(o.keys))
	var idx []uint64
	for i, k := range o.keys {
		out[i] = i
		if n, ok := arrayIndex(k); ok {
			idx = append(idx, n)
		}
	}
	if idx == nil {
		return out
	}
	rank := func(i int) uint64 {
		if n, ok := arrayIndex(o.keys[i]); ok {
			return n
		}
		return math.MaxUint64
	}
	slices.SortStableFunc(out, func(a, b int) int {
		x, y := rank(a), rank(b)
		if x < y {
			return -1
		} else if x > y {
			return 1
		}
		return 0
	})
	return out
}

func arrayIndex(k string) (uint64, bool) {
	if k == "" || len(k) > 10 || k[0] < '0' || k[0] > '9' || (k[0] == '0' && k != "0") {
		return 0, false
	}
	n, err := strconv.ParseUint(k, 10, 64)
	return n, err == nil && n < math.MaxUint32
}

func (o *object) str(k string) string { s, _ := o.get(k).(string); return s }
func (o *object) bool(k string) bool  { b, _ := o.get(k).(bool); return b }
func (o *object) num(k string) float64 {
	f, _ := o.get(k).(float64)
	return f
}
func (o *object) list(k string) []any { l, _ := o.get(k).([]any); return l }

// pick returns the object with only these keys, in this order.
func (o *object) pick(keys []string) *object {
	out := &object{}
	for _, k := range keys {
		if i := o.find(k); i >= 0 {
			out.set(k, o.vals[i])
		}
	}
	return out
}

func isUndefined(v any) bool { _, ok := v.(undefined); return ok }

// or is the default of a destructured parameter.
func or(v, def any) any {
	if isUndefined(v) {
		return def
	}
	return v
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil, undefined:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true
}

// text is String(v).
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case undefined:
		return "undefined"
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return number(x)
	case string:
		return x
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			if e != nil {
				out[i] = text(e)
			}
		}
		return strings.Join(out, ",")
	}
	return "[object Object]"
}

// number prints like Number.prototype.toString.
func number(f float64) string {
	switch {
	case f == 0:
		return "0"
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	if a := math.Abs(f); a >= 1e-6 && a < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	m, e, _ := strings.Cut(strconv.FormatFloat(f, 'e', -1, 64), "e")
	return m + "e" + e[:1] + strings.TrimLeft(e[1:], "0")
}

// stringify is JSON.stringify.
func stringify(v any) []byte { return appendJSON(nil, v) }

func appendJSON(b []byte, v any) []byte {
	switch x := v.(type) {
	case nil, undefined:
		return append(b, "null"...)
	case bool:
		return strconv.AppendBool(b, x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return append(b, "null"...)
		}
		return append(b, number(x)...)
	case int:
		return strconv.AppendInt(b, int64(x), 10)
	case string:
		return appendString(b, x)
	case raw:
		return append(b, x...)
	case []any:
		b = append(b, '[')
		for i, e := range x {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendJSON(b, e)
		}
		return append(b, ']')
	case []*object:
		b = append(b, '[')
		for i, e := range x {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendJSON(b, e)
		}
		return append(b, ']')
	case *object:
		b = append(b, '{')
		first := true
		for _, i := range x.order() {
			if isUndefined(x.vals[i]) {
				continue
			}
			if !first {
				b = append(b, ',')
			}
			first = false
			b = append(appendString(b, x.keys[i]), ':')
			b = appendJSON(b, x.vals[i])
		}
		return append(b, '}')
	}
	panic(fmt.Sprintf("meta: cannot encode %T", v))
}

func appendString(b []byte, s string) []byte {
	b = append(b, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		b = append(b, s[start:i]...)
		start = i + 1
		switch c {
		case '"', '\\':
			b = append(b, '\\', c)
		case '\b':
			b = append(b, `\b`...)
		case '\f':
			b = append(b, `\f`...)
		case '\n':
			b = append(b, `\n`...)
		case '\r':
			b = append(b, `\r`...)
		case '\t':
			b = append(b, `\t`...)
		default:
			b = append(b, fmt.Sprintf(`\u%04x`, c)...)
		}
	}
	return append(append(b, s[start:]...), '"')
}

// quote is JSON.stringify of a string.
func quote(s string) string { return string(appendString(nil, s)) }

// length16 is the length JavaScript reports.
func length16(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}
