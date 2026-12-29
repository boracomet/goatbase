package meta

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// The type generators are a port of @supabase/postgrest-typegen (MIT, see
// third_party/licenses/postgres-meta.txt).

type relation struct {
	id           float64
	schema, name string
	insert       bool // views only
	update       bool
}

type column struct {
	table                                       float64
	schema, tableName, name, format, typeSchema string
	hasDefault, identity, always, generated     bool
	nullable, updatable                         bool
}

type pgFunc struct {
	id                                float64
	schema, name, argTypes, idTypes   string
	returnType                        string
	returnID, returnRelation, prorows float64
	set                               bool
	args                              []funcArg
}

type funcArg struct {
	mode, name string
	typ        float64
	hasDefault bool
}

type pgType struct {
	id, relation         float64
	schema, name, format string
	enums                []string
	attrs                []attribute
}

type attribute struct {
	name string
	typ  float64
}

type relationship struct {
	name, schema, relation string
	columns                []string
	oneToOne               bool
	refSchema, refRelation string
	refColumns             []string
}

type metadata struct {
	schemas                                         []string
	tables, foreignTables, views, materializedViews []relation
	columns                                         []column
	relationships                                   []relationship
	functions                                       []pgFunc
	types                                           []*pgType
	compare                                         func(a, b string) int
}

func strs(v any) []string {
	l, _ := v.([]any)
	out := make([]string, len(l))
	for i, e := range l {
		out[i] = text(e)
	}
	return out
}

func (q *request) introspect(included, excluded []any) (*metadata, error) {
	filter := args{Schema: schemaFilter(included, excluded, false)}
	all := args{Schema: schemaFilter(included, excluded, true)}
	m := &metadata{}
	var err error
	load := func(name string, a args) []*object {
		if err != nil {
			return nil
		}
		var rows []*object
		rows, err = q.exec(render(name, a))
		return rows
	}
	relations := func(name string, a args) (out []relation) {
		for _, o := range load(name, a) {
			out = append(out, relation{o.num("id"), o.str("schema"), o.str("name"), o.bool("is_insert_enabled"), o.bool("is_update_enabled")})
		}
		return out
	}
	for _, o := range load("schemas", args{Name: filter.Schema}) {
		m.schemas = append(m.schemas, o.str("name"))
	}
	m.tables = relations("typegen_tables", filter)
	m.foreignTables = relations("foreign_tables", all)
	m.views = relations("typegen_views", filter)
	m.materializedViews = relations("materialized_views", all)
	for _, o := range load("typegen_columns", filter) {
		m.columns = append(m.columns, column{
			o.num("table_id"), o.str("schema"), o.str("table"), o.str("name"), o.str("format"), o.str("type_schema"),
			o.get("default_value") != nil, o.bool("is_identity"), o.get("identity_generation") == "ALWAYS",
			o.bool("is_generated"), o.bool("is_nullable"), o.bool("is_updatable"),
		})
	}
	for _, o := range load("table_relationships", filter) {
		m.relationships = append(m.relationships, relationship{
			o.str("foreign_key_name"), o.str("schema"), o.str("relation"), strs(o.get("columns")), o.bool("is_one_to_one"),
			o.str("referenced_schema"), o.str("referenced_relation"), strs(o.get("referenced_columns")),
		})
	}
	m.relationships = append(m.relationships, viewRelationships(m.relationships, load("views_key_dependencies", filter))...)
	for _, o := range load("functions", filter) {
		if t := o.str("return_type"); t == "trigger" || t == "event_trigger" {
			continue
		}
		f := pgFunc{
			o.num("id"), o.str("schema"), o.str("name"), o.str("argument_types"), o.str("identity_argument_types"),
			o.str("return_type"), o.num("return_type_id"), o.num("return_type_relation_id"), o.num("prorows"),
			o.bool("is_set_returning_function"), nil,
		}
		for _, v := range o.list("args") {
			a := v.(*object)
			f.args = append(f.args, funcArg{a.str("mode"), a.str("name"), a.num("type_id"), a.bool("has_default")})
		}
		m.functions = append(m.functions, f)
	}
	for _, o := range load("types", args{AllTypes: true}) {
		t := &pgType{o.num("id"), o.num("type_relation_id"), o.str("schema"), o.str("name"), o.str("format"), strs(o.get("enums")), nil}
		for _, v := range o.list("attributes") {
			a := v.(*object)
			t.attrs = append(t.attrs, attribute{a.str("name"), a.num("type_id")})
		}
		m.types = append(m.types, t)
	}
	if err != nil {
		return nil, err
	}
	m.sort()
	return m, nil
}

// viewRelationships copies each foreign key to the views that show its columns.
func viewRelationships(keys []relationship, deps []*object) (out []relationship) {
	// permutations of the view columns that carry the key's columns
	permute := func(dep *object) [][]string {
		all := [][]string{nil}
		for _, d := range dep.list("column_dependencies") {
			var next [][]string
			for _, head := range all {
				for _, c := range strs(d.(*object).get("view_columns")) {
					next = append(next, append(slices.Clone(head), c))
				}
			}
			all = next
		}
		return all
	}
	for _, r := range keys {
		var from, to []*object
		for _, d := range deps {
			if d.get("constraint_name") != r.name {
				continue
			}
			switch table, schema := d.str("table_name"), d.str("table_schema"); d.str("constraint_type") {
			case "f":
				if schema == r.schema && table == r.relation {
					from = append(from, d)
				}
			case "f_ref":
				if schema == r.refSchema && table == r.refRelation {
					to = append(to, d)
				}
			}
		}
		var views, both []relationship
		for _, d := range from {
			for _, columns := range permute(d) {
				v := r
				v.schema, v.relation, v.columns = d.str("view_schema"), d.str("view_name"), columns
				views = append(views, v)
			}
		}
		out = append(out, views...)
		for _, base := range append([]relationship{r}, views...) {
			for _, d := range to {
				for _, columns := range permute(d) {
					v := base
					v.refSchema, v.refRelation, v.refColumns = d.str("view_schema"), d.str("view_name"), columns
					both = append(both, v)
				}
			}
		}
		out = append(out, both...)
	}
	return out
}

// sort orders everything by name in English collation, so that equal databases
// give equal code.
func (m *metadata) sort() {
	c := collate.New(language.English)
	m.compare = c.CompareString
	comp := m.compare
	list := func(a []string) string {
		out := make([]any, len(a))
		for i, s := range a {
			out[i] = s
		}
		return string(stringify(out))
	}
	slices.SortStableFunc(m.schemas, comp)
	byName := func(a, b relation) int {
		return cmp.Or(comp(a.schema, b.schema), comp(a.name, b.name), cmp.Compare(a.id, b.id))
	}
	for _, r := range [][]relation{m.tables, m.foreignTables, m.views, m.materializedViews} {
		slices.SortStableFunc(r, byName)
	}
	slices.SortStableFunc(m.columns, func(a, b column) int {
		return cmp.Or(comp(a.schema, b.schema), comp(a.tableName, b.tableName), comp(a.name, b.name))
	})
	slices.SortStableFunc(m.relationships, func(a, b relationship) int {
		return cmp.Or(comp(a.name, b.name), comp(a.refRelation, b.refRelation), comp(list(a.refColumns), list(b.refColumns)),
			comp(a.refSchema, b.refSchema), comp(a.schema, b.schema), comp(a.relation, b.relation), comp(list(a.columns), list(b.columns)))
	})
	slices.SortStableFunc(m.functions, func(a, b pgFunc) int {
		return cmp.Or(comp(a.schema, b.schema), comp(a.name, b.name), comp(a.idTypes, b.idTypes), cmp.Compare(a.id, b.id))
	})
	for _, f := range m.functions {
		slices.SortStableFunc(f.args, func(a, b funcArg) int { return comp(a.name, b.name) })
	}
	slices.SortStableFunc(m.types, func(a, b *pgType) int {
		return cmp.Or(comp(a.schema, b.schema), comp(a.name, b.name), cmp.Compare(a.id, b.id))
	})
}

func (m *metadata) columnsOf(table float64) (out []column) {
	for _, c := range m.columns {
		if c.table == table {
			out = append(out, c)
		}
	}
	return out
}

func (m *metadata) typeByID(id float64) *pgType {
	for _, t := range m.types {
		if t.id == id {
			return t
		}
	}
	return nil
}

func (m *metadata) has(schema string) bool { return slices.Contains(m.schemas, schema) }

// generator serves the code one language makes of the database.
func generator(generate func(*request, *metadata) string) func(*request) (any, error) {
	return func(q *request) (any, error) {
		included, excluded := q.split("included_schemas"), q.split("excluded_schemas")
		for _, l := range [][]any{included, excluded} {
			for i := range l {
				l[i] = strings.TrimSpace(l[i].(string))
			}
		}
		if a := q.params.str("access_control"); strings.HasSuffix(q.URL.Path, "swift") || strings.HasSuffix(q.URL.Path, "swift/") {
			if a != "" && !slices.Contains([]string{"internal", "public", "private", "package"}, a) {
				q.status = 400
				return nil, failure(`Query parameter "access_control" is invalid: Option "swift-access-control" of language "swift" expects one of "internal", "public", "private", "package", got ` + quote(a) + ".")
			}
		}
		m, err := q.introspect(included, excluded)
		if err != nil {
			return nil, err
		}
		return plain(generate(q, m)), nil
	}
}

var notAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// pascal turns pokemon_center into PokemonCenter.
func pascal(name string) string {
	out := ""
	for _, w := range notAlnum.Split(name, -1) {
		if w != "" {
			out += strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return out
}
