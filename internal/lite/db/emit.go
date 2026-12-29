package litedb

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Caller is who a request runs as.
type Caller struct {
	Role   string
	Claims map[string]any
	Topic  string // realtime.topic()
}

// Admin bypasses row level security.
var Admin = &Caller{Role: "service_role"}

func (c *Caller) admin() bool { return c.Role == "service_role" }

func (c *Caller) uid() any {
	s, _ := c.Claims["sub"].(string)
	u, err := uuid.Parse(s)
	if err != nil {
		return nil
	}
	return u.String()
}

// SQL collects a statement and its parameters. Everything that comes from a
// request goes through Arg; names are looked up in the schema and quoted.
type SQL struct {
	b     strings.Builder
	Args  []any
	names int
}

func (s *SQL) W(parts ...string) *SQL {
	for _, p := range parts {
		s.b.WriteString(p)
	}
	return s
}

func (s *SQL) Arg(v any) *SQL {
	s.Args = append(s.Args, v)
	return s.W("?")
}

func (s *SQL) String() string { return s.b.String() }

// Alias returns a table alias that is unique in the statement.
func (s *SQL) Alias() string {
	s.names++
	return `"\` + strconv.Itoa(s.names) + `"`
}

// Quote makes an identifier.
func Quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func errDenied(t *Table) error {
	return pgErr("42501", "permission denied for "+t.kind()+" "+t.short())
}

// Allowed tells whether the caller may run a command on a table at all.
func (s *Schema) Allowed(c *Caller, t *Table, priv string) error {
	switch c.Role {
	case "service_role":
		return nil
	case "anon", "authenticated":
	default:
		return pgErr("22023", `role "`+c.Role+`" does not exist`)
	}
	ok, set := s.grants[grantKey{t.Name, c.Role, priv}]
	if !set {
		// A table without row level security is closed until it is granted.
		ok = t.RLS && !t.View
	}
	if !ok {
		return errDenied(t)
	}
	return nil
}

type env struct {
	b     *SQL
	s     *Schema
	c     *Caller
	names map[*tableRef]string
	stack []string // relations whose policies are being expanded
}

// Source writes a table expression with the rows of t that c may see for all
// of the given commands. It has every column of t and, unless t is a view,
// the row's key as "\id".
func (s *Schema) Source(b *SQL, c *Caller, t *Table, alias string, cmds ...string) error {
	return (&env{b: b, s: s, c: c}).source(t, alias, cmds...)
}

func (e *env) source(t *Table, alias string, cmds ...string) error {
	for _, cmd := range cmds {
		if err := e.s.Allowed(e.c, t, cmd); err != nil {
			return err
		}
	}
	if e.c.admin() && t.rowid != "" {
		e.b.W("(SELECT ", t.rowid, ` AS "\id", * FROM main.`, Quote(t.Name), ") AS ", alias)
		return nil
	}
	in := e.b.Alias()
	e.b.W("(SELECT ")
	if t.rowid != "" {
		e.b.W(in, ".", t.rowid, ` AS "\id", `)
	}
	e.b.W("* FROM main.", Quote(t.Name), " AS ", in)
	if !e.c.admin() && t.RLS {
		e.b.W(" WHERE ")
		for i, cmd := range cmds {
			if i > 0 {
				e.b.W(" AND ")
			}
			if err := e.policies(t, in, cmd, false); err != nil {
				return err
			}
		}
	}
	e.b.W(") AS ", alias)
	return nil
}

// Check writes the condition that a new row must meet.
func (s *Schema) Check(b *SQL, c *Caller, t *Table, alias string, cmd string) error {
	return (&env{b: b, s: s, c: c}).policies(t, alias, cmd, true)
}

// Using writes the condition for the rows a command may touch.
func (s *Schema) Using(b *SQL, c *Caller, t *Table, alias string, cmd string) error {
	return (&env{b: b, s: s, c: c}).policies(t, alias, cmd, false)
}

// policies writes (any permissive) AND (all restrictive); no permissive
// policy means no rows.
func (e *env) policies(t *Table, alias, cmd string, check bool) error {
	if e.c.admin() || !t.RLS {
		e.b.W("1")
		return nil
	}
	if slices.Contains(e.stack, t.Name) {
		return pgErr("42P17", `infinite recursion detected in policy for relation "`+t.short()+`"`)
	}
	e.stack = append(e.stack, t.Name)
	defer func() { e.stack = e.stack[:len(e.stack)-1] }()
	var any, all []*node
	for _, p := range e.s.policies[t.Name] {
		if p.Command != "ALL" && p.Command != cmd ||
			!slices.Contains(p.Roles, "public") && !slices.Contains(p.Roles, e.c.Role) {
			continue
		}
		n := p.using
		if check && p.check != nil {
			n = p.check
		}
		if p.broken {
			e.b.W("0")
			return nil
		}
		if n == nil { // like PostgreSQL: a missing clause allows nothing
			continue
		}
		if p.Permissive {
			any = append(any, n)
		} else {
			all = append(all, n)
		}
	}
	if len(any) == 0 {
		e.b.W("0")
		return nil
	}
	self := func(n *node) error {
		// The policy's own table is the only reference outside its subqueries.
		return e.bind(n, alias)
	}
	e.b.W("((")
	for i, n := range any {
		if i > 0 {
			e.b.W(" OR ")
		}
		if err := self(n); err != nil {
			return err
		}
	}
	e.b.W(")")
	for _, n := range all {
		e.b.W(" AND ")
		if err := self(n); err != nil {
			return err
		}
	}
	e.b.W(")")
	return nil
}

func (e *env) bind(n *node, alias string) error {
	sub := &env{b: e.b, s: e.s, c: e.c, names: map[*tableRef]string{nil: alias}, stack: e.stack}
	return sub.expr(n)
}

func (e *env) each(ns []*node, sep string) error {
	e.b.W("(")
	for i, n := range ns {
		if i > 0 {
			e.b.W(sep)
		}
		if err := e.expr(n); err != nil {
			return err
		}
	}
	e.b.W(")")
	return nil
}

func (e *env) parts(xs ...any) error {
	for _, x := range xs {
		switch x := x.(type) {
		case string:
			e.b.W(x)
		case *node:
			if err := e.expr(x); err != nil {
				return err
			}
		}
	}
	return nil
}

// constant evaluates what is known before the query runs.
func (e *env) constant(n *node) (any, bool, error) {
	switch n.k {
	case nLit:
		return n.val, true, nil
	case nUID:
		return e.c.uid(), true, nil
	case nRole:
		return e.c.Role, true, nil
	case nTopic:
		if e.c.Topic == "" {
			return nil, true, nil
		}
		return e.c.Topic, true, nil
	case nNow:
		return now(n.typ), true, nil
	case nClaims:
		return e.c.claims(), true, nil
	case nJSON, nHas:
		l, ok, err := e.constant(n.a[0])
		if !ok || err != nil {
			return nil, false, err
		}
		r, ok, err := e.constant(n.a[1])
		if !ok || err != nil {
			return nil, false, err
		}
		if n.k == nHas {
			return jsonHas(l, r), true, nil
		}
		return jsonGet(l, r, n.op == "->>"), true, nil
	case nCast:
		v, ok, err := e.constant(n.a[0])
		if !ok || err != nil {
			return nil, false, err
		}
		v, err = convert(v, n.a[0].typ, n.typ)
		return v, true, err
	}
	return nil, false, nil
}

func (c *Caller) claims() any {
	m := map[string]any{}
	for k, v := range c.Claims {
		m[k] = v
	}
	m["role"] = c.Role
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return string(b)
}

func (e *env) expr(n *node) error {
	b := e.b
	if v, ok, err := e.constant(n); ok || err != nil {
		if err == nil {
			b.Arg(v)
		}
		return err
	}
	not := ""
	if n.not {
		not = "NOT "
	}
	switch n.k {
	case nCol:
		a, ok := e.names[n.ref]
		if !ok {
			a = e.names[nil]
		}
		b.W(a, ".", Quote(n.col.Name))
		return nil
	case nAnd:
		return e.each(n.a, " AND ")
	case nOr:
		return e.each(n.a, " OR ")
	case nNot:
		return e.parts("(NOT ", n.a[0], ")")
	case nCmp, nMath:
		return e.parts("(", n.a[0], " "+n.op+" ", n.a[1], ")")
	case nDistinct:
		return e.parts("("+map[bool]string{false: "", true: "NOT "}[n.not], "(", n.a[0], " IS NOT ", n.a[1], "))")
	case nIs:
		switch n.op {
		case "null":
			return e.parts("(", n.a[0], " IS "+not+"NULL)")
		case "true":
			return e.parts("(", n.a[0], " IS "+not+"1)")
		}
		return e.parts("(", n.a[0], " IS "+not+"0)")
	case nLike:
		ci := ",0)"
		if n.op == "ilike" {
			ci = ",1)"
		}
		return e.parts("("+not+"gobi_like(", n.a[0], ",", n.a[1], ci+")")
	case nBetween:
		return e.parts("("+not+"(", n.a[0], " >= ", n.a[1], " AND ", n.a[0], " <= ", n.a[2], "))")
	case nIn:
		if err := e.parts("(", n.a[0], " "+not+"IN "); err != nil {
			return err
		}
		if err := e.each(n.a[1:], ","); err != nil {
			return err
		}
		b.W(")")
		return nil
	case nInQuery:
		if err := e.parts("(", n.a[0], " "+not+"IN ("); err != nil {
			return err
		}
		if err := e.sub(n.sub, "SELECT ", ""); err != nil {
			return err
		}
		b.W("))")
		return nil
	case nExists:
		if err := e.sub(n.sub, "EXISTS (SELECT 1", ""); err != nil {
			return err
		}
		b.W(")")
		return nil
	case nScalar:
		// PostgreSQL raises an error for more than one row.
		if err := e.sub(n.sub, "(SELECT CASE WHEN count(*) > 1 THEN gobi_fail('21000', 'more than one row returned by a subquery used as an expression') ELSE max(", ") END"); err != nil {
			return err
		}
		b.W(")")
		return nil
	case nJSON:
		text := ",0)"
		if n.op == "->>" {
			text = ",1)"
		}
		return e.parts("gobi_get(", n.a[0], ",", n.a[1], text)
	case nHas:
		return e.parts("gobi_has(", n.a[0], ",", n.a[1], ")")
	case nCast:
		return e.parts("gobi_cast(", n.a[0], ","+strconv.Itoa(int(n.a[0].typ))+","+strconv.Itoa(int(n.typ))+")")
	case nFunc:
		if n.op == "||" {
			return e.parts("(", n.a[0], " || ", n.a[1], ")")
		}
		if n.op == "coalesce" && len(n.a) == 1 {
			return e.expr(n.a[0])
		}
		b.W(funcNames[n.op])
		return e.each(n.a, ",")
	}
	return unsupported("this expression")
}

// sub writes SELECT ... FROM ... WHERE. Its tables apply their own select
// policies, as they would for the caller's own query.
func (e *env) sub(q *query, before, after string) error {
	in := &env{b: e.b, s: e.s, c: e.c, names: map[*tableRef]string{}, stack: e.stack}
	for k, v := range e.names {
		in.names[k] = v
	}
	for _, r := range q.from {
		in.names[r] = e.b.Alias()
	}
	e.b.W(before)
	if q.sel != nil {
		if err := in.expr(q.sel); err != nil {
			return err
		}
	}
	e.b.W(after)
	for i, r := range q.from {
		e.b.W([]string{" FROM ", ", "}[min(i, 1)])
		if err := in.source(e.s.Tables[r.table], in.names[r], "SELECT"); err != nil {
			return err
		}
	}
	if q.where != nil {
		e.b.W(" WHERE ")
		return in.expr(q.where)
	}
	return nil
}

var funcNames = map[string]string{"coalesce": "coalesce", "nullif": "nullif", "length": "length", "lower": "gobi_lower", "upper": "gobi_upper",
	"btrim": "gobi_trim", "starts_with": "gobi_prefix", "split_part": "gobi_part", "foldername": "gobi_folder", "filename": "gobi_filename",
	"extension": "gobi_extension"}
