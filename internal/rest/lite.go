package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgconn"

	"gobibase/internal/config"
	"gobibase/internal/jwt"
	litedb "gobibase/internal/lite/db"
)

// lite serves the same API from SQLite: requests are parsed and planned by
// the same code, only the SQL differs.
type lite struct {
	db       *litedb.DB
	verifier *jwt.Verifier
	o        *options
	state    atomic.Pointer[state]
}

// NewLite starts the service of the SQLite mode.
func NewLite(cfg *config.Config, v *jwt.Verifier, db *litedb.DB) (http.Handler, error) {
	o, err := loadOptions(context.Background(), nil, cfg)
	if err != nil {
		return nil, err
	}
	o.schemas, o.openAPIMode = []string{"public"}, "disabled"
	o.aggregates, o.plan, o.txOverride, o.txRollback, o.rootSpec = false, false, false, false, nil
	s := &lite{db: db, verifier: v, o: o}
	db.OnSchema(func(sc *litedb.Schema) { s.state.Store(&state{o, liteCache(sc)}) })
	return s, nil
}

func liteCache(sc *litedb.Schema) *schemaCache {
	c := &schemaCache{tables: map[qi]*table{}, rels: map[relKey][]*relationship{}, handlers: map[handlerKey]mediaHandler{
		{any: true, media: mtAny.name}:  {kind: aggJSON, media: mtJSON},
		{any: true, media: mtJSON.name}: {kind: aggJSON, media: mtJSON},
		{any: true, media: mtCSV.name}:  {kind: aggCSV, media: mtCSV},
	}}
	var rels []*relationship
	for name, t := range sc.Tables {
		if !t.Exposed() {
			continue
		}
		w := !t.View
		n := &table{Schema: "public", Name: name, IsView: t.View, Insertable: w, Updatable: w, Deletable: w, PK: t.PK, byName: map[string]*column{}}
		for _, col := range t.Columns {
			n.Columns = append(n.Columns, column{Name: col.Name, Nullable: !col.NotNull, Type: col.PGType, Nominal: col.PGType, Default: col.Default})
		}
		for i := range n.Columns {
			n.byName[n.Columns[i].Name] = &n.Columns[i]
		}
		c.tables[qi{"public", name}] = n
		for _, f := range t.FKs {
			ref, cols := sc.References(f)
			if ref == nil || !ref.Exposed() {
				continue
			}
			r := &relationship{table: qi{"public", name}, ftable: qi{"public", ref.Name}, self: ref == t, card: m2o, cons: f.Name}
			var own []string
			for _, p := range cols {
				r.cols = append(r.cols, p)
				own = append(own, p[0])
			}
			own = sortedSet(own)
			if slices.ContainsFunc(t.Uniques, func(u []string) bool { return slices.Equal(sortedSet(slices.Clone(u)), own) }) {
				r.card = o2o
			}
			rels = append(rels, r)
		}
	}
	for _, r := range addInverse(c.addManyToMany(rels)) {
		k := relKey{r.table, "public"}
		c.rels[k] = append(c.rels[k], r)
	}
	for _, rs := range c.rels {
		slices.SortFunc(rs, compareRels)
	}
	return c
}

func (s *lite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	head := r.Method == http.MethodHead
	id, e := authenticate(s.o, s.verifier, r.Header.Get("Authorization"))
	if e != nil {
		e.write(w, head)
		return
	}
	resp, err := s.serve(r, id)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		var ae *apiError
		var pg *pgconn.PgError
		if !errors.As(err, &ae) && !errors.As(err, &pg) {
			slog.Error("rest: SQLite", "error", err)
			err = &apiError{status: 500, Code: "XX000", Message: "Internal error of the database"}
		}
		dbError(err, id.authed).write(w, head)
		return
	}
	resp.write(w, head)
}

func pgError(code, msg string) error {
	return &pgconn.PgError{Severity: "ERROR", Code: code, Message: msg}
}

func liteUnsupported(what string) *apiError {
	return &apiError{status: 501, Code: "0A000", Message: what + " not supported in SQLite mode"}
}

func (s *lite) serve(hr *http.Request, id identity) (*response, error) {
	switch id.role {
	case "anon", "authenticated", "service_role":
	default:
		return nil, pgError("22023", `role "`+id.role+`" does not exist`)
	}
	if strings.HasPrefix(hr.URL.Path, "/rpc/") {
		return nil, liteUnsupported("Functions (RPC) are")
	}
	body, err := io.ReadAll(hr.Body)
	if err != nil {
		return nil, errBody("Could not read the request body")
	}
	st := s.state.Load()
	r, e := parseRequest(st, hr, body)
	if e != nil {
		return nil, e
	}
	r.id = id
	t := qi{r.schema, r.target}
	if r.Method == http.MethodOptions {
		return st.info(r, t)
	}
	tb := st.c.tables[t]
	if tb == nil {
		return nil, st.c.errNoTable(t)
	}
	pl := &planner{c: st.c, o: st.o, act: r.act, q: &r.q, target: t}
	read, e := pl.read()
	if e != nil {
		return nil, e
	}
	var m *mutation
	if r.act.mutation() {
		if m, e = pl.mutate(r.pref, r.body.keys, read); e != nil {
			return nil, e
		}
	}
	h, e := st.c.negotiate(st.o, r.act, r.head, r.pref, t, r.accept, read.defaultSelect())
	if e != nil {
		return nil, e
	}
	g := &liteSQL{b: &litedb.SQL{}, c: &litedb.Caller{Role: id.role, Claims: id.claims}}
	var resp *response
	if m != nil {
		err = s.db.Write(hr.Context(), func(tx *litedb.Tx) error {
			g.tx, g.t = tx, tx.S.Tables[t.name]
			if g.t == nil {
				return st.c.errNoTable(t)
			}
			resp, err = g.mutate(r, tb, read, m, h)
			return err
		})
	} else {
		err = s.db.Read(hr.Context(), func(tx *litedb.Tx) error {
			g.tx, g.t = tx, tx.S.Tables[t.name]
			if g.t == nil {
				return st.c.errNoTable(t)
			}
			resp, err = g.read(r, read, h)
			return err
		})
	}
	return resp, err
}

// liteSQL writes and runs the statements of one request.
type liteSQL struct {
	b  *litedb.SQL
	tx *litedb.Tx
	c  *litedb.Caller
	t  *litedb.Table
}

func (g *liteSQL) read(r *request, p *readPlan, h mediaHandler) (*response, error) {
	a := g.b.Alias()
	g.b.W("SELECT ")
	count, only := countOnly(p, g.t)
	if only {
		g.b.W("json_object(").Arg(count).W(", count(*))")
	} else if err := g.object(p, g.t, a); err != nil {
		return nil, err
	}
	g.b.W(" FROM ")
	if err := g.tx.S.Source(g.b, g.c, g.t, a, "SELECT"); err != nil {
		return nil, err
	}
	if err := g.where(p, g.t, a, ""); err != nil {
		return nil, err
	}
	if !only {
		if err := g.order(p, g.t, a); err != nil {
			return nil, err
		}
	}
	g.limit(p.rows)
	rows, err := g.strings()
	if err != nil {
		return nil, err
	}
	o := row{page: int64(len(rows))}
	if err := notSingle(h.media, o.page); err != nil {
		return nil, err
	}
	if r.pref.count != "" { // planned and estimated counts are exact, too
		g.b = &litedb.SQL{}
		a := g.b.Alias()
		g.b.W("SELECT count(*) FROM ")
		if err := g.tx.S.Source(g.b, g.c, g.t, a, "SELECT"); err != nil {
			return nil, err
		}
		if err := g.where(p, g.t, a, ""); err != nil {
			return nil, err
		}
		var n int64
		if _, err := g.tx.Row(g.b, &n); err != nil {
			return nil, err
		}
		o.total = &n
	}
	if o.body, err = liteBody(rows, h.kind); err != nil {
		return nil, err
	}
	loc := "/" + r.target
	if r.q.canonical != "" {
		loc += "?" + r.q.canonical
	}
	resp := &response{}
	resp.rows(r, o)
	resp.set("Content-Location", loc)
	if r.head {
		resp.body = nil
	} else {
		resp.length()
	}
	resp.content(r, h.media)
	resp.preferences(r.pref, preferences{})
	return resp, nil
}

// countOnly recognizes select=count, which PostgreSQL takes for count(row)
// when there is no such column. It returns the name in the result.
func countOnly(p *readPlan, t *litedb.Table) (string, bool) {
	if len(p.sel) != 1 || len(p.relSel) > 0 {
		return "", false
	}
	s := p.sel[0]
	if s.f.name != "count" || len(s.f.path) > 0 || s.cast != nil || t.Column("count") != nil {
		return "", false
	}
	if s.alias != nil {
		return *s.alias, true
	}
	return "count", true
}

func (g *liteSQL) strings() (rows []string, err error) {
	err = g.tx.Rows(g.b, func(scan func(...any) error) error {
		var s string
		err := scan(&s)
		rows = append(rows, s)
		return err
	})
	return
}

// column finds a column of t or fails like PostgreSQL.
func liteColumn(t *litedb.Table, name string) (*litedb.Column, error) {
	if c := t.Column(name); c != nil {
		return c, nil
	}
	return nil, pgError("42703", "column "+t.Name+"."+name+" does not exist")
}

// value writes a column, or what a JSON path selects from it.
func (g *liteSQL) value(t *litedb.Table, a string, f field) (litedb.Type, string, error) {
	c, err := liteColumn(t, f.name)
	if err != nil {
		return 0, "", err
	}
	col := a + "." + litedb.Quote(c.Name)
	if len(f.path) == 0 {
		g.b.W(col)
		return c.Type, c.PGType, nil
	}
	if c.Type != litedb.JSON { // to_jsonb(text)->'x' is null
		g.b.W("NULL")
		if f.path[len(f.path)-1].text {
			return litedb.Text, "text", nil
		}
		return litedb.JSON, "jsonb", nil
	}
	g.b.W(strings.Repeat("gobi_get(", len(f.path)), col)
	for _, o := range f.path {
		g.b.W(", ")
		if o.idx {
			var n int64
			if _, err := fmt.Sscan(strings.TrimPrefix(o.val, "+"), &n); err != nil {
				return 0, "", pgError("22003", `value "`+o.val+`" is out of range for type integer`)
			}
			g.b.Arg(n)
		} else {
			g.b.Arg(o.val)
		}
		if o.text {
			g.b.W(", 1)")
		} else {
			g.b.W(", 0)")
		}
	}
	if f.path[len(f.path)-1].text {
		return litedb.Text, "text", nil
	}
	return litedb.JSON, "jsonb", nil
}

// pair is a key of a JSON object. When raw is set, write yields JSON text.
type pair struct {
	name  string
	raw   bool
	write func() error
}

func (g *liteSQL) wrap(before string, f func() error, after string) error {
	g.b.W(before)
	if err := f(); err != nil {
		return err
	}
	g.b.W(after)
	return nil
}

func (g *liteSQL) cell(name string, t *litedb.Table, a string, f field, cast *string) (pair, error) {
	if len(f.path) == 0 {
		if _, err := liteColumn(t, f.name); err != nil {
			return pair{}, err
		}
	}
	probe := &liteSQL{b: &litedb.SQL{}}
	typ, _, err := probe.value(t, a, f)
	if err != nil {
		return pair{}, err
	}
	write := func() error { _, _, err := g.value(t, a, f); return err }
	if cast != nil {
		to, err := litedb.CastType(*cast)
		if err != nil {
			return pair{}, err
		}
		if to != typ {
			from, inner := typ, write
			write = func() error { return g.wrap("gobi_to(", inner, fmt.Sprintf(", %d, %d)", from, to)) }
			typ = to
		}
	}
	inner := write
	switch typ {
	case litedb.Text, litedb.UUID, litedb.Int, litedb.TSTZ, litedb.TS, litedb.Date, litedb.Time:
		return pair{name, false, write}, nil
	case litedb.Bool:
		return pair{name, true, func() error {
			return g.wrap("CASE ", inner, " WHEN 1 THEN 'true' WHEN 0 THEN 'false' END")
		}}, nil
	}
	return pair{name, true, func() error { return g.wrap("gobi_json(", inner, fmt.Sprintf(", %d)", typ)) }}, nil
}

func (g *liteSQL) pairs(p *readPlan, t *litedb.Table, a string) ([]pair, error) {
	var out []pair
	sel := p.sel
	if len(sel) == 0 && len(p.kids) == 0 {
		sel = []cSelect{{f: cField{field: field{name: "*"}}}}
	}
	for _, s := range sel {
		if s.f.name == "*" && len(s.f.path) == 0 {
			for i := range t.Columns {
				c, err := g.cell(t.Columns[i].Name, t, a, field{name: t.Columns[i].Name}, nil)
				if err != nil {
					return nil, err
				}
				out = append(out, c)
			}
			continue
		}
		name := s.f.name
		if s.alias != nil {
			name = *s.alias
		}
		c, err := g.cell(name, t, a, s.f.field, s.cast)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	for _, r := range p.relSel {
		k := r.node
		kt := g.tx.S.Tables[k.rel.ftable.name]
		if kt == nil {
			return nil, pgError("42P01", `relation "`+k.rel.ftable.name+`" does not exist`)
		}
		ka := g.b.Alias()
		switch {
		case r.spread && k.many:
			return nil, liteUnsupported("Spreading a to-many relationship is")
		case r.spread:
			inner, err := g.pairs(k, kt, ka)
			if err != nil {
				return nil, err
			}
			for _, c := range inner {
				write := c.write
				c.write = func() error {
					if err := g.wrap("(SELECT ", write, ""); err != nil {
						return err
					}
					if err := g.join(k, kt, ka, a); err != nil {
						return err
					}
					g.b.W(" LIMIT 1)")
					return nil
				}
				out = append(out, c)
			}
		case r.empty:
		case r.array:
			if name, ok := countOnly(k, kt); ok {
				out = append(out, pair{r.name, true, func() error {
					g.b.W("(SELECT json_array(json_object(").Arg(name).W(", count(*)))")
					if err := g.join(k, kt, ka, a); err != nil {
						return err
					}
					g.b.W(")")
					return nil
				}})
				continue
			}
			out = append(out, pair{r.name, true, func() error {
				// The limit keeps SQLite from dropping the order.
				g.b.W("(SELECT json_group_array(json(j)) FROM (SELECT ")
				if err := g.object(k, kt, ka); err != nil {
					return err
				}
				g.b.W(" AS j")
				if err := g.join(k, kt, ka, a); err != nil {
					return err
				}
				if err := g.order(k, kt, ka); err != nil {
					return err
				}
				g.limit(k.rows)
				g.b.W("))")
				return nil
			}})
		default:
			out = append(out, pair{r.name, true, func() error {
				g.b.W("(SELECT ")
				if err := g.object(k, kt, ka); err != nil {
					return err
				}
				if err := g.join(k, kt, ka, a); err != nil {
					return err
				}
				g.b.W(" LIMIT 1)")
				return nil
			}})
		}
	}
	return out, nil
}

// object writes the row as a JSON object.
func (g *liteSQL) object(p *readPlan, t *litedb.Table, a string) error {
	ps, err := g.pairs(p, t, a)
	if err != nil {
		return err
	}
	const most = 50 // a function takes a limited number of arguments
	split := len(ps) > most
	if split {
		g.b.W("gobi_join(")
	}
	for i := 0; i == 0 || i < len(ps); i += most {
		if i > 0 {
			g.b.W(", ")
		}
		g.b.W("json_object(")
		for j, c := range ps[i:min(i+most, len(ps))] {
			if j > 0 {
				g.b.W(", ")
			}
			g.b.Arg(c.name).W(", ")
			before, after := "", ""
			if c.raw {
				before, after = "json(", ")"
			}
			if err := g.wrap(before, c.write, after); err != nil {
				return err
			}
		}
		g.b.W(")")
	}
	if split {
		g.b.W(")")
	}
	return nil
}

// join writes FROM and WHERE of an embedded resource. up is the parent.
func (g *liteSQL) join(k *readPlan, t *litedb.Table, a, up string) error {
	g.b.W(" FROM ")
	if err := g.tx.S.Source(g.b, g.c, t, a, "SELECT"); err != nil {
		return err
	}
	var conds []string
	on := func(x, xc, y, yc string) {
		conds = append(conds, x+"."+litedb.Quote(xc)+" = "+y+"."+litedb.Quote(yc))
	}
	if k.rel.card == m2m {
		jt := g.tx.S.Tables[k.rel.jun.table.name]
		if jt == nil {
			return pgError("42P01", `relation "`+k.rel.jun.table.name+`" does not exist`)
		}
		j := g.b.Alias()
		g.b.W(", ")
		if err := g.tx.S.Source(g.b, g.c, jt, j, "SELECT"); err != nil {
			return err
		}
		for _, c := range k.rel.jun.source {
			on(j, c[1], up, c[0])
		}
		for _, c := range k.rel.jun.target {
			on(j, c[1], a, c[0])
		}
	} else {
		for _, c := range k.rel.cols {
			on(a, c[1], up, c[0])
		}
	}
	return g.where(k, t, a, strings.Join(conds, " AND "))
}

func (g *liteSQL) exists(k *readPlan, up string) error {
	t := g.tx.S.Tables[k.rel.ftable.name]
	if t == nil {
		return pgError("42P01", `relation "`+k.rel.ftable.name+`" does not exist`)
	}
	g.b.W("EXISTS (SELECT 1")
	if err := g.join(k, t, g.b.Alias(), up); err != nil {
		return err
	}
	g.b.W(")")
	return nil
}

// where writes the filters, the join condition and the inner joins.
func (g *liteSQL) where(p *readPlan, t *litedb.Table, a, conds string) error {
	sep := " WHERE "
	if conds != "" {
		g.b.W(sep, conds)
		sep = " AND "
	}
	for _, l := range p.where {
		g.b.W(sep)
		sep = " AND "
		if err := g.logic(p, t, a, l); err != nil {
			return err
		}
	}
	for _, k := range p.kids {
		if k.join != "inner" {
			continue
		}
		g.b.W(sep)
		sep = " AND "
		if err := g.exists(k, a); err != nil {
			return err
		}
	}
	return nil
}

func (g *liteSQL) logic(p *readPlan, t *litedb.Table, a string, l cLogic) error {
	switch {
	case l.nullEmbed != "":
		if !l.not {
			g.b.W("NOT ")
		}
		for _, k := range p.kids {
			if k.aggAlias == l.nullEmbed {
				return g.exists(k, a)
			}
		}
		return errNotEmbedded(l.field.name)
	case l.leaf:
		return g.filter(t, a, l.field.field, l.op)
	}
	if l.not {
		g.b.W("NOT ")
	}
	g.b.W("(")
	for i, k := range l.kids {
		if i > 0 {
			g.b.W(l.sep)
		}
		if err := g.logic(p, t, a, k); err != nil {
			return err
		}
	}
	g.b.W(")")
	return nil
}

func (g *liteSQL) filter(t *litedb.Table, a string, f field, o opExpr) error {
	probe := &liteSQL{b: &litedb.SQL{}}
	typ, pg, err := probe.value(t, a, f)
	if err != nil {
		return err
	}
	if o.not {
		g.b.W("NOT ")
	}
	g.b.W("(")
	defer g.b.W(")")
	expr := func() error { _, _, err := g.value(t, a, f); return err }
	col := &litedb.Column{Type: typ, PGType: pg}
	missing := func(op string) error {
		e := pgError("42883", "operator does not exist: "+pg+" "+op+" unknown").(*pgconn.PgError)
		e.Hint = "No operator matches the given name and argument type. You might need to add an explicit type cast."
		return e
	}
	compare := func(op, val string) error {
		if typ == litedb.Blob && op != "=" && op != "<>" && op != "IS NOT" {
			return missing(op)
		}
		if op == "like" || op == "ilike" {
			sym := map[string]string{"like": "~~", "ilike": "~~*"}[op]
			if typ != litedb.Text {
				return missing(sym)
			}
			val = strings.ReplaceAll(val, "*", "%")
			if tail := len(val) - len(strings.TrimRight(val, `\`)); tail%2 == 1 {
				return pgError("22025", "LIKE pattern must not end with escape character")
			}
			if err := g.wrap("gobi_like(", expr, ", "); err != nil {
				return err
			}
			g.b.Arg(val).W(map[string]string{"like": ", 0)", "ilike": ", 1)"}[op])
			return nil
		}
		v, err := col.FromText(val)
		if err != nil {
			return err
		}
		if typ == litedb.JSON {
			if op == "IS NOT" {
				return liteUnsupported("isdistinct on JSON is")
			}
			if err := g.wrap("gobi_jcmp(", expr, ", "); err != nil {
				return err
			}
			g.b.Arg(v).W(") ", op, " 0")
			return nil
		}
		if err := g.wrap("", expr, " "+op+" "); err != nil {
			return err
		}
		g.b.Arg(v)
		return nil
	}
	switch o.kind {
	case opSimple:
		switch o.sql {
		case "<>":
			return compare("<>", o.val)
		case "@>", "<@":
			if typ != litedb.JSON {
				return missing(o.sql)
			}
			v, err := col.FromText(o.val)
			if err != nil {
				return err
			}
			if o.sql == "@>" {
				if err := g.wrap("gobi_contains(", expr, ", "); err != nil {
					return err
				}
				g.b.Arg(v).W(")")
				return nil
			}
			g.b.W("gobi_contains(").Arg(v)
			return g.wrap(", ", expr, ")")
		}
		return liteUnsupported("Array and range operators are")
	case opQuant:
		if o.sql == "~" || o.sql == "~*" {
			return liteUnsupported("Regular expression filters are")
		}
		if o.quant == "" {
			return compare(o.sql, o.val)
		}
		vals, err := arrayValues(o.val)
		if err != nil {
			return err
		}
		sep, none := " OR ", "0"
		if o.quant == "ALL" {
			sep, none = " AND ", "1"
		}
		if len(vals) == 0 {
			g.b.W(none)
		}
		for i, v := range vals {
			if i > 0 {
				g.b.W(sep)
			}
			if err := compare(o.sql, v); err != nil {
				return err
			}
		}
		return nil
	case opIs:
		if o.sql == "NULL" || o.sql == "NOT NULL" {
			return g.wrap("", expr, " IS "+o.sql)
		}
		if typ != litedb.Bool {
			return pgError("42804", "argument of IS "+o.sql+" must be type boolean, not type "+pg)
		}
		return g.wrap("", expr, map[string]string{"TRUE": " IS 1", "FALSE": " IS 0", "UNKNOWN": " IS NULL"}[o.sql])
	case opDistinct:
		return compare("IS NOT", o.val)
	case opIn:
		if len(o.list) == 1 && o.list[0] == "" {
			g.b.W("0")
			return nil
		}
		if len(o.list) > 10000 {
			return pgError("54000", "too many values in the list")
		}
		if typ == litedb.JSON {
			for i, v := range o.list {
				if i > 0 {
					g.b.W(" OR ")
				}
				if err := compare("=", v); err != nil {
					return err
				}
			}
			return nil
		}
		if err := g.wrap("", expr, " IN ("); err != nil {
			return err
		}
		for i, s := range o.list {
			v, err := col.FromText(s)
			if err != nil {
				return err
			}
			if i > 0 {
				g.b.W(", ")
			}
			g.b.Arg(v)
		}
		g.b.W(")")
		return nil
	}
	return liteUnsupported("Full text search is")
}

// arrayValues reads the array literal of eq(any).{a,b}.
func arrayValues(s string) ([]string, error) {
	bad := pgError("22P02", `malformed array literal: "`+s+`"`)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return nil, bad
	}
	in := s[1 : len(s)-1]
	var out []string
	for i := 0; i < len(in); {
		var b strings.Builder
		if in[i] == '"' {
			for i++; ; i++ {
				if i >= len(in) {
					return nil, bad
				}
				if in[i] == '"' {
					i++
					break
				}
				if in[i] == '\\' && i+1 < len(in) {
					i++
				}
				b.WriteByte(in[i])
			}
		} else {
			for i < len(in) && in[i] != ',' {
				if strings.IndexByte(`{}"\`, in[i]) >= 0 {
					return nil, bad
				}
				b.WriteByte(in[i])
				i++
			}
			if b.Len() == 0 || strings.EqualFold(b.String(), "null") {
				return nil, bad
			}
		}
		out = append(out, b.String())
		if i < len(in) {
			if in[i] != ',' || i == len(in)-1 {
				return nil, bad
			}
			i++
		}
	}
	return out, nil
}

func (g *liteSQL) order(p *readPlan, t *litedb.Table, a string) error {
	for i, o := range p.order {
		g.b.W([]string{" ORDER BY ", ", "}[min(i, 1)])
		write := func() error { _, _, err := g.value(t, a, o.field.field); return err }
		if o.rel != "" {
			j := slices.IndexFunc(p.kids, func(k *readPlan) bool { return k.aggAlias == o.rel })
			k := p.kids[j]
			kt, ka := g.tx.S.Tables[k.rel.ftable.name], g.b.Alias()
			if kt == nil {
				return errNotEmbedded(o.rel)
			}
			write = func() error {
				g.b.W("(SELECT ")
				if _, _, err := g.value(kt, ka, o.field.field); err != nil {
					return err
				}
				if err := g.join(k, kt, ka, a); err != nil {
					return err
				}
				g.b.W(" LIMIT 1)")
				return nil
			}
		}
		nulls := o.nulls
		if nulls == "" { // PostgreSQL's defaults
			if nulls = "NULLS LAST"; o.dir == "DESC" {
				nulls = "NULLS FIRST"
			}
		}
		if err := g.wrap("", write, " "+o.dir+" "+nulls); err != nil {
			return err
		}
	}
	return nil
}

func (g *liteSQL) limit(r rng) {
	n, ok := r.limit()
	if !ok {
		n = -1
	}
	g.b.W(" LIMIT ").Arg(n).W(" OFFSET ").Arg(r.lo)
}

// jsonField is a member of an object in its original order.
type jsonField struct {
	key string
	val json.RawMessage
}

func objectFields(s string) (out []jsonField, err error) {
	d := json.NewDecoder(strings.NewReader(s))
	if _, err = d.Token(); err != nil {
		return
	}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, err
		}
		f := jsonField{key: k.(string)}
		if err = d.Decode(&f.val); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return
}

// stripNulls is json_strip_nulls.
func stripNulls(s string) (string, error) {
	switch {
	case strings.HasPrefix(s, "{"):
		fs, err := objectFields(s)
		if err != nil {
			return "", err
		}
		var out []string
		for _, f := range fs {
			if string(f.val) == "null" {
				continue
			}
			v, err := stripNulls(string(f.val))
			if err != nil {
				return "", err
			}
			out = append(out, string(toJSON(f.key))+":"+v)
		}
		return "{" + strings.Join(out, ",") + "}", nil
	case strings.HasPrefix(s, "["):
		var xs []json.RawMessage
		if err := json.Unmarshal([]byte(s), &xs); err != nil {
			return "", err
		}
		out := make([]string, len(xs))
		for i, x := range xs {
			v, err := stripNulls(string(x))
			if err != nil {
				return "", err
			}
			out[i] = v
		}
		return "[" + strings.Join(out, ",") + "]", nil
	}
	return s, nil
}

func liteBody(rows []string, kind handlerKind) ([]byte, error) {
	switch kind {
	case aggNone:
		return nil, nil
	case aggCSV:
		return liteCSV(rows)
	case aggJSONStrip, aggSingleStrip:
		for i := range rows {
			s, err := stripNulls(rows[i])
			if err != nil {
				return nil, err
			}
			rows[i] = s
		}
	}
	if kind == aggSingle || kind == aggSingleStrip {
		if len(rows) == 0 {
			return []byte("null"), nil
		}
		return []byte(rows[0]), nil
	}
	return []byte("[" + strings.Join(rows, ", \n ") + "]"), nil
}

func liteCSV(rows []string) ([]byte, error) {
	var head []string
	var lines []string
	for i, r := range rows {
		fs, err := objectFields(r)
		if err != nil {
			return nil, err
		}
		cells := make([]string, len(fs))
		for j, f := range fs {
			if i == 0 {
				head = append(head, f.key)
			}
			v := string(f.val)
			switch v {
			case "null":
				continue
			case "true":
				v = "t"
			case "false":
				v = "f"
			}
			if strings.HasPrefix(v, `"`) {
				if err := json.Unmarshal(f.val, &v); err != nil {
					return nil, err
				}
			}
			if v == "" || strings.ContainsAny(v, "\"\\(), \t\r\n\v\f") {
				v = `"` + strings.NewReplacer(`"`, `""`, `\`, `\\`).Replace(v) + `"`
			}
			cells[j] = v
		}
		lines = append(lines, strings.Join(cells, ","))
	}
	return []byte(strings.Join(head, ",") + "\n" + strings.Join(lines, "\n")), nil
}

// payloadRows converts the body to rows of the table.
func (g *liteSQL) payloadRows(raw []byte, m *mutation) ([]litedb.Row, error) {
	var objs []map[string]json.RawMessage
	switch {
	case !json.Valid(raw):
		return nil, pgError("22P02", "invalid input syntax for type json")
	case isObject(raw):
		objs = make([]map[string]json.RawMessage, 1)
		if err := json.Unmarshal(raw, &objs[0]); err != nil {
			return nil, errBody("Empty or invalid json")
		}
	default:
		var xs []json.RawMessage
		if json.Unmarshal(raw, &xs) != nil {
			return nil, pgError("22023", "cannot call json_to_recordset on a non-array")
		}
		for _, x := range xs {
			var o map[string]json.RawMessage
			if !isObject(x) || json.Unmarshal(x, &o) != nil {
				return nil, pgError("22023", "argument of json_to_recordset must be an array of objects")
			}
			objs = append(objs, o)
		}
	}
	rows := make([]litedb.Row, len(objs))
	for i, o := range objs {
		for _, f := range m.cols {
			c, err := liteColumn(g.t, f.name)
			if err != nil {
				return nil, err
			}
			v, set := o[f.name]
			if !set && m.defaults && c.Default != nil {
				if m.act != actUpdate {
					continue
				}
				d, err := g.tx.DefaultValue(g.c, c)
				if err != nil {
					return nil, err
				}
				rows[i].Cols, rows[i].Vals = append(rows[i].Cols, c), append(rows[i].Vals, d)
				continue
			}
			x, err := c.FromJSON(v)
			if err != nil {
				return nil, err
			}
			rows[i].Cols, rows[i].Vals = append(rows[i].Cols, c), append(rows[i].Vals, x)
		}
	}
	return rows, nil
}

// selected returns the keys of the rows that a mutation may touch.
func (g *liteSQL) selected(m *mutation, cmds ...string) (ids []int64, err error) {
	g.b = &litedb.SQL{}
	a := g.b.Alias()
	g.b.W("SELECT ", a, `."\id" FROM `)
	if err = g.tx.S.Source(g.b, g.c, g.t, a, cmds...); err != nil {
		return
	}
	if err = g.where(&readPlan{where: m.where}, g.t, a, ""); err != nil {
		return
	}
	g.b.W(" ORDER BY 1")
	err = g.tx.Rows(g.b, func(scan func(...any) error) error {
		var id int64
		err := scan(&id)
		ids = append(ids, id)
		return err
	})
	return
}

// represent reads the changed rows back, in the order of the keys unless the
// request asks for another one.
func (g *liteSQL) represent(p *readPlan, ids []int64) ([]string, error) {
	g.b = &litedb.SQL{}
	a := g.b.Alias()
	g.b.W("SELECT ", a, `."\id", `)
	if err := g.object(p, g.t, a); err != nil {
		return nil, err
	}
	g.b.W(" FROM ")
	if err := g.tx.S.Source(g.b, g.c, g.t, a, "SELECT"); err != nil {
		return nil, err
	}
	list, _ := json.Marshal(ids)
	g.b.Args = append(g.b.Args, string(list)) // for the condition, which comes first
	if err := g.where(p, g.t, a, a+`."\id" IN (SELECT value FROM json_each(?))`); err != nil {
		return nil, err
	}
	if err := g.order(p, g.t, a); err != nil {
		return nil, err
	}
	var rows []string
	byID := map[int64]string{}
	err := g.tx.Rows(g.b, func(scan func(...any) error) error {
		var id int64
		var s string
		err := scan(&id, &s)
		byID[id] = s
		rows = append(rows, s)
		return err
	})
	if err != nil || len(p.order) > 0 {
		return rows, err
	}
	rows = rows[:0]
	for _, id := range ids {
		if s, ok := byID[id]; ok {
			rows = append(rows, s)
		}
	}
	return rows, nil
}

func (g *liteSQL) mutate(r *request, tb *table, p *readPlan, m *mutation, h mediaHandler) (*response, error) {
	var ids []int64
	var rows []string
	var err error
	merged := 0
	needSelect, full := len(m.returning) > 0, r.pref.full()
	switch m.act {
	case actInsert, actUpsert:
		var in []litedb.Row
		if in, err = g.payloadRows(r.body.raw, m); err != nil {
			return nil, err
		}
		if m.act == actUpsert {
			if in, err = g.matching(in, m); err != nil {
				return nil, err
			}
		}
		var on *litedb.Conflict
		if (m.merge || m.ignore) && len(m.conflict) > 0 {
			on = &litedb.Conflict{Cols: m.conflict, Update: m.merge && len(m.cols) > 0}
		}
		ids, merged, err = g.tx.Insert(g.c, g.t, in, needSelect, on)
	case actUpdate, actDelete:
		cmd := "UPDATE"
		if m.act == actDelete {
			cmd = "DELETE"
		}
		if m.act == actUpdate && len(m.cols) == 0 {
			if err = g.tx.S.Allowed(g.c, g.t, "SELECT"); err != nil {
				return nil, err
			}
			break
		}
		if len(m.where) == 0 { // Supabase loads the safeupdate module
			return nil, pgError("21000", cmd+" requires a WHERE clause")
		}
		needSelect = true
		if ids, err = g.selected(m, cmd, "SELECT"); err != nil {
			return nil, err
		}
		if m.act == actDelete {
			if full {
				if rows, err = g.represent(p, ids); err != nil {
					return nil, err
				}
			}
			err = g.tx.Delete(g.c, g.t, ids)
			break
		}
		in, e := g.payloadRows(r.body.raw, m)
		if e != nil {
			return nil, e
		}
		if len(in) == 0 {
			ids = nil
			break
		}
		ids, err = g.tx.Update(g.c, g.t, &in[0], ids, needSelect)
	}
	if err != nil {
		return nil, err
	}
	if full && m.act != actDelete {
		if rows, err = g.represent(p, ids); err != nil {
			return nil, err
		}
	}
	page := int64(len(ids))
	if full {
		page = int64(len(rows))
	}
	if r.act == actUpsert {
		if page != 1 {
			return nil, &apiError{status: 400, Code: "PGRST115", Message: "Payload values do not match URL in primary key column(s)"}
		}
	} else if err = notSingle(h.media, page); err != nil {
		return nil, err
	}
	if r.act == actUpdate || r.act == actDelete {
		if err = tooMany(r.pref, page); err != nil {
			return nil, err
		}
	}
	// From here on it is runMutation without the settings of the database.
	resp := &response{status: 204}
	if full {
		resp.status = 200
		if resp.body, err = liteBody(rows, h.kind); err != nil {
			return nil, err
		}
	}
	var total *int64
	if r.pref.counted() {
		total = &page
	}
	inserted := page - int64(merged)
	applied := preferences{ret: r.pref.ret}
	switch r.act {
	case actInsert:
		if r.pref.ret == "return=headers-only" && len(ids) == 1 && len(m.pk) > 0 {
			q, err := g.location(ids[0], m.pk)
			if err != nil {
				return nil, err
			}
			resp.set("Location", "/"+tb.Name+"?"+q)
		}
		resp.set("Content-Range", contentRange(1, 0, total))
		if resp.status = 201; m.merge && inserted <= 0 {
			resp.status = 200
		}
		if len(tb.PK) > 0 || r.q.hasOnConfl {
			applied.resolution = r.pref.resolution
		}
		applied.missing = r.pref.missing
		resp.length()
	case actUpdate:
		resp.set("Content-Range", contentRange(0, page-1, total))
		applied.missing, applied.maxAffected = r.pref.missing, r.pref.maxAffected
	case actDelete:
		resp.set("Content-Range", contentRange(1, 0, total))
		applied.maxAffected = r.pref.maxAffected
	case actUpsert:
		if full && inserted > 0 {
			resp.status = 201
		}
	}
	if full {
		resp.length()
		resp.content(r, h.media)
	}
	resp.preferences(r.pref, applied)
	return resp, nil
}

// matching keeps the rows of a PUT whose key equals the one in the URL.
func (g *liteSQL) matching(in []litedb.Row, m *mutation) (out []litedb.Row, err error) {
	for _, row := range in {
		ok := true
		for _, l := range m.where {
			c, err := liteColumn(g.t, l.field.name)
			if err != nil {
				return nil, err
			}
			want, err := c.FromText(l.op.val)
			if err != nil {
				return nil, err
			}
			i := slices.Index(row.Cols, c)
			ok = ok && i >= 0 && row.Vals[i] == want
		}
		if ok {
			out = append(out, row)
		}
	}
	return
}

func (g *liteSQL) location(id int64, pk []string) (string, error) {
	g.b = &litedb.SQL{}
	a := g.b.Alias()
	g.b.W("SELECT ")
	for i, k := range pk {
		if i > 0 {
			g.b.W(", ")
		}
		g.b.W("CAST(", a, ".", litedb.Quote(k), " AS TEXT)")
	}
	g.b.W(" FROM ")
	if err := g.tx.S.Source(g.b, g.c, g.t, a, "SELECT"); err != nil {
		return "", err
	}
	g.b.W(" WHERE ", a, `."\id" = `).Arg(id)
	vals, ptrs := make([]*string, len(pk)), make([]any, len(pk))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if _, err := g.tx.Row(g.b, ptrs...); err != nil {
		return "", err
	}
	kv := make([]string, len(pk))
	for i, v := range vals {
		if kv[i] = pk[i] + "=is.null"; v != nil {
			kv[i] = pk[i] + "=eq." + *v
		}
	}
	return locationQuery(kv), nil
}
