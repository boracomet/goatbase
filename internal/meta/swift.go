package meta

import (
	"fmt"
	"slices"
	"strings"
)

type swiftField struct {
	name, typ, raw string
	identity       bool
}

func swift(q *request, m *metadata) string {
	access := q.params.str("access_control")
	if access == "" {
		access = "internal"
	}
	out := []string{"import Foundation", "import Supabase", ""}
	enum := func(pad, name, conforms string, cases [][2]string) {
		out = append(out, pad+access+" enum "+name+": "+conforms+" {")
		for _, c := range cases {
			out = append(out, pad+"  case "+c[0]+" = "+swiftString(c[1]))
		}
		out = append(out, pad+"}")
	}
	structure := func(name string, fields []swiftField) {
		conforms, id := "Codable, Hashable, Sendable", ""
		if i := slices.IndexFunc(fields, func(f swiftField) bool { return f.identity }); i >= 0 {
			conforms += ", Identifiable"
			if fields[i].name != "id" {
				id = "    " + access + " var id: " + fields[i].typ + " { " + fields[i].name + " }"
			}
		}
		out = append(out, "  "+access+" struct "+name+": "+conforms+" {")
		if id != "" {
			out = append(out, id)
		}
		var keys [][2]string
		for _, f := range fields {
			out = append(out, "    "+access+" let "+f.name+": "+f.typ)
			keys = append(keys, [2]string{f.name, f.raw})
		}
		if keys != nil {
			enum("    ", "CodingKeys", "String, CodingKey", keys)
		}
		out = append(out, "  }")
	}
	in := func(schema string, lists ...[]relation) (rels []relation) {
		for _, r := range slices.Concat(lists...) {
			if r.schema == schema {
				rels = append(rels, r)
			}
		}
		slices.SortStableFunc(rels, func(a, b relation) int { return m.compare(a.name, b.name) })
		return rels
	}
	rel := func(r relation, op string) {
		var fields []swiftField
		for _, c := range m.columnsOf(r.id) {
			fields = append(fields, swiftField{swiftName(c.name), m.swiftType(c.format, c.optional(op)), c.name, c.identity})
		}
		structure(swiftType(r.name)+op, fields)
	}
	for _, schema := range m.schemas {
		out = append(out, access+" enum "+swiftType(schema)+"Schema {")
		for _, t := range m.types {
			if t.schema == schema && len(t.enums) > 0 {
				var cases [][2]string
				for _, v := range t.enums {
					cases = append(cases, [2]string{swiftName(v), v})
				}
				enum("  ", swiftType(t.name), "String, Codable, Hashable, Sendable", cases)
			}
		}
		for _, t := range in(schema, m.tables, m.foreignTables) {
			rel(t, "Select")
			rel(t, "Insert")
			rel(t, "Update")
		}
		for _, v := range in(schema, m.views, m.materializedViews) {
			rel(v, "Select")
		}
		for _, t := range m.types {
			if t.schema == schema && len(t.attrs) > 0 {
				var fields []swiftField
				for _, a := range t.attrs {
					fields = append(fields, swiftField{swiftType(a.name), m.swiftType(m.formatOf(a.typ), false), a.name, false})
				}
				structure(swiftType(t.name), fields)
			}
		}
		out = append(out, "}")
	}
	return strings.Join(out, "\n") + "\n"
}

var swiftTypes = map[string]string{
	"bool": "Bool", "int2": "Int16", "int4": "Int32", "int8": "Int64", "float4": "Float", "float8": "Double",
	"numeric": "Decimal", "decimal": "Decimal", "uuid": "UUID", "bytea": "String", "bpchar": "String",
	"varchar": "String", "date": "String", "text": "String", "citext": "String", "time": "String", "timetz": "String",
	"timestamp": "String", "timestamptz": "String", "interval": "String", "vector": "String",
	"json": "AnyJSON", "jsonb": "AnyJSON", "void": "Void", "record": "JSONObject",
}

func (m *metadata) swiftType(name string, nullable bool) string {
	t := swiftTypes[name]
	if t == "" {
		t = "AnyJSON"
		isEnum := func(x *pgType) bool { return x.name == name && len(x.enums) > 0 }
		named := func(r relation) bool { return r.name == name }
		if inner, ok := strings.CutPrefix(name, "_"); ok {
			t = "[" + m.swiftType(inner, false) + "]"
		} else if slices.ContainsFunc(m.types, isEnum) {
			t = swiftType(name)
		} else if slices.ContainsFunc(m.types, func(x *pgType) bool { return x.name == name }) ||
			slices.ContainsFunc(m.views, named) || slices.ContainsFunc(m.tables, named) {
			t = swiftType(name) + "Select"
		}
	}
	if nullable {
		t += "?"
	}
	return t
}

func swiftType(name string) string {
	if rest, ok := strings.CutPrefix(name, "_"); ok {
		return "_" + pascal(rest)
	}
	return pascal(name)
}

func swiftName(name string) string {
	out := ""
	for i, w := range notAlnum.Split(name, -1) {
		w = strings.ToLower(w)
		if i > 0 && w != "" {
			w = strings.ToUpper(w[:1]) + w[1:]
		}
		out += w
	}
	if out == "in" || out == "default" || out == "case" {
		return "`" + out + "`"
	}
	return out
}

func swiftString(s string) string {
	out := `"`
	for _, r := range s {
		switch {
		case r == '\\' || r == '"':
			out += `\` + string(r)
		case r == '\t':
			out += `\t`
		case r == '\n':
			out += `\n`
		case r == '\r':
			out += `\r`
		case r < 0x20 || r == 0x7f || r == 0x2028 || r == 0x2029:
			out += fmt.Sprintf(`\u{%x}`, r)
		default:
			out += string(r)
		}
	}
	return out + `"`
}
