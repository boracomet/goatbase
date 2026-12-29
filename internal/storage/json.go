package storage

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// encodeJSON writes what JSON.stringify would: no HTML escaping, no newline.
func encodeJSON(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b := encodeJSON(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

type message struct {
	Message string `json:"message"`
}

// jsTime prints like Date.prototype.toISOString.
type jsTime struct{ time.Time }

const isoMillis = "2006-01-02T15:04:05.000Z"

func iso(t time.Time) string { return t.UTC().Format(isoMillis) }

func (t jsTime) MarshalJSON() ([]byte, error) { return []byte(`"` + iso(t.Time) + `"`), nil }

func (t *jsTime) Scan(v any) error {
	switch x := v.(type) {
	case time.Time:
		t.Time = x
	case string: // SQLite
		t.Time = parseLite(x)
	}
	return nil
}

// schema is the small part of JSON Schema the routes use, with the type
// coercion and the messages of ajv as Fastify configures it.
type schema struct {
	typ      string
	required []string
	props    []prop
	items    *schema
	anyOf    []*schema
	enum     []string
	pattern  *regexp.Regexp
	min, max *float64
	minItems int
	maxItems int
	nullable bool
	closed   bool // additionalProperties: false, which strips
}

type prop struct {
	name string
	s    *schema
}

func f64(f float64) *float64 { return &f }

var (
	str     = &schema{typ: "string"}
	boolean = &schema{typ: "boolean"}
)

func enumOf(v ...string) *schema { return &schema{typ: "string", enum: v} }
func intMin(n float64) *schema   { return &schema{typ: "integer", min: f64(n)} }

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func coerce(v any, typ string) (any, bool) {
	if a, ok := v.([]any); ok && typ != "array" && len(a) == 1 {
		v = a[0]
	}
	switch typ {
	case "string":
		switch x := v.(type) {
		case string:
			return x, true
		case nil:
			return "", true
		case bool:
			return strconv.FormatBool(x), true
		}
		if f, ok := num(v); ok {
			return strconv.FormatFloat(f, 'f', -1, 64), true
		}
	case "integer", "number":
		f, ok := num(v)
		if !ok {
			switch x := v.(type) {
			case nil:
				f, ok = 0, true
			case bool:
				if x {
					f = 1
				}
				ok = true
			case string:
				if x != "" {
					p, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
					f, ok = p, err == nil
				}
			}
		}
		if !ok || math.IsInf(f, 0) || math.IsNaN(f) || (typ == "integer" && f != math.Trunc(f)) {
			return nil, false
		}
		return f, true
	case "boolean":
		switch x := v.(type) {
		case bool:
			return x, true
		case nil:
			return false, true
		case string:
			if x == "true" || x == "false" {
				return x == "true", true
			}
		}
		if f, ok := num(v); ok && (f == 0 || f == 1) {
			return f == 1, true
		}
	case "array":
		switch v.(type) {
		case []any:
			return v, true
		case map[string]any:
			return nil, false
		}
		return []any{v}, true
	case "object":
		m, ok := v.(map[string]any)
		return m, ok
	}
	return nil, false
}

// check returns the coerced value, or the message ajv gives for the first
// violation. path is "body", "body/sortBy", "querystring" and so on.
func (s *schema) check(path string, v any) (any, string) {
	if v == nil && s.nullable {
		return nil, ""
	}
	if s.anyOf != nil {
		msgs := ""
		for _, o := range s.anyOf {
			r, msg := o.check(path, v)
			if msg == "" {
				return r, ""
			}
			msgs += msg + ", "
			if _, isNum := v.(float64); o.typ == "integer" && !isNum {
				msgs += path + ` must pass "finite" keyword validation, `
			}
		}
		return nil, msgs + path + " must match a schema in anyOf"
	}
	v, ok := coerce(v, s.typ)
	if !ok {
		t := s.typ
		if s.nullable {
			t += ",null"
		}
		return nil, path + " must be " + t
	}
	switch x := v.(type) {
	case map[string]any:
		for _, r := range s.required {
			if _, ok := x[r]; !ok {
				return nil, path + " must have required property '" + r + "'"
			}
		}
		for _, p := range s.props {
			if cur, ok := x[p.name]; ok {
				c, msg := p.s.check(path+"/"+p.name, cur)
				if msg != "" {
					return nil, msg
				}
				x[p.name] = c
			}
		}
		if s.closed {
			for k := range x {
				if !slices.ContainsFunc(s.props, func(p prop) bool { return p.name == k }) {
					delete(x, k)
				}
			}
		}
	case []any:
		if len(x) < s.minItems {
			return nil, path + " must NOT have fewer than " + strconv.Itoa(s.minItems) + " items"
		}
		if s.maxItems > 0 && len(x) > s.maxItems {
			return nil, path + " must NOT have more than " + strconv.Itoa(s.maxItems) + " items"
		}
		for i := range x {
			c, msg := s.items.check(path+"/"+strconv.Itoa(i), x[i])
			if msg != "" {
				return nil, msg
			}
			x[i] = c
		}
	case float64:
		if s.min != nil && x < *s.min {
			return nil, path + " must be >= " + strconv.FormatFloat(*s.min, 'f', -1, 64)
		}
		if s.max != nil && x > *s.max {
			return nil, path + " must be <= " + strconv.FormatFloat(*s.max, 'f', -1, 64)
		}
	case string:
		if s.enum != nil && !slices.Contains(s.enum, x) {
			return nil, path + " must be equal to one of the allowed values"
		}
		if s.pattern != nil && !s.pattern.MatchString(x) {
			return nil, path + ` must match pattern "` + s.pattern.String() + `"`
		}
	}
	return v, ""
}

func errValidation(msg string) *Error { return newErr(400, "InvalidRequest", "Error", msg) }

// values gives typed access to a validated body or query.
type values map[string]any

func (v values) has(k string) bool { _, ok := v[k]; return ok }
func (v values) str(k string) string {
	s, _ := v[k].(string)
	return s
}
func (v values) opt(k string) *string {
	if s, ok := v[k].(string); ok {
		return &s
	}
	return nil
}
func (v values) bool(k string) bool { b, _ := v[k].(bool); return b }
func (v values) int(k string, def int64) int64 {
	if f, ok := v[k].(float64); ok {
		return clampInt(f)
	}
	return def
}
func (v values) sub(k string) values { m, _ := v[k].(map[string]any); return m }

func clampInt(f float64) int64 {
	if f >= math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(f)
}

// strings16 is the length JavaScript would report.
func utf16Units(s string) []uint16 {
	out := make([]uint16, 0, len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r >= 0x10000 {
			r -= 0x10000
			out = append(out, uint16(0xD800+(r>>10)), uint16(0xDC00+(r&0x3FF)))
		} else {
			out = append(out, uint16(r))
		}
		i += n
	}
	return out
}
