package rest

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

const sourceCTE = "pgrst_source"

func itoa(n int) string { return strconv.Itoa(n) }

func cutNull(s string) string {
	s, _, _ = strings.Cut(s, "\x00")
	return s
}

func ident(s string) string { return `"` + strings.ReplaceAll(cutNull(s), `"`, `""`) + `"` }

// literal is only for names that come from the catalog.
func literal(s string) string {
	s = strings.ReplaceAll(cutNull(s), "'", "''")
	if strings.Contains(s, `\`) {
		return "E'" + strings.ReplaceAll(s, `\`, `\\`) + "'"
	}
	return "'" + s + "'"
}

func (q qi) sql() string {
	if q.schema == "" {
		return ident(q.name)
	}
	return ident(q.schema) + "." + ident(q.name)
}

func (q qi) col(c string) string {
	if c == "*" {
		return q.sql() + ".*"
	}
	return q.sql() + "." + ident(c)
}

// statement collects SQL text and its parameters. User input only ever gets
// in through arg, ident or a whitelist.
type statement struct {
	b    strings.Builder
	vals [][]byte
	oids []uint32
	bins []int16
}

func (s *statement) w(parts ...string) *statement {
	for _, p := range parts {
		s.b.WriteString(p)
	}
	return s
}

func (s *statement) bind(oid uint32, format int16, v []byte) *statement {
	s.vals, s.oids, s.bins = append(s.vals, v), append(s.oids, oid), append(s.bins, format)
	return s.w("$", itoa(len(s.vals)))
}

// arg binds a value whose type PostgreSQL infers.
func (s *statement) arg(v string) *statement { return s.bind(0, 0, []byte(v)) }

func each[T any](s *statement, sep string, xs []T, f func(T)) *statement {
	for i, x := range xs {
		if i > 0 {
			s.w(sep)
		}
		f(x)
	}
	return s
}

func arrayLiteral(vals []string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, v := range vals {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(cutNull(v)) + `"`)
	}
	b.WriteByte('}')
	return b.String()
}

func (s *statement) field(t qi, f cField) {
	if f.tsv {
		s.w("to_tsvector(")
		s.ftsLang(f.tsLang)
		defer s.w(")")
	}
	switch {
	case f.fullRow:
		s.w(ident(t.name))
	case len(f.path) == 0:
		s.w(t.col(f.name))
	default:
		if f.toJSON {
			s.w("to_jsonb(", t.col(f.name), ")")
		} else {
			s.w(t.col(f.name))
		}
		for _, o := range f.path {
			if o.text {
				s.w("->>")
			} else {
				s.w("->")
			}
			s.arg(o.val)
			if o.idx {
				s.w("::int")
			}
		}
	}
}

func (s *statement) ftsLang(l *string) {
	if l != nil {
		s.arg(*l).w(", ")
	}
}

// aggregate wraps what inner writes in AGG(...) and a cast.
func (s *statement) aggregate(agg string, cast *string, inner func()) {
	if agg == "" {
		inner()
		return
	}
	s.cast(cast, func() { s.w(agg, "("); inner(); s.w(")") })
}

// cast relies on the parser: a cast is letters, digits, spaces, _ and $.
func (s *statement) cast(c *string, inner func()) {
	if c == nil {
		inner()
		return
	}
	s.w("CAST( ")
	inner()
	s.w(" AS ", *c, " )")
}

func (s *statement) as(a *string) {
	if a != nil {
		s.w(" AS ", ident(*a))
	}
}

func (s *statement) selectItem(t qi, c cSelect) {
	s.aggregate(c.agg, c.aggC, func() {
		s.cast(c.cast, func() {
			if c.f.transform != "" {
				s.w(c.f.transform, "(")
				s.field(t, c.f)
				s.w(")")
			} else {
				s.field(t, c.f)
			}
		})
	})
	s.as(c.alias)
}

func (s *statement) order(t qi, os []cOrder) {
	if len(os) == 0 {
		return
	}
	s.w("ORDER BY ")
	each(s, ", ", os, func(o cOrder) {
		if o.rel != "" {
			f := cField{field: o.field.field, toJSON: true}
			s.field(qi{"", o.rel}, f)
		} else {
			s.field(t, o.field)
		}
		s.w(" ", o.dir, " ", o.nulls)
	})
}

func (s *statement) literalFor(v string, f cField) {
	if f.transform != "" {
		s.w(f.transform, "(").arg(v).w(")")
	} else {
		s.arg(v)
	}
}

func (s *statement) filter(t qi, f cField, o opExpr) {
	if o.not {
		s.w("NOT ")
	}
	s.field(t, f)
	switch o.kind {
	case opSimple:
		s.w(" ", o.sql, " ")
		s.literalFor(o.val, f)
	case opQuant:
		s.w(" ", o.sql, " ", o.quant)
		if o.quant != "" {
			s.w("(")
		}
		if o.sql == "like" || o.sql == "ilike" {
			s.arg(strings.ReplaceAll(o.val, "*", "%"))
		} else {
			s.literalFor(o.val, f)
		}
		if o.quant != "" {
			s.w(")")
		}
	case opIs:
		s.w(" IS ", o.sql)
	case opDistinct:
		s.w(" IS DISTINCT FROM ").arg(o.val)
	case opIn:
		if len(o.list) == 1 && o.list[0] == "" { // in.() and in.("")
			s.w(" = ANY('{}')")
			return
		}
		s.w(" = ANY (")
		if f.transform != "" {
			s.w("(SELECT ", f.transform, "(unnest(").arg(arrayLiteral(o.list)).w("::text[])))")
		} else {
			s.arg(arrayLiteral(o.list))
		}
		s.w(")")
	case opFts:
		s.w(" @@ ", o.sql, "(")
		s.ftsLang(o.lang)
		s.arg(o.val).w(")")
	}
}

// logic writes a condition. nullEmbed writes the check of a missing embed.
func (s *statement) logic(t qi, l cLogic, nullEmbed func(cLogic)) {
	switch {
	case l.nullEmbed != "":
		nullEmbed(l)
	case l.leaf:
		s.filter(t, l.field, l.op)
	default:
		if l.not {
			s.w("NOT")
		}
		s.w(" (")
		each(s, l.sep, l.kids, func(k cLogic) { s.logic(t, k, nullEmbed) })
		s.w(")")
	}
}

func (s *statement) embedIsNull(l cLogic) {
	s.w(ident(l.nullEmbed), " IS ")
	if !l.not {
		s.w("NOT ")
	}
	s.w("DISTINCT FROM NULL")
}

func (p *readPlan) ref() qi {
	switch {
	case p.fromAlias != "":
		return qi{"", p.fromAlias}
	case p.rel != nil && p.rel.computed:
		return qi{"", p.rel.fn.name}
	}
	return p.from
}

func (s *statement) from(p *readPlan) {
	s.w(" FROM ")
	if p.rel != nil && p.rel.computed {
		s.w(p.rel.fn.sql(), "(", ident(p.relTable.name), "::", p.rel.table.sql(), ")")
	} else {
		s.w(p.from.sql())
	}
	if p.fromAlias != "" {
		s.w(" AS ", ident(p.fromAlias))
	}
	if p.rel != nil && !p.rel.computed && p.rel.card == m2m {
		s.w(", ", p.rel.jun.table.sql())
	}
}

func (s *statement) read(p *readPlan) {
	t := p.ref()
	s.w("SELECT ")
	n := 0
	sep := func() {
		if n++; n > 1 {
			s.w(", ")
		}
	}
	sel := p.sel
	if len(sel) == 0 && len(p.kids) == 0 {
		sel = []cSelect{{f: cField{field: field{name: "*"}}}}
	}
	for _, c := range sel {
		sep()
		s.selectItem(t, c)
	}
	for _, x := range p.extra {
		sep()
		q := t
		if x.rel != "" {
			q, x.sel.f.toJSON = qi{"", x.rel}, true
		}
		s.selectItem(q, x.sel)
	}
	for _, r := range p.relSel {
		a := qi{"", r.node.aggAlias}
		switch {
		case r.spread:
			for _, c := range r.sels {
				sep()
				s.aggregate(c.agg, c.aggC, func() { s.w(a.col(c.name)) })
				s.as(c.alias)
			}
		case r.empty:
		case r.array:
			sep()
			s.w("COALESCE( ", a.col(a.name), ", '[]') AS ", ident(r.name))
		default:
			sep()
			s.w("row_to_json(", a.sql(), ".*)::jsonb AS ", ident(r.name))
		}
	}
	s.from(p)
	for _, r := range p.relSel {
		s.join(r)
	}
	s.where(p, t)
	s.group(p, t)
	s.w(" ")
	s.order(t, p.order)
	if p.rows != allRows {
		s.w(" LIMIT ")
		if l, ok := p.rows.limit(); ok {
			s.arg(strconv.FormatInt(l, 10))
		} else {
			s.w("ALL")
		}
		s.w(" OFFSET ").arg(strconv.FormatInt(p.rows.lo, 10))
	}
}

func (s *statement) where(p *readPlan, t qi) {
	if len(p.where)+len(p.conds) == 0 {
		return
	}
	s.w(" WHERE ")
	each(s, " AND ", p.where, func(l cLogic) { s.logic(t, l, s.embedIsNull) })
	if len(p.where) > 0 && len(p.conds) > 0 {
		s.w(" AND ")
	}
	s.joinConds(p.conds)
}

func (s *statement) joinConds(cs []joinCond) {
	each(s, " AND ", cs, func(c joinCond) { s.w(c.t1.col(c.c1), " = ", c.t2.col(c.c2)) })
}

func (s *statement) group(p *readPlan, t qi) {
	agg := false
	for _, c := range p.sel {
		agg = agg || c.agg != ""
	}
	for _, r := range p.relSel {
		for _, c := range r.sels {
			agg = agg || c.agg != ""
		}
	}
	if !agg {
		return
	}
	sep := " GROUP BY "
	term := func(f func()) { s.w(sep); f(); sep = ", " }
	for _, c := range p.sel {
		switch {
		case c.agg != "":
		case c.alias != nil:
			term(func() { s.w(ident(*c.alias)) })
		default:
			term(func() { s.field(t, c.f) })
		}
	}
	for _, r := range p.relSel {
		if !r.spread {
			term(func() { s.w(ident(r.name)) })
			continue
		}
		for _, c := range r.sels {
			if c.agg == "" {
				n := c.name
				if c.alias != nil {
					n = *c.alias
				}
				term(func() { s.w(ident(r.node.aggAlias), ".", ident(n)) })
			}
		}
	}
}

func (s *statement) join(r relSel) {
	p, a := r.node, qi{"", r.node.aggAlias}
	inner := p.join == "inner"
	if inner {
		s.w(" INNER")
	} else {
		s.w(" LEFT")
	}
	s.w(" JOIN LATERAL ( ")
	on := "TRUE"
	if r.array || p.many {
		s.w("SELECT json_agg(", a.sql(), ")::jsonb AS ", a.sql())
		if p.many {
			for _, c := range r.sels {
				s.w(", COALESCE(json_agg(", a.col(c.name), " ")
				s.order(a, p.sprOrder)
				s.w("),'[]')::jsonb AS ", ident(c.name))
			}
		}
		s.w(" FROM (")
		s.read(p)
		s.w(" ) AS ", a.sql())
		if inner {
			on = a.sql() + " IS NOT NULL"
		}
	} else {
		s.read(p)
	}
	s.w(" ) AS ", a.sql(), " ON ", on)
}

// count writes a query with one row per matching root row. Inner joins
// become EXISTS so that they do not multiply rows.
func (s *statement) count(p *readPlan) {
	t := p.ref()
	s.w("SELECT 1")
	s.from(p)
	sep := " WHERE "
	next := func() { s.w(sep); sep = " AND " }
	exists := func(k *readPlan) { s.w("EXISTS ("); s.count(k); s.w(")") }
	for _, l := range p.where {
		next()
		s.logic(t, l, func(l cLogic) {
			if !l.not {
				s.w("NOT ")
			}
			for _, k := range p.kids {
				if k.aggAlias == l.nullEmbed {
					exists(k)
				}
			}
		})
	}
	if len(p.conds) > 0 {
		next()
		s.joinConds(p.conds)
	}
	for _, k := range p.kids {
		if k.join == "inner" {
			next()
			exists(k)
		}
	}
}

func looksLikeObject(body []byte) bool {
	t := strings.TrimLeft(string(body[:min(len(body), 4096)]), " \t\n\r")
	return strings.HasPrefix(t, "{")
}

// fromBody unpacks the JSON body into a record set named pgrst_body.
func (s *statement) fromBody(body []byte, cols []cField, one, defaults bool) {
	obj := looksLikeObject(body)
	oid, fn, src := uint32(pgtype.JSONOID), "json", "pgrst_payload.json_data"
	if defaults {
		oid, fn, src = pgtype.JSONBOID, "jsonb", "pgrst_json_defs.val"
	}
	s.w("FROM (SELECT ").bind(oid, 0, body).w(" AS json_data) pgrst_payload, ")
	if defaults {
		var defs []string
		for _, c := range cols {
			if c.def != nil {
				defs = append(defs, literal(c.name)+", "+*c.def)
			}
		}
		build := "jsonb_build_object(" + strings.Join(defs, ",") + ")"
		if obj {
			s.w("LATERAL (SELECT ", build, " || pgrst_payload.json_data AS val) pgrst_json_defs, ")
		} else {
			s.w("LATERAL (SELECT jsonb_agg(", build, " || elem) AS val from jsonb_array_elements(pgrst_payload.json_data) elem) pgrst_json_defs, ")
		}
	}
	s.w("LATERAL (SELECT ")
	each(s, ", ", cols, func(c cField) {
		if c.transform != "" {
			s.w(c.transform, "(", ident(c.name), ") AS ")
		}
		s.w(ident(c.name))
	})
	s.w(" FROM ")
	switch {
	case len(cols) > 0:
		if obj {
			s.w(fn, "_to_record(")
		} else {
			s.w(fn, "_to_recordset(")
		}
		s.w(src, ") AS _(")
		each(s, ", ", cols, func(c cField) { s.w(ident(c.name), " ", c.irType) })
		s.w(") ")
		if one {
			s.w("LIMIT 1")
		}
	case obj:
		s.w("(values(1)) _ ")
	default:
		s.w(fn, "_array_elements(", src, ") _ ")
	}
	s.w(") pgrst_body ")
}

const (
	guc         = "nullif(current_setting('pgrst.inserted', true), '')"
	insertedRow = "set_config('pgrst.inserted', (coalesce(" + guc + "::int, 0) + 1)::text, true) <> '0'"
	updatedRow  = "set_config('pgrst.inserted', (coalesce(" + guc + "::int, 0) - 1)::text, true) <> '-1'"
)

func (s *statement) returning(m *mutation) {
	if len(m.returning) == 0 {
		s.w(" RETURNING 1")
		return
	}
	s.w(" RETURNING ")
	each(s, ", ", m.returning, func(c string) { s.w(m.table.col(c)) })
}

func (s *statement) mutate(m *mutation, body []byte) {
	names := func(f func(string)) { each(s, ", ", m.cols, func(c cField) { f(c.name) }) }
	where := func() {
		if len(m.where) > 0 {
			s.w(" WHERE ")
			each(s, " AND ", m.where, func(l cLogic) { s.logic(m.table, l, s.embedIsNull) })
		}
	}
	switch m.act {
	case actDelete:
		s.w("DELETE FROM ", m.table.sql())
		where()
	case actUpdate:
		if len(m.cols) == 0 {
			// Nothing to set: an empty result that still has the columns.
			s.w("SELECT ")
			if len(m.returning) == 0 {
				s.w("NULL")
			}
			each(s, ", ", m.returning, func(c string) { s.w(qi{"", m.table.name}.col(c)) })
			s.w(" FROM ", m.table.sql(), " WHERE false")
			return
		}
		s.w("UPDATE ", m.table.sql(), " SET ")
		names(func(c string) { s.w(ident(c), " = ", qi{"", "pgrst_body"}.col(c)) })
		s.w(" ")
		s.fromBody(body, m.cols, false, m.defaults)
		where()
	default:
		s.w("INSERT INTO ", m.table.sql())
		if len(m.cols) > 0 {
			s.w("(")
			names(func(c string) { s.w(ident(c)) })
			s.w(")")
		}
		s.w(" SELECT ")
		names(func(c string) { s.w(qi{"", "pgrst_body"}.col(c)) })
		s.w(" ")
		s.fromBody(body, m.cols, false, m.defaults)
		if m.merge {
			s.w("WHERE ", insertedRow)
			for _, l := range m.where {
				s.w(" AND ")
				s.logic(qi{"", "pgrst_body"}, l, s.embedIsNull)
			}
		}
		if (m.merge || m.ignore) && len(m.conflict) > 0 {
			s.w(" ON CONFLICT(")
			each(s, ", ", m.conflict, func(c string) { s.w(ident(c)) })
			if s.w(") DO "); m.ignore || len(m.cols) == 0 {
				s.w("NOTHING")
			} else {
				s.w("UPDATE SET ")
				names(func(c string) { s.w(ident(c), " = EXCLUDED.", ident(c)) })
				s.w(" WHERE ", updatedRow)
			}
		}
	}
	s.returning(m)
}

// callArgs are the arguments of a function: either a raw body or, for GET and
// forms, name/value pairs.
type callArgs struct {
	raw    []byte
	direct bool
	params []param
}

func (s *statement) call(r *routine, args callArgs, keys []string, read *readPlan) {
	name := qi{r.Schema, r.Name}
	bare := !r.Composite
	s.w("SELECT ")
	if bare {
		s.w("pgrst_call.pgrst_scalar")
	} else {
		cols := read.neededColumns(nil)
		if len(cols) == 0 {
			s.w("*")
		} else if cols[0] != "*" {
			cols = sortedSet(append(cols, read.filterColumns()...))
		}
		each(s, ", ", cols, func(c string) { s.w(qi{"", "pgrst_call"}.col(c)) })
	}
	call := func(writeArgs func()) {
		if bare {
			s.w("(SELECT ")
		}
		s.w(name.sql(), "(")
		writeArgs()
		if s.w(")"); bare {
			s.w(" pgrst_scalar)")
		}
		s.w(" pgrst_call")
	}
	if len(r.Params) == 1 && r.Params[0].Name == "" {
		body := args.raw
		if args.direct {
			m := map[string]string{}
			for _, p := range args.params {
				m[p.name] = p.val
			}
			body, _ = json.Marshal(m)
		}
		s.w(" FROM ")
		call(func() {
			if r.Params[0].Type == "bytea" {
				s.bind(pgtype.ByteaOID, 1, body)
			} else {
				s.bind(0, 0, body).w("::", r.Params[0].Type)
			}
		})
		return
	}
	var ps []routineParam
	for _, p := range r.Params {
		for _, k := range keys {
			if k == p.Name {
				ps = append(ps, p)
				break
			}
		}
	}
	variadic := func(p routineParam) {
		if p.Variadic {
			s.w("VARIADIC ")
		}
	}
	switch {
	case len(ps) == 0:
		s.w(" FROM ")
		call(func() {})
	case args.direct:
		s.w(" FROM ")
		call(func() {
			each(s, ", ", ps, func(p routineParam) {
				var vals []string
				for _, a := range args.params {
					if a.name == p.Name {
						vals = append(vals, a.val)
					}
				}
				variadic(p)
				s.w(ident(p.Name), " := ")
				if p.Variadic {
					s.bind(pgtype.TextArrayOID, 0, []byte(arrayLiteral(vals)))
				} else {
					s.arg(vals[len(vals)-1])
				}
				s.w("::", p.TypeMax)
			})
		})
	default:
		cols := make([]cField, len(ps))
		for i, p := range ps {
			cols[i] = cField{field: field{name: p.Name}, irType: p.TypeMax}
		}
		s.w(" ")
		s.fromBody(args.raw, cols, true, false)
		s.w(", LATERAL ")
		call(func() {
			each(s, ", ", ps, func(p routineParam) {
				variadic(p)
				s.w(ident(p.Name), " := pgrst_body.", ident(p.Name))
			})
		})
	}
}

const csvBody = `(SELECT coalesce(string_agg(a.k, ','), '')  FROM (    SELECT json_object_keys(r)::text as k` +
	`    FROM (       SELECT row_to_json(hh) as r from ` + sourceCTE + ` as hh limit 1    ) s  ) a) || '` + "\n" + `' || ` +
	`coalesce(string_agg(substring(_postgrest_t::text, 2, length(_postgrest_t::text) - 2), '` + "\n" + `'), '')`

func (h mediaHandler) sql(r *routine) string {
	scalar, setOfScalar, single := false, false, false
	if r != nil {
		scalar, setOfScalar, single = r.scalar(), r.setOfScalar(), !r.SetOf
	}
	strip := func(on bool, x string) string {
		if on {
			return "json_strip_nulls(" + x + ")"
		}
		return x
	}
	row := "json_agg(_postgrest_t)"
	if scalar || setOfScalar {
		row = "json_agg(_postgrest_t.pgrst_scalar)"
	}
	switch h.kind {
	case aggNone:
		return "''::text"
	case aggJSON, aggJSONStrip:
		if single {
			return "coalesce(" + strip(h.kind == aggJSONStrip, row+"->0") + ", 'null')"
		}
		return "coalesce(" + strip(h.kind == aggJSONStrip, row) + ", '[]')"
	case aggSingle, aggSingleStrip:
		if !scalar {
			row = "json_agg(_postgrest_t)"
		}
		return "coalesce(" + strip(h.kind == aggSingleStrip, row+"->0") + ", 'null')"
	case aggCSV:
		return csvBody
	case aggGeoJSON:
		return "json_build_object('type', 'FeatureCollection', 'features', coalesce(json_agg(ST_AsGeoJSON(_postgrest_t)::json), '[]'))"
	}
	switch {
	case scalar:
		return h.fn.sql() + "(_postgrest_t.pgrst_scalar)"
	case h.target != nil:
		return h.fn.sql() + "(_postgrest_t::" + h.target.sql() + ")"
	}
	return h.fn.sql() + "(_postgrest_t)"
}

func (s *statement) explain(m mediaType) {
	if m.plan == nil {
		return
	}
	format := "TEXT"
	if m.plan.json {
		format = "JSON"
	}
	s.w("EXPLAIN (FORMAT ", format)
	for _, o := range m.plan.opts {
		s.w(", ", strings.ToUpper(o))
	}
	s.w(") ")
}

// result writes the outer select. Its columns are total, page, location (only
// of mutations), body, headers, status and inserted.
func (s *statement) result(total, page, location string, h mediaHandler, r *routine, inserted string) *statement {
	if location != "" {
		location += ", "
	}
	return s.w("SELECT ", total, ", ", page, ", ", location, h.sql(r),
		", nullif(current_setting('response.headers', true), ''), nullif(current_setting('response.status', true), ''), ", inserted, " FROM (")
}

const noLocation = "array[]::text[]"

func location(pk []string) string {
	keys := make([]string, len(pk))
	for i, k := range pk {
		keys[i] = literal(k)
	}
	if len(keys) == 0 {
		return noLocation
	}
	return "CASE WHEN pg_catalog.count(_postgrest_t) = 1 THEN coalesce((WITH data AS (SELECT row_to_json(_) AS row FROM " + sourceCTE +
		" AS _ LIMIT 1) SELECT array_agg(json_data.key || '=' || coalesce('eq.' || json_data.value, 'is.null')) FROM data CROSS JOIN " +
		"json_each_text(data.row) AS json_data WHERE json_data.key IN (" + strings.Join(keys, ",") + ")), " + noLocation + ") ELSE " + noLocation + " END"
}

const countRows = "pg_catalog.count(_postgrest_t)"

// total appends the counting CTE and returns the expression of the total.
func (s *statement) total(p *readPlan, pref preferences, o *options) string {
	if !pref.counted() {
		return "null::bigint"
	}
	s.w(", pgrst_source_count AS (")
	s.count(p)
	if pref.count == "count=estimated" && p.rel == nil && p.fromAlias == "" && o.maxRows != nil {
		s.w(" LIMIT ", strconv.FormatInt(*o.maxRows+1, 10))
	}
	s.w(") ")
	return "(SELECT pg_catalog.count(*) FROM pgrst_source_count)"
}

func readSQL(p *readPlan, h mediaHandler, pref preferences, o *options, top rng) *statement {
	s := &statement{}
	s.explain(h.media)
	s.w("WITH ", sourceCTE, " AS ( ")
	s.read(p)
	s.w(" ) ")
	total := s.total(p, pref, o)
	return s.result(total, countRows, "", h, nil, "''").w("SELECT * FROM ", sourceCTE, ") _postgrest_t")
}

func mutateSQL(p *readPlan, m *mutation, body []byte, h mediaHandler, pref preferences) *statement {
	s := &statement{}
	s.explain(h.media)
	s.w("WITH ", sourceCTE, " AS (")
	s.mutate(m, body)
	s.w(") ")
	loc, inserted := noLocation, "''"
	insert := m.act == actInsert || m.act == actUpsert
	if insert && pref.ret == "return=headers-only" {
		loc = location(m.pk)
	}
	if insert && m.merge {
		inserted = guc + "::int"
	}
	s.result("''", countRows, loc, h, nil, inserted)
	if h.kind == aggNone {
		s.w("SELECT * FROM ", sourceCTE)
	} else {
		s.read(p)
	}
	return s.w(") _postgrest_t")
}

func callSQL(p *readPlan, r *routine, args callArgs, keys []string, h mediaHandler, pref preferences, o *options, top rng) *statement {
	s := &statement{}
	s.explain(h.media)
	s.w("WITH ", sourceCTE, " AS (")
	s.call(r, args, keys, p)
	s.w(") ")
	page := countRows
	if !r.SetOf {
		page = "1"
	}
	total := s.total(p, pref, o)
	s.result(total, page, "", h, r, "''")
	s.read(p)
	return s.w(") _postgrest_t")
}
