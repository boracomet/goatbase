package rest

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The catalog queries in sql/ come from PostgREST (MIT, see sql/LICENSE).
var (
	//go:embed sql/tables.sql
	sqlTables string
	//go:embed sql/relationships.sql
	sqlRelationships string
	//go:embed sql/viewdeps.sql
	sqlViewDeps string
	//go:embed sql/computed.sql
	sqlComputed string
	//go:embed sql/functions.sql
	sqlFunctions string
	//go:embed sql/representations.sql
	sqlRepresentations string
	//go:embed sql/handlers.sql
	sqlHandlers string
	//go:embed sql/accessible_functions.sql
	sqlAccessibleFunctions string
	//go:embed sql/accessible_tables.sql
	sqlAccessibleTables string
)

// qi is a qualified identifier; an empty schema means "use the search path".
type qi struct{ schema, name string }

func (q qi) compare(o qi) int {
	return cmp.Or(cmp.Compare(q.schema, o.schema), cmp.Compare(q.name, o.name))
}

type column struct {
	Name        string   `json:"f1"`
	Description *string  `json:"f2"`
	Nullable    bool     `json:"f3"`
	Type        string   `json:"f4"`
	Nominal     string   `json:"f5"`
	MaxLen      *int     `json:"f6"`
	Default     *string  `json:"f7"`
	Enum        []string `json:"f8"`
}

type table struct {
	Schema      string   `json:"table_schema"`
	Name        string   `json:"table_name"`
	Description *string  `json:"table_description"`
	IsView      bool     `json:"is_view"`
	Insertable  bool     `json:"insertable"`
	Updatable   bool     `json:"updatable"`
	Deletable   bool     `json:"deletable"`
	PK          []string `json:"pk_cols"`
	Columns     []column `json:"columns"`
	byName      map[string]*column
}

type cardinality uint8

const (
	o2m cardinality = iota
	m2o
	o2o
	m2m
)

type colPair [2]string

type junction struct {
	table          qi
	cons1, cons2   string
	source, target []colPair
}

type relationship struct {
	computed        bool
	fn              qi // computed only
	table, ftable   qi
	self            bool
	card            cardinality
	cons            string
	cols            []colPair
	parent          bool // the referenced side of a one-to-one
	jun             junction
	isView, fIsView bool
	one             bool // computed only
}

func (r *relationship) toOne() bool {
	if r.computed {
		return r.one
	}
	return r.card == m2o || r.card == o2o
}

type relKey struct {
	table  qi
	schema string
}

type routineParam struct {
	Name     string `json:"f1"`
	Type     string `json:"f2"`
	TypeMax  string `json:"f3"`
	Required bool   `json:"f4"`
	Variadic bool   `json:"f5"`
}

type setting struct {
	Name  string `json:"f1"`
	Value string `json:"f2"`
}

type routine struct {
	Schema      string         `json:"proc_schema"`
	Name        string         `json:"proc_name"`
	Description *string        `json:"proc_description"`
	Params      []routineParam `json:"args"`
	RetSchema   string         `json:"schema"`
	RetName     string         `json:"name"`
	SetOf       bool           `json:"rettype_is_setof"`
	Composite   bool           `json:"rettype_is_composite"`
	Volatility  string         `json:"provolatile"`
	HasVariadic bool           `json:"hasvariadic"`
	Isolation   *string        `json:"transaction_isolation_level"`
	Settings    []setting      `json:"kvs"`
}

func (r *routine) scalar() bool      { return !r.SetOf && !r.Composite }
func (r *routine) setOfScalar() bool { return r.SetOf && !r.Composite }
func (r *routine) void() bool {
	return r.scalar() && r.RetSchema == "pg_catalog" && r.RetName == "void"
}

type handlerKind uint8

const (
	aggNone handlerKind = iota
	aggJSON
	aggJSONStrip
	aggSingle
	aggSingleStrip
	aggCSV
	aggGeoJSON
	aggCustom
)

type mediaHandler struct {
	kind   handlerKind
	fn     qi
	target *qi // nil for anyelement
	media  mediaType
}

type handlerKey struct {
	any   bool
	rel   qi
	media string
}

type schemaCache struct {
	tables   map[qi]*table
	rels     map[relKey][]*relationship
	routines map[qi][]*routine
	reps     map[[2]string]string // (source, target) type => cast function
	handlers map[handlerKey]mediaHandler
	zones    map[string]struct{}
}

func jsonRows(sql string) string {
	return "SELECT coalesce(json_agg(q), '[]')::text FROM (" + sql + ") q"
}

// load reads the catalog in one read only transaction.
func loadCache(ctx context.Context, tx pgx.Tx, o *options) (*schemaCache, error) {
	// An empty search path makes regtype::text print qualified names.
	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO ''"); err != nil {
		return nil, err
	}
	schemas, extra := make([]string, len(o.schemas)), make([]string, len(o.extraSearchPath))
	for i, s := range o.schemas {
		schemas[i] = ident(s)
	}
	for i, s := range o.extraSearchPath {
		extra[i] = ident(s)
	}
	query := func(name, sql string, dst any, args ...any) error {
		var b string
		if err := tx.QueryRow(ctx, jsonRows(sql), args...).Scan(&b); err != nil {
			return fmt.Errorf("schema cache, %s: %w", name, err)
		}
		return json.Unmarshal([]byte(b), dst)
	}
	var (
		tables []*table
		deps   []*viewDep
		fks    []struct {
			TS   string                    `json:"table_schema"`
			T    string                    `json:"table_name"`
			FS   string                    `json:"foreign_table_schema"`
			F    string                    `json:"foreign_table_name"`
			Self bool                      `json:"is_self"`
			Cons string                    `json:"constraint_name"`
			CF   []struct{ F1, F2 string } `json:"cols_and_fcols"`
			One  bool                      `json:"one_to_one"`
		}
		funcs []*routine
		crels []struct {
			Schema string `json:"schema"`
			Name   string `json:"name"`
			TS     string `json:"rel_table_schema"`
			T      string `json:"rel_table_name"`
			FS     string `json:"rel_ftable_schema"`
			F      string `json:"rel_ftable_name"`
			One    bool   `json:"single_row"`
			Self   bool   `json:"is_self"`
		}
		reps []struct {
			S string `json:"s"`
			T string `json:"t"`
			F string `json:"f"`
		}
		handlers []struct {
			HS       string `json:"handler_schema"`
			H        string `json:"handler_name"`
			TS       string `json:"target_schema"`
			T        string `json:"target_name"`
			Media    string `json:"media_type"`
			Resolved string `json:"resolved_media_type"`
		}
		zones []struct{ Name string }
	)
	for _, q := range []struct {
		name, sql string
		dst       any
		args      []any
	}{
		{"tables", sqlTables, &tables, []any{schemas}},
		{"view dependencies", sqlViewDeps, &deps, []any{schemas, extra}},
		{"relationships", sqlRelationships, &fks, nil},
		{"functions", sqlFunctions, &funcs, []any{schemas, o.hoisted}},
		{"computed relationships", sqlComputed, &crels, nil},
		{"representations", "SELECT * FROM (" + sqlRepresentations + ") AS _(s, t, f)", &reps, nil},
		{"media handlers", sqlHandlers, &handlers, []any{schemas}},
		{"time zones", "SELECT name FROM pg_catalog.pg_timezone_names", &zones, nil},
	} {
		if err := query(q.name, q.sql, q.dst, q.args...); err != nil {
			return nil, err
		}
	}

	c := &schemaCache{tables: map[qi]*table{}, routines: map[qi][]*routine{}, reps: map[[2]string]string{}, zones: map[string]struct{}{}}
	for _, t := range tables {
		c.tables[qi{t.Schema, t.Name}] = t
	}
	c.addViewKeys(deps)
	rels := make([]*relationship, 0, len(fks))
	for _, f := range fks {
		r := &relationship{table: qi{f.TS, f.T}, ftable: qi{f.FS, f.F}, self: f.Self, card: m2o, cons: f.Cons}
		if f.One {
			r.card = o2o
		}
		for _, p := range f.CF {
			r.cols = append(r.cols, colPair{p.F1, p.F2})
		}
		rels = append(rels, r)
	}
	rels = addViewRels(deps, rels)
	rels = c.addManyToMany(rels)
	rels = addInverse(rels)

	byTables := map[[2]qi][]*relationship{}
	for _, r := range rels {
		k := [2]qi{r.table, r.ftable}
		byTables[k] = append(byTables[k], r)
	}
	// A computed relationship named like the target replaces the detected ones.
	for _, r := range crels {
		cr := &relationship{computed: true, fn: qi{r.Schema, r.Name}, table: qi{r.TS, r.T}, ftable: qi{r.FS, r.F}, one: r.One, self: r.Self}
		byTables[[2]qi{cr.table, cr.fn}] = []*relationship{cr}
	}
	c.rels = map[relKey][]*relationship{}
	exposed := func(s string) bool { return slices.Contains(o.schemas, s) }
	for k, rs := range byTables {
		if !exposed(k[0].schema) {
			continue
		}
		key := relKey{k[0], k[1].schema}
		if _, ok := c.rels[key]; !ok {
			c.rels[key] = nil
		}
		for _, r := range rs {
			if exposed(r.ftable.schema) && (r.computed || r.card != m2m || exposed(r.jun.table.schema)) {
				c.rels[key] = append(c.rels[key], r)
			}
		}
	}
	for _, rs := range c.rels {
		slices.SortFunc(rs, compareRels)
	}
	for k := range c.tables {
		if !exposed(k.schema) {
			delete(c.tables, k)
		}
	}
	for _, t := range c.tables {
		t.byName = make(map[string]*column, len(t.Columns))
		for i := range t.Columns {
			t.byName[t.Columns[i].Name] = &t.Columns[i]
		}
	}
	for _, f := range funcs {
		k := qi{f.Schema, f.Name}
		c.routines[k] = append(c.routines[k], f)
	}
	for _, fs := range c.routines {
		slices.SortFunc(fs, compareRoutines)
	}
	for _, r := range reps {
		c.reps[[2]string{r.S, r.T}] = r.F
	}
	c.handlers = map[handlerKey]mediaHandler{
		{any: true, media: mtAny.name}:     {kind: aggJSON, media: mtJSON},
		{any: true, media: mtJSON.name}:    {kind: aggJSON, media: mtJSON},
		{any: true, media: mtCSV.name}:     {kind: aggCSV, media: mtCSV},
		{any: true, media: mtGeoJSON.name}: {kind: aggGeoJSON, media: mtGeoJSON},
	}
	for _, h := range handlers {
		m := mediaHandler{kind: aggCustom, fn: qi{h.HS, h.H}, media: parseMedia(h.Resolved)}
		k := handlerKey{media: parseMedia(h.Media).name}
		if h.TS == "pg_catalog" && h.T == "anyelement" {
			k.any = true
		} else {
			k.rel = qi{h.TS, h.T}
			m.target = &k.rel
		}
		c.handlers[k] = m
	}
	for _, z := range zones {
		c.zones[z.Name] = struct{}{}
	}
	return c, nil
}

// viewDep tells which view columns carry a key of an underlying table. A
// table column can appear in a view more than once.
type viewDep struct {
	TS      string `json:"table_schema"`
	T       string `json:"table_name"`
	VS      string `json:"view_schema"`
	V       string `json:"view_name"`
	Cons    string `json:"constraint_name"`
	Type    string `json:"constraint_type"` // p, f or f_ref
	Columns []struct {
		F1 string
		F2 []string
	} `json:"column_dependencies"`
}

// columnSets lists every way to pick one view column per key column.
func (d *viewDep) columnSets() [][]string {
	out := [][]string{nil}
	for _, c := range d.Columns {
		var next [][]string
		for _, set := range out {
			for _, v := range c.F2 {
				next = append(next, append(slices.Clone(set), v))
			}
		}
		out = next
	}
	return out
}

func (c *schemaCache) addViewKeys(deps []*viewDep) {
	seen := map[qi]bool{}
	for _, d := range deps {
		k := qi{d.VS, d.V}
		t := c.tables[k]
		if d.Type != "p" || t == nil || !t.IsView {
			continue
		}
		if !seen[k] {
			seen[k], t.PK = true, nil
		}
		for _, col := range d.Columns {
			if len(col.F2) > 0 {
				t.PK = append(t.PK, col.F2[0])
			}
		}
	}
}

func addViewRels(deps []*viewDep, rels []*relationship) []*relationship {
	type key struct {
		table      qi
		cons, kind string
	}
	idx := map[key][]*viewDep{}
	for _, d := range deps {
		k := key{qi{d.TS, d.T}, d.Cons, d.Type}
		idx[k] = append(idx[k], d)
	}
	out := rels
	for _, r := range rels {
		zip := func(a, b []string) []colPair {
			ps := make([]colPair, len(r.cols))
			for i := range ps {
				ps[i] = r.cols[i]
				if a != nil {
					ps[i][0] = a[i]
				}
				if b != nil {
					ps[i][1] = b[i]
				}
			}
			return ps
		}
		from, to := idx[key{r.table, r.cons, "f"}], idx[key{r.ftable, r.cons, "f_ref"}]
		for _, a := range from {
			for _, ac := range a.columnSets() {
				v := qi{a.VS, a.V}
				out = append(out, &relationship{table: v, ftable: r.ftable, card: r.card, cons: r.cons, cols: zip(ac, nil), isView: true})
				for _, b := range to {
					for _, bc := range b.columnSets() {
						w := qi{b.VS, b.V}
						out = append(out, &relationship{table: v, ftable: w, self: v == w, card: r.card, cons: r.cons, cols: zip(ac, bc), isView: true, fIsView: true})
					}
				}
			}
		}
		for _, b := range to {
			for _, bc := range b.columnSets() {
				out = append(out, &relationship{table: r.table, ftable: qi{b.VS, b.V}, card: r.card, cons: r.cons, cols: zip(nil, bc), fIsView: true})
			}
		}
	}
	return out
}

func swapped(in []colPair) []colPair {
	out := make([]colPair, len(in))
	for i, p := range in {
		out[i] = colPair{p[1], p[0]}
	}
	return out
}

func addInverse(rels []*relationship) []*relationship {
	out := rels
	for _, r := range rels {
		inv := &relationship{table: r.ftable, ftable: r.table, self: r.self, cons: r.cons, cols: swapped(r.cols), isView: r.fIsView, fIsView: r.isView}
		switch r.card {
		case m2o:
			inv.card = o2m
		case o2o:
			inv.card, inv.parent = o2o, !r.parent
		default:
			continue
		}
		out = append(out, inv)
	}
	return out
}

// addManyToMany finds junctions: tables whose primary key contains two
// foreign keys.
func (c *schemaCache) addManyToMany(rels []*relationship) []*relationship {
	idx := map[qi][]*relationship{}
	for _, r := range rels {
		idx[r.table] = append(idx[r.table], r)
	}
	out := rels
	for _, a := range rels {
		t := c.tables[a.table]
		if a.card != m2o || t == nil {
			continue
		}
		inPK := func(r *relationship) bool {
			for _, p := range r.cols {
				if !slices.Contains(t.PK, p[0]) {
					return false
				}
			}
			return true
		}
		if !inPK(a) {
			continue
		}
		for _, b := range idx[a.table] {
			if b.card == m2o && a.cons != b.cons && inPK(b) {
				out = append(out, &relationship{table: a.ftable, ftable: b.ftable, self: a.ftable == b.ftable, card: m2m,
					jun: junction{a.table, a.cons, b.cons, swapped(a.cols), swapped(b.cols)}, isView: a.fIsView, fIsView: b.fIsView})
			}
		}
	}
	return out
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

func comparePairs(a, b []colPair) int {
	return slices.CompareFunc(a, b, func(x, y colPair) int { return cmp.Or(strings.Compare(x[0], y[0]), strings.Compare(x[1], y[1])) })
}

func compareRels(a, b *relationship) int {
	if a.computed != b.computed {
		return compareBool(a.computed, b.computed)
	}
	return cmp.Or(a.fn.compare(b.fn), a.table.compare(b.table), a.ftable.compare(b.ftable), compareBool(a.self, b.self),
		cmp.Compare(a.card, b.card), strings.Compare(a.cons, b.cons), comparePairs(a.cols, b.cols), compareBool(a.parent, b.parent),
		a.jun.table.compare(b.jun.table), strings.Compare(a.jun.cons1, b.jun.cons1), strings.Compare(a.jun.cons2, b.jun.cons2),
		comparePairs(a.jun.source, b.jun.source), comparePairs(a.jun.target, b.jun.target),
		compareBool(a.isView, b.isView), compareBool(a.fIsView, b.fIsView))
}

func compareRoutines(a, b *routine) int {
	desc := func(r *routine) string {
		if r.Description == nil {
			return ""
		}
		return "1" + *r.Description
	}
	return cmp.Or(cmp.Compare(len(a.Params), len(b.Params)), strings.Compare(desc(a), desc(b)),
		slices.CompareFunc(a.Params, b.Params, func(x, y routineParam) int {
			return cmp.Or(strings.Compare(x.Name, y.Name), strings.Compare(x.Type, y.Type), strings.Compare(x.TypeMax, y.TypeMax),
				compareBool(x.Required, y.Required), compareBool(x.Variadic, y.Variadic))
		}))
}
