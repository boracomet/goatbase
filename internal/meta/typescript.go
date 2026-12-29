package meta

import (
	_ "embed"
	"slices"
	"strings"
	"unicode"
)

// tsHelpers are the types after the Database type, which never change.
//
//go:embed helpers.ts.txt
var tsHelpers string

const tsHead = `export type Json =
  | string
  | number
  | boolean
  | null
  | { [key: string]: Json | undefined }
  | Json[]

export type Database = `

// tsType is a type expression.
type tsType struct {
	kind    string // raw, object, union, both (an intersection), array, args or tuple
	text    string // of raw, and the name in front of args
	items   []*tsType
	members []tsMember
	open    bool // an object over several lines
}

type tsMember struct {
	key      string // as printed
	optional bool
	typ      *tsType
}

func rawType(s string) *tsType     { return &tsType{kind: "raw", text: s} }
func literalType(s string) *tsType { return rawType(tsString(s)) }
func openObject(m ...tsMember) *tsType {
	return &tsType{kind: "object", members: m, open: true}
}
func member(name string, t *tsType) tsMember { return tsMember{tsKey(name), false, t} }

func union(types ...*tsType) *tsType {
	u := &tsType{kind: "union"}
	for _, t := range types {
		if t.kind == "union" {
			u.items = append(u.items, t.items...)
		} else {
			u.items = append(u.items, t)
		}
	}
	if len(u.items) == 1 {
		return u.items[0]
	}
	return u
}

func literalUnion(list []string) *tsType {
	types := make([]*tsType, len(list))
	for i, s := range list {
		types[i] = literalType(s)
	}
	return union(types...)
}

func arrayType(t *tsType) *tsType { return &tsType{kind: "array", items: []*tsType{t}} }

// suffixArray appends [] to the text of the type, which binds to the last part
// of a union or an intersection only.
func suffixArray(t *tsType) *tsType {
	if t.kind != "union" && t.kind != "both" {
		return arrayType(t)
	}
	n := len(t.items) - 1
	return &tsType{kind: t.kind, items: append(slices.Clone(t.items[:n]), arrayType(t.items[n]))}
}

func tsTuple(list []string) *tsType {
	t := &tsType{kind: "tuple"}
	for _, s := range list {
		t.items = append(t.items, literalType(s))
	}
	return t
}

// tsString quotes like Prettier: double quotes unless that needs more escapes.
func tsString(s string) string {
	q := quote(s)
	if strings.Count(s, `"`) <= strings.Count(s, "'") {
		return q
	}
	body := strings.ReplaceAll(q[1:len(q)-1], "'", `\'`)
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' {
			i++
			if body[i] != '"' {
				b.WriteByte('\\')
			}
		}
		b.WriteByte(body[i])
	}
	return "'" + b.String() + "'"
}

func tsKey(name string) string {
	for i, r := range name {
		ok := r == '$' || r == '_' || unicode.IsLetter(r) || unicode.Is(unicode.Nl, r)
		if i > 0 {
			ok = ok || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Pc, r)
		}
		if !ok {
			return tsString(name)
		}
	}
	if name == "" {
		return `""`
	}
	return name
}

func (t *tsType) doc() doc {
	items := make([]doc, len(t.items))
	for i, x := range t.items {
		items[i] = x.doc()
	}
	switch t.kind {
	case "object":
		if len(t.members) == 0 {
			return "{}"
		}
		for _, m := range t.members {
			key := m.key
			if m.optional {
				key += "?"
			}
			items = append(items, concat{key + ": ", m.typ.doc()})
		}
		return newGroup(t.open, "{", nest{2, concat{space, join(concat{ifBreak{"", ";"}, space}, items)}}, space, "}")
	case "union":
		objects := 0
		for i, x := range t.items {
			if x.kind == "object" {
				objects++
			}
			items[i] = nest{2, items[i]}
		}
		if objects == 1 && t.nulls() == len(t.items)-1 {
			return concat{t.items[0].doc(), " | null"}
		}
		return newGroup(false, nest{2, unionBody(items)})
	case "both":
		return newGroup(false, join(" & ", items))
	case "array":
		if inner := t.items[0]; inner.kind == "union" {
			parts := make([]doc, len(inner.items))
			for i, x := range inner.items {
				parts[i] = nest{2, x.doc()}
			}
			return concat{"(", newGroup(false, nest{2, unionBody(parts)}, soft), ")[]"}
		}
		return concat{items[0], "[]"}
	case "args":
		if len(items) == 1 {
			return concat{t.text, "<", items[0], ">"}
		}
		return concat{t.text, newGroup(false, "<", nest{2, concat{soft, join(concat{",", space}, items)}}, soft, ">")}
	case "tuple":
		if len(items) == 0 {
			return "[]"
		}
		return newGroup(false, "[", nest{2, concat{soft, join(concat{",", space}, items)}}, ifBreak{",", ""}, soft, "]")
	}
	return t.text
}

func unionBody(items []doc) doc {
	return concat{ifBreak{concat{space, "| "}, ""}, join(concat{space, "| "}, items)}
}

func (t *tsType) nulls() (n int) {
	for _, x := range t.items {
		if x.kind == "raw" && x.text == "null" {
			n++
		}
	}
	return n
}

// tsWriter generates one document.
type tsWriter struct {
	*metadata
	byID      map[float64]*pgType
	columns   map[float64][]column
	names     map[float64]string // of relations
	functions map[string][]tsFunc
	oneToOne  bool
}

type tsFunc struct {
	pgFunc
	in []funcArg // the arguments a caller gives
}

func (f tsFunc) sole() *funcArg {
	if len(f.in) == 1 {
		return &f.in[0]
	}
	return nil
}

func typescript(q *request, m *metadata) string {
	w := &tsWriter{
		metadata: m, byID: map[float64]*pgType{}, columns: map[float64][]column{}, names: map[float64]string{},
		functions: map[string][]tsFunc{}, oneToOne: q.params.get("detect_one_to_one_relationships") == "true",
	}
	for _, t := range m.types {
		w.byID[t.id] = t
	}
	for _, r := range slices.Concat(m.tables, m.foreignTables, m.views, m.materializedViews) {
		w.names[r.id] = r.name
	}
	for _, c := range m.columns {
		w.columns[c.table] = append(w.columns[c.table], c)
	}
	for _, f := range m.functions {
		fn := tsFunc{pgFunc: f}
		for _, a := range f.args {
			if a.mode == "in" || a.mode == "inout" || a.mode == "variadic" {
				fn.in = append(fn.in, a)
			}
		}
		if m.has(f.schema) && w.callable(fn) {
			w.functions[f.schema] = append(w.functions[f.schema], fn)
		}
	}

	db, constants := openObject(), []doc{}
	version, _ := q.params.get("postgrest_version").(string)
	if strings.ContainsAny(version, "'\\\n\r") {
		panic(thrown("oxfmt failed to format generated TypeScript output: Unterminated string"))
	}
	if version != "" {
		db.members = append(db.members, tsMember{
			"// Allows to automatically instantiate createClient with right options\n" +
				"  // instead of createClient<Database, { PostgrestVersion: 'XX' }>(URL, KEY)\n  __InternalSupabase",
			false, openObject(member("PostgrestVersion", literalType(version))),
		})
	}
	for _, s := range m.schemas {
		db.members = append(db.members, member(s, w.schema(s)))
		var enums []doc
		for _, t := range w.typesOf(s, func(t *pgType) bool { return len(t.enums) > 0 }) {
			enums = append(enums, concat{tsKey(t.name) + ": ", tsTuple(t.enums).doc()})
		}
		constants = append(constants, concat{tsKey(s) + ": ", jsObject([]doc{concat{"Enums: ", jsObject(enums)}})})
	}
	return tsHead + printDoc(db.doc(), 80) + "\n\n" + tsHelpers +
		"export const Constants = " + printDoc(jsObject(constants), 80) + " as const\n"
}

func jsObject(members []doc) doc {
	if len(members) == 0 {
		return "{}"
	}
	return concat{"{", nest{2, concat{hard, join(concat{",", hard}, members)}}, ",", hard, "}"}
}

// callable tells whether PostgREST can call the function.
func (w *tsWriter) callable(f tsFunc) bool {
	named, defaults := true, true
	for _, a := range f.in {
		if a.name == "" {
			named = false
			defaults = defaults && a.hasDefault && unnamedType(a.typ)
		}
	}
	if named || defaults {
		return true
	}
	a := f.sole()
	return a != nil && (unnamedType(a.typ) || w.rowType(a.typ) != nil)
}

// unnamedType lists json, jsonb and text, which a function may take without a
// name.
func unnamedType(id float64) bool { return id == 114 || id == 3802 || id == 25 }

// rowType is the type when it is the row of a relation.
func (w *tsWriter) rowType(id float64) *pgType {
	if t := w.byID[id]; t != nil && t.relation != 0 {
		return t
	}
	return nil
}

// returnedTable is the name of the relation, or composite type, returned.
func (w *tsWriter) returnedTable(f pgFunc) string {
	if f.returnRelation == 0 {
		return ""
	}
	if n := w.names[f.returnRelation]; n != "" {
		return n
	}
	if t := w.rowType(f.returnID); t != nil {
		return t.name
	}
	return ""
}

func (w *tsWriter) typesOf(schema string, want func(*pgType) bool) (out []*pgType) {
	for _, t := range w.types {
		if t.schema == schema && want(t) {
			out = append(out, t)
		}
	}
	return out
}

func (w *tsWriter) relationsOf(schema string, lists ...[]relation) (out []relation) {
	for _, r := range slices.Concat(lists...) {
		if r.schema == schema {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b relation) int { return w.compare(a.name, b.name) })
	return out
}

func (w *tsWriter) schema(name string) *tsType {
	section := func(key string, members []tsMember) tsMember {
		if len(members) == 0 {
			members = []tsMember{{"[_ in never]", false, rawType("never")}}
		}
		return tsMember{key, false, openObject(members...)}
	}
	var tables, views, enums, composites []tsMember
	for _, t := range w.relationsOf(name, w.tables, w.foreignTables) {
		tables = append(tables, member(t.name, w.relation(t, false)))
	}
	for _, v := range w.relationsOf(name, w.views, w.materializedViews) {
		views = append(views, member(v.name, w.relation(v, true)))
	}
	for _, t := range w.typesOf(name, func(t *pgType) bool { return len(t.enums) > 0 }) {
		enums = append(enums, member(t.name, literalUnion(t.enums)))
	}
	for _, t := range w.typesOf(name, func(t *pgType) bool { return len(t.attrs) > 0 }) {
		o := openObject()
		for _, a := range t.attrs {
			o.members = append(o.members, member(a.name, orNull(w.typeByOID(a.typ), true)))
		}
		composites = append(composites, member(t.name, o))
	}
	return openObject(section("Tables", tables), section("Views", views), section("Functions", w.functionTypes(name)),
		section("Enums", enums), section("CompositeTypes", composites))
}

func (w *tsWriter) typeByOID(id float64) *tsType {
	if t := w.byID[id]; t != nil {
		return w.convert(t.name, t.schema)
	}
	return rawType("unknown")
}

// orNull adds null, which unknown includes, and keeps Json from having it.
func orNull(t *tsType, nullable bool) *tsType {
	raw := ""
	if t.kind == "raw" {
		raw = t.text
	}
	switch {
	case raw == "Json" && !nullable:
		return &tsType{kind: "args", text: "NonNullable", items: []*tsType{t}}
	case raw == "unknown" || !nullable:
		return t
	}
	return union(t, rawType("null"))
}

func (w *tsWriter) relation(r relation, view bool) *tsType {
	row, insert, update := openObject(), openObject(), openObject()
	taken := map[string]bool{}
	for _, c := range w.columns[r.id] {
		taken[c.name] = true
		t := w.convert(c.format, c.typeSchema)
		row.members = append(row.members, member(c.name, orNull(t, c.nullable)))
		in := tsMember{tsKey(c.name), c.nullable || c.identity || c.hasDefault, orNull(t, c.nullable)}
		up := tsMember{in.key, true, in.typ}
		never := c.always || c.generated
		if view {
			never = !c.updatable
			in = tsMember{in.key, true, orNull(t, true)}
			up = in
		}
		if never {
			in = tsMember{in.key, true, rawType("never")}
			up = in
		}
		insert.members, update.members = append(insert.members, in), append(update.members, up)
	}
	var computed []string
	for _, f := range w.functions[r.schema] {
		if !taken[f.name] && w.computes(f, r) {
			taken[f.name] = true
			computed = append(computed, f.name)
			row.members = append(row.members, member(f.name, orNull(w.returnType(f.pgFunc), true)))
		}
	}
	fields := rawType("never")
	if computed != nil {
		fields = literalUnion(computed)
	}
	out := openObject(member("Row", row), member("ComputedFields", fields))
	if !view || r.insert {
		out.members = append(out.members, member("Insert", insert))
	}
	if !view || r.update {
		out.members = append(out.members, member("Update", update))
	}
	keys := &tsType{kind: "tuple"}
	for _, k := range w.relationships {
		if k.schema != r.schema || k.relation != r.name || k.refSchema != r.schema {
			continue
		}
		o := openObject(member("foreignKeyName", literalType(k.name)), member("columns", tsTuple(k.columns)))
		if w.oneToOne {
			o.members = append(o.members, member("isOneToOne", boolType(k.oneToOne)))
		}
		o.members = append(o.members, member("referencedRelation", literalType(k.refRelation)),
			member("referencedColumns", tsTuple(k.refColumns)))
		keys.items = append(keys.items, o)
	}
	out.members = append(out.members, member("Relationships", keys))
	return out
}

func boolType(b bool) *tsType {
	if b {
		return rawType("true")
	}
	return rawType("false")
}

// computes tells whether the function is a computed field of the relation.
func (w *tsWriter) computes(f tsFunc, r relation) bool {
	if a := f.sole(); a != nil {
		if t := w.rowType(a.typ); t != nil {
			return t.relation == r.id
		}
	}
	return f.argTypes == r.name
}

func (w *tsWriter) functionTypes(schema string) (out []tsMember) {
	names, groups := &object{}, map[string][]tsFunc{}
	for _, f := range w.functions[schema] {
		names.set(f.name, nil)
		groups[f.name] = append(groups[f.name], f)
	}
	for _, i := range names.order() {
		fns := groups[names.keys[i]]
		slices.SortStableFunc(fns, func(a, b tsFunc) int {
			if c := w.compare(a.argTypes, b.argTypes); c != 0 {
				return c
			}
			return w.compare(a.returnType, b.returnType)
		})
		var signatures []*tsType
		for i := range fns {
			signatures = append(signatures, w.signature(fns, i))
		}
		out = append(out, member(names.keys[i], union(signatures...)))
	}
	return out
}

func (w *tsWriter) signature(fns []tsFunc, at int) *tsType {
	f := fns[at]
	in := &tsType{kind: "args", text: "Record", items: []*tsType{rawType("PropertyKey"), rawType("never")}}
	if len(f.in) > 0 {
		in = &tsType{kind: "object"}
		for _, a := range f.in {
			in.members = append(in.members, tsMember{tsKey(a.name), a.hasDefault, w.argType(a)})
		}
	}
	table := w.returnedTable(f.pgFunc)
	message := w.conflict(fns, at)
	if a := f.sole(); message == "" && a != nil && a.name == "" && w.rowType(a.typ) != nil && table == "" {
		message = "the function " + f.schema + "." + f.name + " with parameter or with a single unnamed json/jsonb parameter, but no matches were found in the schema cache"
	}
	ret := w.returnType(f.pgFunc)
	if message != "" {
		ret = &tsType{kind: "both", items: []*tsType{
			{kind: "object", members: []tsMember{member("error", rawType("true"))}}, literalType(message),
		}}
	}
	many := f.prorows > 1
	if f.set && (many || table == "") {
		ret = suffixArray(ret)
	}
	out := &tsType{kind: "object", members: []tsMember{member("Args", in), member("Returns", ret)}}
	if table != "" {
		from, one := "*", !many
		if len(f.args) == 1 {
			if t := w.rowType(f.args[0].typ); t != nil {
				from, one = t.format, one || !f.set
			}
		}
		out.members = append(out.members, member("SetofOptions", openObject(
			member("from", literalType(from)), member("to", literalType(table)),
			member("isOneToOne", boolType(one)), member("isSetofReturn", boolType(f.set)),
		)))
	}
	return out
}

func (w *tsWriter) argType(a funcArg) *tsType {
	t := w.typeByOID(a.typ)
	if a.name == "" || w.byID[a.typ] == nil {
		return t
	}
	// PostgREST fills the columns; computed fields are never input.
	if ref := w.reference(w.byID[a.typ].name, w.byID[a.typ].schema); ref != "" && t.text == ref+`["Row"]` {
		return &tsType{kind: "args", text: "Omit", items: []*tsType{t, rawType(ref + `["ComputedFields"]`)}}
	}
	return t
}

// conflict explains why PostgREST cannot tell overloaded functions apart.
func (w *tsWriter) conflict(fns []tsFunc, at int) string {
	const advice = ". Try renaming the parameters or the function itself in the database so function overloading can be resolved"
	f := fns[at]
	typeName := func(id float64) string {
		if t := w.byID[id]; t != nil {
			return t.name
		}
		return "unknown"
	}
	prefix := "Could not choose the best candidate function between: "
	name, sole := f.schema+"."+f.name, f.sole()
	list := []tsFunc{f}
	for i, o := range fns {
		other := o.sole()
		if i == at || other == nil {
			continue
		}
		if len(f.in) == 0 && other.name == "" && other.hasDefault {
			return prefix + name + "(), " + name + "( => " + typeName(o.returnID) + ")" + advice
		}
		if sole != nil && sole.name != "" && other.name == sole.name && other.typ != sole.typ {
			list = append(list, o)
		}
	}
	if len(list) == 1 {
		return ""
	}
	slices.SortStableFunc(list, func(a, b tsFunc) int { return int(a.in[0].typ - b.in[0].typ) })
	texts := make([]string, len(list))
	for i, o := range list {
		texts[i] = name + "(" + o.in[0].name + " => " + typeName(o.in[0].typ) + ")"
	}
	return prefix + strings.Join(texts, ", ") + advice
}

func (w *tsWriter) returnType(f pgFunc) *tsType {
	table := openObject()
	for _, a := range f.args {
		if a.mode == "table" {
			table.members = append(table.members, member(a.name, w.typeByOID(a.typ)))
		}
	}
	if len(table.members) > 0 {
		return table
	}
	for _, r := range slices.Concat(w.tables, w.foreignTables, w.views, w.materializedViews) {
		if r.schema == f.schema && r.id == f.returnRelation {
			for _, c := range w.columns[r.id] {
				table.members = append(table.members, member(c.name, orNull(w.convert(c.format, c.typeSchema), c.nullable)))
			}
			return table
		}
	}
	return w.typeByOID(f.returnID)
}

// convert maps the name of a type. schema is where the type lives.
func (w *tsWriter) convert(name, schema string) *tsType {
	switch name {
	case "bool":
		return rawType("boolean")
	case "int2", "int4", "int8", "float4", "float8", "numeric":
		return rawType("number")
	case "bytea", "bpchar", "varchar", "date", "text", "citext", "time", "timetz", "timestamp", "timestamptz",
		"uuid", "vector", "interval":
		return rawType("string")
	case "json", "jsonb":
		return rawType("Json")
	case "void":
		return rawType("undefined")
	case "record":
		return &tsType{kind: "args", text: "Record", items: []*tsType{rawType("string"), rawType("unknown")}}
	}
	if inner, ok := strings.CutPrefix(name, "_"); ok {
		return arrayType(w.convert(inner, schema))
	}
	if t := w.named(name, schema, func(t *pgType) bool { return len(t.enums) > 0 }); t != nil {
		if w.has(t.schema) {
			return rawType(reference(t.schema, "Enums", t.name))
		}
		return literalUnion(t.enums)
	}
	if t := w.named(name, schema, func(t *pgType) bool { return len(t.attrs) > 0 }); t != nil {
		if w.has(t.schema) {
			return rawType(reference(t.schema, "CompositeTypes", t.name))
		}
		return rawType("unknown")
	}
	if ref := w.reference(name, schema); ref != "" {
		return rawType(ref + `["Row"]`)
	}
	return rawType("unknown")
}

// named finds a type, in the given schema if possible.
func (w *tsWriter) named(name, schema string, want func(*pgType) bool) (found *pgType) {
	for _, t := range w.types {
		if t.name == name && want(t) {
			if t.schema == schema {
				return t
			}
			if found == nil {
				found = t
			}
		}
	}
	return found
}

func reference(schema, kind, name string) string {
	return "Database[" + tsString(schema) + `]["` + kind + `"][` + tsString(name) + "]"
}

// reference points at the relation whose row type has this name.
func (w *tsWriter) reference(name, schema string) string {
	for _, anywhere := range []bool{false, true} {
		for i, list := range [][]relation{w.tables, w.foreignTables, w.views, w.materializedViews} {
			for _, r := range list {
				if r.name != name || !anywhere && r.schema != schema {
					continue
				}
				if !w.has(r.schema) {
					return ""
				}
				return reference(r.schema, []string{"Tables", "Views"}[i/2], r.name)
			}
		}
	}
	return ""
}
