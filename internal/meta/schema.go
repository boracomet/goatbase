package meta

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// schema is the part of JSON Schema the routes use, with the coercion and the
// messages of ajv as Fastify configures it.
type schema struct {
	typ      string // empty accepts anything
	required []string
	props    []prop
	items    *schema
	values   *schema // of every property, for records
	anyOf    []*schema
	constant string
	pattern  *regexp.Regexp
}

type prop struct {
	name string
	s    *schema
}

var (
	unknown = &schema{}
	str     = &schema{typ: "string"}
	boolean = &schema{typ: "boolean"}
	integer = &schema{typ: "integer"}
	null    = &schema{typ: "null"}
)

func enum(values ...string) *schema {
	s := &schema{}
	for _, v := range values {
		s.anyOf = append(s.anyOf, &schema{typ: "string", constant: v})
	}
	return s
}

func arrayOf(s *schema) *schema { return &schema{typ: "array", items: s} }

func toNumber(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "_xXpPnN") {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}

func coerce(v any, typ string) (any, bool) {
	if a, ok := v.([]any); ok && typ != "array" && len(a) == 1 {
		v = a[0]
	}
	switch typ {
	case "string":
		switch v.(type) {
		case nil:
			return "", true
		case string, bool, float64:
			return text(v), true
		}
	case "integer":
		f, ok := 0.0, true
		switch x := v.(type) {
		case nil:
		case bool:
			if x {
				f = 1
			}
		case float64:
			f = x
		case string:
			f, ok = toNumber(x)
		default:
			ok = false
		}
		return f, ok && f == math.Trunc(f) && !math.IsInf(f, 0)
	case "boolean":
		switch v {
		case true, "true", 1.0:
			return true, true
		case false, "false", 0.0, nil:
			return false, true
		}
	case "null":
		switch v {
		case nil, "", 0.0, false:
			return nil, true
		}
	case "array":
		switch v.(type) {
		case []any:
			return v, true
		case *object:
			return nil, false
		}
		return []any{v}, true
	case "object":
		o, ok := v.(*object)
		return o, ok
	}
	return nil, false
}

// check returns the coerced value, or ajv's message. path is "body",
// "querystring/limit" and so on.
func (s *schema) check(path string, v any) (any, string) {
	if s.anyOf != nil {
		msgs := ""
		for _, o := range s.anyOf {
			r, msg := o.check(path, v)
			if msg == "" {
				return r, ""
			}
			msgs += msg + ", "
		}
		return nil, msgs + path + " must match a schema in anyOf"
	}
	if s.typ == "" {
		return v, ""
	}
	v, ok := coerce(v, s.typ)
	if !ok {
		return nil, path + " must be " + s.typ
	}
	switch x := v.(type) {
	case string:
		if s.constant != "" && x != s.constant {
			return nil, path + " must be equal to constant"
		}
		if s.pattern != nil && !s.pattern.MatchString(x) {
			return nil, path + ` must match pattern "` + s.pattern.String() + `"`
		}
	case []any:
		for i := range x {
			c, msg := s.items.check(path+"/"+strconv.Itoa(i), x[i])
			if msg != "" {
				return nil, msg
			}
			x[i] = c
		}
	case *object:
		for _, r := range s.required {
			if x.find(r) < 0 {
				return nil, path + " must have required property '" + r + "'"
			}
		}
		for _, p := range s.props {
			if i := x.find(p.name); i >= 0 {
				c, msg := p.s.check(path+"/"+p.name, x.vals[i])
				if msg != "" {
					return nil, msg
				}
				x.vals[i] = c
			}
		}
		if s.values != nil {
			for i, k := range x.keys {
				c, msg := s.values.check(path+"/"+k, x.vals[i])
				if msg != "" {
					return nil, msg
				}
				x.vals[i] = c
			}
		}
	}
	return v, ""
}
