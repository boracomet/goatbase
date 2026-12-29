package meta

import "strings"

func golang(_ *request, m *metadata) string {
	section := func(rels []relation, ops ...string) string {
		var out []string
		for _, r := range rels {
			if m.has(r.schema) {
				for _, op := range ops {
					out = append(out, m.goStruct(r, op))
				}
			}
		}
		return strings.Join(out, "\n\n")
	}
	var composites []string
	for _, t := range m.types {
		if len(t.attrs) == 0 || !m.has(t.schema) {
			continue
		}
		var fields [][3]string
		for _, a := range t.attrs {
			fields = append(fields, [3]string{pascal(a.name), goType(m.formatOf(a.typ), false, nil), a.name})
		}
		composites = append(composites, goFields(pascal(t.schema)+pascal(t.name), fields))
	}
	return strings.TrimSpace(strings.Join([]string{
		"package database",
		section(m.tables, "Select", "Insert", "Update"),
		section(m.views, "Select"),
		section(m.materializedViews, "Select"),
		strings.Join(composites, "\n\n"),
	}, "\n\n")) + "\n"
}

func (m *metadata) formatOf(id float64) string {
	if t := m.typeByID(id); t != nil {
		return t.format
	}
	panic(thrown("Cannot read properties of undefined (reading 'format')"))
}

// optional tells whether an operation may leave the column out.
func (c column) optional(op string) bool {
	switch op {
	case "Insert":
		return c.nullable || c.identity || c.generated || c.hasDefault
	case "Update":
		return true
	}
	return c.nullable
}

func (m *metadata) goStruct(r relation, op string) string {
	var fields [][3]string
	for _, c := range m.columnsOf(r.id) {
		fields = append(fields, [3]string{pascal(c.name), goType(c.format, c.optional(op), m.types), c.name})
	}
	return goFields(pascal(r.schema)+pascal(r.name)+op, fields)
}

func goFields(name string, fields [][3]string) string {
	w0, w1 := 0, 0
	for _, f := range fields {
		w0, w1 = max(w0, len(f[0])), max(w1, len(f[1]))
	}
	lines := make([]string, len(fields))
	for i, f := range fields {
		tag := "json:" + quote(f[2])
		if strings.Contains(tag, "`") {
			tag = quote(tag)
		} else {
			tag = "`" + tag + "`"
		}
		lines[i] = "  " + f[0] + strings.Repeat(" ", w0-len(f[0])) + " " + f[1] + strings.Repeat(" ", w1-len(f[1])) + " " + tag
	}
	return "type " + name + " struct {\n" + strings.Join(lines, "\n") + "\n}"
}

var goTypes = map[string]string{
	"bool": "bool", "int2": "int16", "int4": "int32", "int8": "int64", "float4": "float32", "float8": "float64", "numeric": "float64",
	"bytea": "[]byte", "bpchar": "string", "varchar": "string", "date": "string", "text": "string", "citext": "string",
	"time": "string", "timetz": "string", "timestamp": "string", "timestamptz": "string", "interval": "string",
	"uuid": "string", "vector": "string", "json": "interface{}", "jsonb": "interface{}",
	"int4range": "string", "int4multirange": "string", "int8range": "string", "int8multirange": "string",
	"numrange": "string", "nummultirange": "string", "tsrange": "string", "tsmultirange": "string",
	"tstzrange": "string", "tstzmultirange": "string", "daterange": "string", "datemultirange": "string",
	"void": "interface{}", "record": "map[string]interface{}",
}

func goType(name string, nullable bool, types []*pgType) string {
	t, composite := goTypes[name], false
	for _, x := range types {
		if x.name == name {
			if len(x.enums) > 0 {
				t = "string"
			}
			composite = composite || len(x.attrs) > 0
		}
	}
	switch {
	case t != "":
		if nullable && !strings.HasSuffix(t, "{}") && t != "[]byte" {
			return "*" + t
		}
		return t
	case composite:
		return "map[string]interface{}"
	case strings.HasPrefix(name, "_"):
		return "[]" + goType(name[1:], nullable, types) + " "
	}
	return "interface{}"
}
