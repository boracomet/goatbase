package litedb

import (
	"bytes"
	"cmp"
	"database/sql/driver"
	"encoding/json"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
)

func now(t Type) any { return formatTime(t, time.Now()) }

func jsonGet(doc, key any, text bool) any {
	s, ok := doc.(string)
	if !ok {
		return jsonScalar(doc, key)
	}
	var out json.RawMessage
	switch k := key.(type) {
	case string:
		var m map[string]json.RawMessage
		if json.Unmarshal([]byte(s), &m) != nil {
			return nil
		}
		out, ok = m[k]
	case int64:
		var a []json.RawMessage
		if json.Unmarshal([]byte(s), &a) != nil {
			return nil
		}
		if k < 0 {
			k += int64(len(a))
		}
		if ok = k >= 0 && k < int64(len(a)); ok {
			out = a[k]
		}
	default:
		return nil
	}
	if !ok {
		return nil
	}
	if !text {
		return string(out)
	}
	return jsonText(out)
}

func jsonScalar(any, any) any { return nil } // numbers and NULL have no members

func jsonText(raw json.RawMessage) any {
	raw = bytes.TrimSpace(raw)
	if string(raw) == "null" {
		return nil
	}
	if raw[0] == '"' {
		var s string
		json.Unmarshal(raw, &s)
		return s
	}
	return string(raw)
}

func jsonHas(doc, key any) any {
	s, ok := doc.(string)
	k, isText := key.(string)
	if !isText || doc == nil {
		return nil
	}
	if !ok {
		return int64(0)
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &m) == nil && m != nil {
		_, ok = m[k]
		return truth(ok)
	}
	var a []any
	if json.Unmarshal([]byte(s), &a) == nil {
		for _, x := range a {
			if x == k {
				return int64(1)
			}
		}
		return int64(0)
	}
	var one any
	json.Unmarshal([]byte(s), &one)
	return truth(one == k)
}

func truth(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// convert is an explicit cast between the types cast() accepts.
func convert(v any, from, to Type) (any, error) {
	if v == nil {
		return nil, nil
	}
	if to == Text {
		switch x := v.(type) {
		case string:
			return x, nil
		case int64:
			if from == Bool {
				return strconv.FormatBool(x != 0), nil
			}
			return strconv.FormatInt(x, 10), nil
		case float64:
			return number(x), nil
		}
		return nil, pgErr("XX000", "unexpected value in a cast")
	}
	if from == Int || from == Num {
		if f, ok := v.(float64); ok && to == Int {
			return int64(math.RoundToEven(f)), nil
		}
		return v, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, pgErr("XX000", "unexpected value in a cast")
	}
	c := Column{Type: to, PGType: pgNames[to]}
	return c.FromText(s)
}

// like matches a PostgreSQL LIKE pattern: % and _, with \ as the escape.
func like(s, pat string, fold bool) bool {
	if fold {
		s, pat = strings.ToLower(s), strings.ToLower(pat)
	}
	type mark struct{ s, p int }
	back := mark{-1, 0}
	i, j := 0, 0
	for i < len(s) {
		if j < len(pat) {
			switch pat[j] {
			case '%':
				j++
				back = mark{i, j}
				continue
			case '_':
				_, n := utf8.DecodeRuneInString(s[i:])
				i, j = i+n, j+1
				continue
			case '\\':
				if j+1 < len(pat) && pat[j+1] == s[i] {
					i, j = i+1, j+2
					continue
				}
			default:
				if pat[j] == s[i] {
					i, j = i+1, j+1
					continue
				}
			}
		}
		if back.s < 0 {
			return false
		}
		_, n := utf8.DecodeRuneInString(s[back.s:])
		back.s += n
		i, j = back.s, back.p
	}
	for j < len(pat) && pat[j] == '%' {
		j++
	}
	return j == len(pat)
}

func folder(name string, i int64) any {
	parts := strings.Split(name, "/")
	parts = parts[:len(parts)-1]
	if i < 1 || i > int64(len(parts)) {
		return nil
	}
	return parts[i-1]
}

func extension(name string) string {
	f := path.Base(name)
	if strings.HasSuffix(name, "/") {
		f = ""
	}
	return f[strings.LastIndexByte(f, '.')+1:]
}

func splitPart(s, sep string, n int64) string {
	if sep == "" {
		if n == 1 {
			return s
		}
		return ""
	}
	p := strings.Split(s, sep)
	if n > int64(len(p)) {
		return ""
	}
	return p[n-1]
}

// number prints a float like PostgreSQL's JSON output.
func number(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func text(v driver.Value) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case int64:
		return strconv.FormatInt(x, 10), true
	case float64:
		return number(x), true
	}
	return "", false
}

type fn = func(a []driver.Value) (driver.Value, error)

// strict returns NULL when an argument is NULL.
func strict(f fn) fn {
	return func(a []driver.Value) (driver.Value, error) {
		for _, x := range a {
			if x == nil {
				return nil, nil
			}
		}
		return f(a)
	}
}

func onText(f func(string) any) fn {
	return strict(func(a []driver.Value) (driver.Value, error) {
		s, ok := text(a[0])
		if !ok {
			return nil, nil
		}
		return f(s), nil
	})
}

// markedError carries an error through SQLite, which only keeps its text.
type markedError struct{ err error }

const failMark = "\x01pg:"

func (e *markedError) Error() string {
	if pg, ok := e.err.(*pgconn.PgError); ok {
		return failMark + pg.Code + pg.Message
	}
	return e.err.Error()
}

func register(d *sqlite.Driver) {
	one := func(t Type) fn {
		return func([]driver.Value) (driver.Value, error) { return now(t), nil }
	}
	newID := func([]driver.Value) (driver.Value, error) { return uuid.NewString(), nil }
	null := func([]driver.Value) (driver.Value, error) { return nil, nil }
	for _, f := range []struct {
		name string
		args int32
		pure bool
		f    fn
	}{
		{"now", 0, false, one(TSTZ)},
		{"gen_random_uuid", 0, false, newID},
		{"uuid_generate_v4", 0, false, newID},
		// Defaults with these are filled in by Insert; elsewhere there is no user.
		{"auth.uid", 0, false, null}, {"auth.role", 0, false, null}, {"auth.email", 0, false, null},
		{"timezone", 2, true, strict(func(a []driver.Value) (driver.Value, error) {
			z, _ := a[0].(string)
			if s, _ := a[1].(string); strings.EqualFold(z, "utc") {
				return parseTime(TS, pgNames[TS], s)
			}
			return nil, pgErr("0A000", "only the time zone UTC is supported")
		})},
		{"goat_fail", 2, false, func(a []driver.Value) (driver.Value, error) {
			c, _ := a[0].(string)
			m, _ := a[1].(string)
			return nil, pgErr(c, m)
		}},
		{"goat_like", 3, true, strict(func(a []driver.Value) (driver.Value, error) {
			s, _ := text(a[0])
			p, _ := text(a[1])
			return truth(like(s, p, a[2] == int64(1))), nil
		})},
		{"goat_get", 3, true, strict(func(a []driver.Value) (driver.Value, error) {
			return jsonGet(a[0], a[1], a[2] == int64(1)), nil
		})},
		{"goat_has", 2, true, strict(func(a []driver.Value) (driver.Value, error) { return jsonHas(a[0], a[1]), nil })},
		{"goat_cast", 3, true, strict(func(a []driver.Value) (driver.Value, error) {
			return convert(a[0], Type(a[1].(int64)), Type(a[2].(int64)))
		})},
		// Functions of PostgreSQL that check constraints and triggers often use.
		{"char_length", 1, true, onText(func(s string) any { return int64(utf8.RuneCountInString(s)) })},
		{"character_length", 1, true, onText(func(s string) any { return int64(utf8.RuneCountInString(s)) })},
		{"btrim", 1, true, onText(func(s string) any { return strings.Trim(s, " ") })},
		{"split_part", 3, true, strict(func(a []driver.Value) (driver.Value, error) {
			s, _ := text(a[0])
			p, _ := text(a[1])
			n, _ := a[2].(int64)
			return splitPart(s, p, n), nil
		})},
		// The rest is for the REST API.
		{"goat_to", 3, true, strict(func(a []driver.Value) (driver.Value, error) {
			from, to := Type(a[1].(int64)), Type(a[2].(int64))
			if from == Bool || to == Text && from != Num || class(from) == Int && class(to) == Int {
				if from == Bool && to != Text {
					return nil, pgErr("42846", "cannot cast type boolean to "+pgNames[to])
				}
				if s, ok := a[0].(string); ok {
					return s, nil
				}
				return convert(a[0], from, to)
			}
			s, ok := text(a[0])
			if !ok {
				return nil, pgErr("42846", "cannot cast type "+pgNames[from]+" to "+pgNames[to])
			}
			c := Column{Type: to, PGType: pgNames[to]}
			return c.FromText(s)
		})},
		{"goat_join", -1, true, func(a []driver.Value) (driver.Value, error) {
			parts := make([]string, len(a))
			for i, x := range a {
				s, _ := x.(string)
				parts[i] = strings.TrimSuffix(strings.TrimPrefix(s, "{"), "}")
			}
			return "{" + strings.Join(parts, ",") + "}", nil
		}},
		{"goat_jcmp", 2, true, strict(func(a []driver.Value) (driver.Value, error) { return jsonCompare(a[0], a[1]), nil })},
		{"goat_contains", 2, true, strict(func(a []driver.Value) (driver.Value, error) {
			x, ok1 := decoded(a[0])
			y, ok2 := decoded(a[1])
			return truth(ok1 && ok2 && contains(x, y, true)), nil
		})},
		{"goat_lower", 1, true, onText(func(s string) any { return strings.ToLower(s) })},
		{"goat_upper", 1, true, onText(func(s string) any { return strings.ToUpper(s) })},
		{"goat_trim", 1, true, onText(func(s string) any { return strings.Trim(s, " ") })},
		{"goat_prefix", 2, true, strict(func(a []driver.Value) (driver.Value, error) {
			s, _ := text(a[0])
			p, _ := text(a[1])
			return truth(strings.HasPrefix(s, p)), nil
		})},
		{"goat_part", 3, true, strict(func(a []driver.Value) (driver.Value, error) {
			s, _ := text(a[0])
			p, _ := text(a[1])
			return splitPart(s, p, a[2].(int64)), nil
		})},
		{"goat_folder", 2, true, strict(func(a []driver.Value) (driver.Value, error) {
			s, _ := text(a[0])
			return folder(s, a[1].(int64)), nil
		})},
		{"goat_filename", 1, true, onText(func(s string) any { return s[strings.LastIndexByte(s, '/')+1:] })},
		{"goat_extension", 1, true, onText(func(s string) any { return extension(s) })},
		// goat_json prints a value of the given type as JSON.
		{"goat_json", 2, true, strict(func(a []driver.Value) (driver.Value, error) { return jsonOf(a[0], Type(a[1].(int64))), nil })},
	} {
		impl := &sqlite.FunctionImpl{NArgs: f.args, Deterministic: f.pure, Scalar: func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
			v, err := f.f(a)
			if err != nil {
				return nil, &markedError{err}
			}
			return v, nil
		}}
		if err := d.RegisterFunction(f.name, impl); err != nil {
			panic(err)
		}
	}
}

func decoded(v driver.Value) (out any, ok bool) {
	s, isText := text(v)
	if !isText {
		return nil, false
	}
	return out, json.Unmarshal([]byte(s), &out) == nil
}

// jsonCompare orders like jsonb: object, array, boolean, number, string, null.
func jsonCompare(a, b driver.Value) driver.Value {
	x, ok1 := decoded(a)
	y, ok2 := decoded(b)
	if !ok1 || !ok2 {
		return nil
	}
	return int64(compareJSON(x, y))
}

func compareJSON(a, b any) int {
	rank := func(v any) int {
		switch v.(type) {
		case string:
			return 1
		case float64:
			return 2
		case bool:
			return 3
		case []any:
			return 4
		case map[string]any:
			return 5
		}
		return 0
	}
	if r := cmp.Compare(rank(a), rank(b)); r != 0 {
		return r
	}
	switch x := a.(type) {
	case string:
		return cmp.Compare(x, b.(string))
	case float64:
		return cmp.Compare(x, b.(float64))
	case bool:
		return cmp.Compare(truth(x), truth(b.(bool)))
	case []any:
		y := b.([]any)
		if r := cmp.Compare(len(x), len(y)); r != 0 {
			return r
		}
		for i := range x {
			if r := compareJSON(x[i], y[i]); r != 0 {
				return r
			}
		}
	case map[string]any:
		y := b.(map[string]any)
		if r := cmp.Compare(len(x), len(y)); r != 0 {
			return r
		}
		for _, k := range slices.Sorted(maps.Keys(x)) {
			v, ok := y[k]
			if !ok {
				return 1
			}
			if r := compareJSON(x[k], v); r != 0 {
				return r
			}
		}
	}
	return 0
}

// contains is jsonb's @>.
func contains(a, b any, top bool) bool {
	switch y := b.(type) {
	case map[string]any:
		x, ok := a.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range y {
			if w, ok := x[k]; !ok || !contains(w, v, false) {
				return false
			}
		}
		return true
	case []any:
		x, ok := a.([]any)
		if !ok {
			return false
		}
		for _, v := range y {
			if !slices.ContainsFunc(x, func(w any) bool { return contains(w, v, false) }) {
				return false
			}
		}
		return true
	}
	if x, ok := a.([]any); ok && top {
		return slices.ContainsFunc(x, func(w any) bool { return compareJSON(w, b) == 0 })
	}
	return compareJSON(a, b) == 0
}

func quoted(s string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func jsonOf(v driver.Value, t Type) string {
	switch x := v.(type) {
	case []byte:
		return quoted(`\x` + hexString(x))
	case int64:
		if t == Bool {
			return strconv.FormatBool(x != 0)
		}
		return strconv.FormatInt(x, 10)
	case float64:
		return number(x)
	case string:
		if t == JSON && json.Valid([]byte(x)) {
			return x
		}
		return quoted(x)
	}
	return "null"
}

const hexDigits = "0123456789abcdef"

func hexString(b []byte) string {
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, hexDigits[c>>4], hexDigits[c&15])
	}
	return string(out)
}
