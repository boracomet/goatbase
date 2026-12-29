package meta

import (
	"regexp"
	"strings"
)

const pythonHead = `from __future__ import annotations

import datetime
import uuid
from typing import (
    Annotated,
    Any,
    List,
    Literal,
    Optional,
    TypedDict,
)
from typing_extensions import NotRequired, TypeAlias

from pydantic import BaseModel, Field, JsonValue`

func python(_ *request, m *metadata) string {
	var enums, tables, views, materialized, composites []string
	class := func(name, base string, attrs []string) string {
		if len(attrs) == 0 {
			attrs = []string{"    pass"}
		}
		return "class " + name + "(" + base + "):\n" + strings.Join(attrs, "\n")
	}
	field := func(name, typ string, nullable bool) string {
		if nullable {
			typ = "Optional[" + typ + "]"
		}
		return "    " + pyName(name) + ": " + typ + " = Field(alias=" + quote(name) + ")"
	}
	model := func(r relation) string {
		if !m.has(r.schema) {
			panic(thrown("Schema " + quote(r.schema) + " is missing from the generator metadata"))
		}
		var attrs []string
		for _, c := range m.columnsOf(r.id) {
			attrs = append(attrs, field(c.name, m.pyType(c.format, c.typeSchema), c.nullable))
		}
		return class(pascal(r.schema)+pascal(r.name), "BaseModel", attrs)
	}
	dict := func(r relation, op string) string {
		var attrs []string
		for _, c := range m.columnsOf(r.id) {
			t := m.pyType(c.format, c.typeSchema)
			if c.nullable {
				t = "Optional[" + t + "]"
			}
			t = "Annotated[" + t + ", Field(alias=" + quote(c.name) + ")]"
			if op == "Update" || c.nullable || c.identity || c.hasDefault {
				t = "NotRequired[" + t + "]"
			}
			attrs = append(attrs, "    "+pyName(c.name)+": "+t)
		}
		return class(pascal(r.schema)+pascal(r.name)+op, "TypedDict", attrs)
	}
	for _, t := range m.types {
		if len(t.enums) > 0 {
			variants := make([]string, len(t.enums))
			for i, v := range t.enums {
				variants[i] = quote(v)
			}
			enums = append(enums, pascal(t.schema)+pascal(t.name)+": TypeAlias = Literal["+strings.Join(variants, ", ")+"]")
		}
		if len(t.attrs) > 0 && m.has(t.schema) {
			var attrs []string
			for _, a := range t.attrs {
				at := m.typeByID(a.typ)
				if at == nil {
					panic(thrown("Cannot read properties of undefined (reading 'name')"))
				}
				attrs = append(attrs, field(a.name, m.pyType(at.name, at.schema), true))
			}
			composites = append(composites, class(pascal(t.schema)+pascal(t.name), "BaseModel", attrs))
		}
	}
	for _, t := range m.tables {
		tables = append(tables, model(t), dict(t, "Insert"), dict(t, "Update"))
	}
	for _, v := range m.views {
		views = append(views, model(v))
	}
	for _, v := range m.materializedViews {
		materialized = append(materialized, model(v))
	}
	out := pythonHead
	for _, s := range [][]string{enums, tables, views, materialized, composites} {
		out += "\n\n" + strings.Join(s, "\n\n")
	}
	return strings.TrimSpace(out) + "\n"
}

var notAlnums = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func pyName(name string) string {
	return strings.ToLower(strings.Join(notAlnums.Split(name, -1), "_"))
}

var pyTypes = map[string]string{
	"bool": "bool", "int2": "int", "int4": "int", "int8": "int", "float4": "float", "float8": "float", "numeric": "float",
	"bytea": "bytes", "bpchar": "str", "varchar": "str", "string": "str", "date": "datetime.date", "text": "str",
	"citext": "str", "time": "datetime.time", "timetz": "datetime.time", "timestamp": "datetime.datetime",
	"timestamptz": "datetime.datetime", "uuid": "uuid.UUID", "vector": "list[Any]", "interval": "str",
	"json": "JsonValue", "jsonb": "JsonValue",
	"int4range": "str", "int4multirange": "str", "int8range": "str", "int8multirange": "str",
	"numrange": "str", "nummultirange": "str", "tsrange": "str", "tsmultirange": "str",
	"tstzrange": "str", "tstzmultirange": "str", "daterange": "str", "datemultirange": "str",
	"void": "None", "record": "dict[str, Any]",
}

func (m *metadata) pyType(name, schema string) string {
	if inner, ok := strings.CutPrefix(name, "_"); ok {
		return "List[" + m.pyType(inner, schema) + "]"
	}
	var found *pgType
	for _, t := range m.types {
		if t.name == name && t.schema == schema {
			found = t
		}
	}
	mapped := pyTypes[name]
	if found != nil && (len(found.enums) > 0 || mapped == "") {
		return pascal(found.schema) + pascal(found.name)
	}
	if mapped != "" {
		return mapped
	}
	return "Any"
}
