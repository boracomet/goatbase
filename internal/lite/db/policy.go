package litedb

import (
	"slices"
	"strconv"
	"strings"
)

// Policy is a row level security policy as it was written.
type Policy struct {
	Table      string
	Name       string
	Permissive bool
	Command    string // ALL, SELECT, INSERT, UPDATE or DELETE
	Roles      []string
	Using      string // "" when absent
	Check      string
	using      *node
	check      *node
	broken     bool
}

type kind uint8

const (
	nLit      kind = iota // val
	nCol                  // ref, col
	nClaims               // auth.jwt()
	nRole                 // auth.role()
	nUID                  // auth.uid()
	nTopic                // realtime.topic()
	nNow                  // now()
	nAnd                  // a...
	nOr                   // a...
	nNot                  // a[0]
	nCmp                  // op a[0] a[1]
	nIs                   // op: "null", "true", "false"; a[0], not
	nLike                 // op: "like", "ilike"; a[0] a[1], not
	nIn                   // a[0], list a[1:], not
	nInQuery              // a[0], sub, not
	nExists               // sub
	nScalar               // sub
	nJSON                 // op "->" or "->>", a[0] a[1]
	nHas                  // jsonb ? text
	nCast                 // a[0] to typ
	nFunc                 // op, a...
	nMath                 // op a[0] a[1]
	nFolder               // storage.foldername(a[0])
	nBetween              // a[0] a[1] a[2], not
	nDistinct             // a[0] a[1], not
)

type node struct {
	k   kind
	op  string
	a   []*node
	typ Type
	val any
	pg  string // type name for messages
	not bool
	ref *tableRef
	col *Column
	sub *query
}

type tableRef struct {
	name  string // as the rest of the query calls it
	table string // key in the schema
}

type query struct {
	sel   *node // nil in EXISTS
	from  []*tableRef
	where *node
}

type scope struct {
	refs []*tableRef
	up   *scope
}

type policyParser struct {
	s     *Schema
	toks  []token
	i     int
	scope *scope
	depth int
}

func (p *policyParser) peek() token {
	if p.i < len(p.toks) {
		return p.toks[p.i]
	}
	return token{}
}

func (p *policyParser) at(n int) token {
	if p.i+n < len(p.toks) {
		return p.toks[p.i+n]
	}
	return token{}
}

func (p *policyParser) next() token {
	t := p.peek()
	p.i++
	return t
}

func (p *policyParser) word(words ...string) bool {
	for n, w := range words {
		if !p.at(n).is(w) {
			return false
		}
	}
	p.i += len(words)
	return true
}

func (p *policyParser) op(s string) bool {
	if p.peek().op(s) {
		p.i++
		return true
	}
	return false
}

func (p *policyParser) want(s string) error {
	if !p.op(s) {
		return p.unexpected()
	}
	return nil
}

func (p *policyParser) unexpected() error {
	t := p.peek()
	if t.k == tEOF {
		return syntaxErr("")
	}
	return syntaxErr(t.s)
}

func unsupported(what string) error {
	e := pgErr("0A000", what+" is not supported in policies of SQLite mode")
	e.Hint = "Rewrite the policy with column references, literals, comparisons, IN, LIKE, EXISTS and the auth.* functions."
	return e
}

// parsePolicyExpr translates a USING or WITH CHECK expression.
func (s *Schema) parsePolicyExpr(t *Table, text string) (*node, error) {
	toks, err := tokenize(text)
	if err != nil {
		return nil, err
	}
	p := &policyParser{s: s, toks: toks, scope: &scope{refs: []*tableRef{{t.short(), t.Name}}}}
	n, err := p.expr()
	if err != nil {
		return nil, err
	}
	if p.i < len(toks) {
		return nil, p.unexpected()
	}
	return p.boolean(n)
}

func (p *policyParser) boolean(n *node) (*node, error) {
	n, err := p.coerce(n, Bool)
	if err != nil {
		return nil, err
	}
	if n.typ != Bool {
		return nil, pgErr("42804", "argument must be type boolean, not type "+n.pg)
	}
	return n, nil
}

// coerce gives an untyped literal the type its context asks for.
func (p *policyParser) coerce(n *node, t Type) (*node, error) {
	if n.typ != Unknown {
		return n, nil
	}
	if n.val == nil {
		return &node{k: nLit, typ: t, pg: pgNames[t]}, nil
	}
	c := Column{Type: t, PGType: pgNames[t]}
	v, err := c.FromText(n.val.(string))
	if err != nil {
		return nil, err
	}
	return &node{k: nLit, typ: t, pg: pgNames[t], val: v}, nil
}

var pgNames = map[Type]string{Unknown: "unknown", Text: "text", UUID: "uuid", Int: "bigint", Num: "numeric", Bool: "boolean", JSON: "jsonb",
	TSTZ: "timestamp with time zone", TS: "timestamp without time zone", Date: "date", Time: "time without time zone", Blob: "bytea"}

func (p *policyParser) expr() (*node, error) {
	if p.depth++; p.depth > 100 {
		return nil, pgErr("54001", "policy expression is nested too deeply")
	}
	defer func() { p.depth-- }()
	return p.list(nOr, "or", func() (*node, error) { return p.list(nAnd, "and", p.negation) })
}

func (p *policyParser) list(k kind, word string, sub func() (*node, error)) (*node, error) {
	n, err := sub()
	if err != nil || !p.peek().is(word) {
		return n, err
	}
	if n, err = p.boolean(n); err != nil {
		return nil, err
	}
	out := &node{k: k, a: []*node{n}, typ: Bool, pg: "boolean"}
	for p.word(word) {
		if n, err = sub(); err != nil {
			return nil, err
		}
		if n, err = p.boolean(n); err != nil {
			return nil, err
		}
		out.a = append(out.a, n)
	}
	return out, nil
}

func (p *policyParser) negation() (*node, error) {
	if !p.word("not") {
		return p.is()
	}
	if p.depth++; p.depth > 100 {
		return nil, pgErr("54001", "policy expression is nested too deeply")
	}
	defer func() { p.depth-- }()
	n, err := p.negation()
	if err != nil {
		return nil, err
	}
	if n, err = p.boolean(n); err != nil {
		return nil, err
	}
	return &node{k: nNot, a: []*node{n}, typ: Bool, pg: "boolean"}, nil
}

func (p *policyParser) is() (*node, error) {
	n, err := p.comparison()
	for err == nil && p.word("is") {
		out := &node{k: nIs, a: []*node{n}, typ: Bool, pg: "boolean", not: p.word("not")}
		switch {
		case p.word("null"):
			out.op = "null"
		case p.word("true"):
			out.op = "true"
		case p.word("false"):
			out.op = "false"
		case p.word("unknown"):
			out.op = "null"
			if out.a[0], err = p.boolean(n); err != nil {
				return nil, err
			}
		case p.word("distinct", "from"):
			r, err := p.comparison()
			if err != nil {
				return nil, err
			}
			if n, r, err = p.sameType("=", n, r); err != nil {
				return nil, err
			}
			n = &node{k: nDistinct, a: []*node{n, r}, typ: Bool, pg: "boolean", not: out.not}
			continue
		default:
			return nil, p.unexpected()
		}
		if out.op == "true" || out.op == "false" {
			if out.a[0], err = p.boolean(n); err != nil {
				return nil, err
			}
		}
		n = out
	}
	return n, err
}

func opMissing(l, op, r string) error {
	e := pgErr("42883", "operator does not exist: "+l+" "+op+" "+r)
	e.Hint = "No operator matches the given name and argument types. You might need to add explicit type casts."
	return e
}

func class(t Type) Type {
	if t == Num {
		return Int
	}
	return t
}

// sameType makes both sides comparable or refuses like PostgreSQL.
func (p *policyParser) sameType(op string, l, r *node) (*node, *node, error) {
	var err error
	if l.typ == Unknown && r.typ == Unknown {
		if l, err = p.coerce(l, Text); err != nil {
			return nil, nil, err
		}
	}
	lt, rt := r.typ, l.typ
	if lt == Int && l.val != nil {
		lt = Num
	}
	if rt == Int && r.val != nil {
		rt = Num
	}
	if l, err = p.coerce(l, lt); err != nil {
		return nil, nil, err
	}
	if r, err = p.coerce(r, rt); err != nil {
		return nil, nil, err
	}
	if class(l.typ) != class(r.typ) {
		return nil, nil, opMissing(l.pg, op, r.pg)
	}
	if l.typ == JSON || l.typ == Blob {
		return nil, nil, unsupported("comparing " + l.pg + " values")
	}
	if l.typ == Bool && op != "=" && op != "<>" {
		return nil, nil, unsupported("ordering booleans")
	}
	return l, r, nil
}

func (p *policyParser) comparison() (*node, error) {
	n, err := p.special()
	if err != nil {
		return nil, err
	}
	t := p.peek()
	if t.k != tOp {
		return n, nil
	}
	op := t.s
	switch op {
	case "!=":
		op = "<>"
	case "=", "<>", "<", ">", "<=", ">=":
	default:
		return n, nil
	}
	p.i++
	for _, w := range []string{"any", "some", "all"} {
		if p.peek().is(w) && p.at(1).op("(") {
			if op == "=" && w != "all" || op == "<>" && w == "all" {
				p.i++
				return p.any(n, op == "<>")
			}
			return nil, unsupported(op + " " + w)
		}
	}
	r, err := p.special()
	if err != nil {
		return nil, err
	}
	if q := p.peek(); q.k == tOp && slices.Contains([]string{"=", "<>", "!=", "<", ">", "<=", ">="}, q.s) {
		return nil, syntaxErr(q.s)
	}
	if n, r, err = p.sameType(op, n, r); err != nil {
		return nil, err
	}
	return &node{k: nCmp, op: op, a: []*node{n, r}, typ: Bool, pg: "boolean"}, nil
}

// any reads "= any (array[...])" and "= any (select ...)".
func (p *policyParser) any(l *node, not bool) (*node, error) {
	if err := p.want("("); err != nil {
		return nil, err
	}
	if p.peek().is("select") {
		return p.inQuery(l, not)
	}
	wrapped := p.op("(")
	if wrapped && p.peek().is("select") {
		return nil, unsupported("ANY over an array from a query")
	}
	if !p.word("array") {
		return nil, unsupported("ANY over anything but ARRAY[...] or a query")
	}
	if err := p.want("["); err != nil {
		return nil, err
	}
	n, err := p.in(l, not, "]")
	if err != nil {
		return nil, err
	}
	if p.op("::") {
		t, pg, err := p.typeName()
		if err != nil {
			return nil, err
		}
		if !p.op("[") || !p.op("]") || class(t) != class(l.typ) {
			return nil, unsupported("casting an array to " + pg)
		}
	}
	if wrapped {
		if err = p.want(")"); err != nil {
			return nil, err
		}
	}
	return n, p.want(")")
}

func (p *policyParser) in(l *node, not bool, end string) (*node, error) {
	out := &node{k: nIn, typ: Bool, pg: "boolean", not: not}
	var items []*node
	for {
		r, err := p.expr()
		if err != nil {
			return nil, err
		}
		if l, r, err = p.sameType("=", l, r); err != nil {
			return nil, err
		}
		items = append(items, r)
		if p.op(end) {
			break
		}
		if err = p.want(","); err != nil {
			return nil, err
		}
	}
	out.a = append([]*node{l}, items...)
	return out, nil
}

func (p *policyParser) inQuery(l *node, not bool) (*node, error) {
	q, err := p.query(true)
	if err != nil {
		return nil, err
	}
	if l, q.sel, err = p.sameType("=", l, q.sel); err != nil {
		return nil, err
	}
	return &node{k: nInQuery, a: []*node{l}, sub: q, typ: Bool, pg: "boolean", not: not}, nil
}

func (p *policyParser) text(n *node, op string) (*node, error) {
	n, err := p.coerce(n, Text)
	if err != nil {
		return nil, err
	}
	if n.typ != Text {
		return nil, opMissing(n.pg, op, "text")
	}
	return n, nil
}

// special handles BETWEEN, IN and LIKE.
func (p *policyParser) special() (*node, error) {
	n, err := p.other()
	if err != nil {
		return nil, err
	}
	start := p.i
	not := p.word("not")
	switch {
	case p.word("in"):
		if err = p.want("("); err != nil {
			return nil, err
		}
		if p.peek().is("select") {
			return p.inQuery(n, not)
		}
		return p.in(n, not, ")")
	case p.word("like"), p.word("ilike"):
		op := p.toks[p.i-1].s
		return p.like(n, op, not)
	case p.word("between"):
		lo, err := p.other()
		if err != nil {
			return nil, err
		}
		if !p.word("and") {
			return nil, p.unexpected()
		}
		hi, err := p.other()
		if err != nil {
			return nil, err
		}
		a, lo, err := p.sameType(">=", n, lo)
		if err != nil {
			return nil, err
		}
		if a, hi, err = p.sameType("<=", a, hi); err != nil {
			return nil, err
		}
		return &node{k: nBetween, a: []*node{a, lo, hi}, typ: Bool, pg: "boolean", not: not}, nil
	}
	if p.i = start; not {
		return nil, p.unexpected()
	}
	for _, o := range [][3]string{{"~~", "like", ""}, {"~~*", "ilike", ""}, {"!~~", "like", "not"}, {"!~~*", "ilike", "not"}} {
		if p.op(o[0]) {
			return p.like(n, o[1], o[2] != "")
		}
	}
	return n, nil
}

func (p *policyParser) like(n *node, op string, not bool) (*node, error) {
	sym := map[string]string{"like": "~~", "ilike": "~~*"}[op]
	if p.peek().is("any") || p.peek().is("all") {
		return nil, unsupported(op + " any")
	}
	r, err := p.other()
	if err != nil {
		return nil, err
	}
	if n, err = p.text(n, sym); err != nil {
		return nil, err
	}
	if r, err = p.text(r, sym); err != nil {
		return nil, err
	}
	if p.peek().is("escape") {
		return nil, unsupported("ESCAPE")
	}
	return &node{k: nLike, op: op, a: []*node{n, r}, typ: Bool, pg: "boolean", not: not}, nil
}

// other handles ||, ->, ->> and ?, which bind weaker than arithmetic.
func (p *policyParser) other() (*node, error) {
	n, err := p.sum()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		switch {
		case t.op("||"):
			p.i++
			r, err := p.sum()
			if err != nil {
				return nil, err
			}
			// text || anything is text; both sides are turned into text.
			if n.typ != Text && n.typ != Unknown && r.typ != Text && r.typ != Unknown {
				return nil, opMissing(n.pg, "||", r.pg)
			}
			if n, err = p.cast(n, Text, "text"); err != nil {
				return nil, err
			}
			if r, err = p.cast(r, Text, "text"); err != nil {
				return nil, err
			}
			n = &node{k: nFunc, op: "||", a: []*node{n, r}, typ: Text, pg: "text"}
		case t.op("->"), t.op("->>"):
			p.i++
			r, err := p.sum()
			if err != nil {
				return nil, err
			}
			if n.typ != JSON {
				return nil, opMissing(n.pg, t.s, r.pg)
			}
			if r.typ != Int {
				if r, err = p.text(r, t.s); err != nil {
					return nil, err
				}
			}
			if r.k != nLit || r.val == nil {
				return nil, unsupported("a computed JSON key")
			}
			n = &node{k: nJSON, op: t.s, a: []*node{n, r}, typ: JSON, pg: "jsonb"}
			if t.s == "->>" {
				n.typ, n.pg = Text, "text"
			}
		case t.k == tParam && t.s == "?":
			p.i++
			r, err := p.sum()
			if err != nil {
				return nil, err
			}
			if n.typ != JSON {
				return nil, opMissing(n.pg, "?", r.pg)
			}
			if r, err = p.text(r, "?"); err != nil {
				return nil, err
			}
			n = &node{k: nHas, a: []*node{n, r}, typ: Bool, pg: "boolean"}
		case t.k == tParam:
			return nil, syntaxErr(t.s)
		case t.k == tOp && slices.Contains([]string{"#>", "#>>", "@>", "<@", "?|", "?&", "~", "!", "&", "|", "#", "<<", ">>", "@", "^"}, t.s):
			return nil, unsupported("the operator " + t.s)
		default:
			return n, nil
		}
	}
}

func (p *policyParser) sum() (*node, error) {
	return p.math([]string{"+", "-"}, func() (*node, error) { return p.math([]string{"*", "/", "%"}, p.unary) })
}

func (p *policyParser) math(ops []string, sub func() (*node, error)) (*node, error) {
	n, err := sub()
	for err == nil && p.peek().k == tOp && slices.Contains(ops, p.peek().s) {
		op := p.next().s
		var r *node
		if r, err = sub(); err != nil {
			return nil, err
		}
		if op == "/" || op == "%" {
			return nil, unsupported("the operator " + op)
		}
		if n.typ == Unknown || r.typ == Unknown || class(n.typ) != Int || class(r.typ) != Int {
			return nil, unsupported("arithmetic on anything but numbers")
		}
		t := n.typ
		if r.typ == Num {
			t = Num
		}
		n = &node{k: nMath, op: op, a: []*node{n, r}, typ: t, pg: pgNames[t]}
	}
	return n, err
}

func (p *policyParser) unary() (*node, error) {
	if p.op("-") {
		n, err := p.unary()
		if err != nil {
			return nil, err
		}
		if n.k == nLit {
			switch v := n.val.(type) {
			case int64:
				return &node{k: nLit, typ: Int, pg: "bigint", val: -v}, nil
			case float64:
				return &node{k: nLit, typ: Num, pg: "numeric", val: -v}, nil
			}
		}
		return nil, unsupported("a negated expression")
	}
	n, err := p.primary()
	for err == nil {
		switch {
		case p.op("::"):
			t, pg, e := p.typeName()
			if e != nil {
				return nil, e
			}
			if p.peek().op("[") {
				return nil, unsupported("an array type")
			}
			n, err = p.cast(n, t, pg)
		case p.peek().op("["):
			p.i++
			t := p.next()
			i, e := strconv.Atoi(t.s)
			if n.k != nFolder || t.k != tNumber || e != nil {
				return nil, unsupported("an array element")
			}
			if err = p.want("]"); err != nil {
				return nil, err
			}
			n = &node{k: nFunc, op: "foldername", a: []*node{n.a[0], {k: nLit, typ: Int, val: int64(i)}}, typ: Text, pg: "text"}
		default:
			return n, nil
		}
	}
	return n, err
}

func (p *policyParser) typeName() (Type, string, error) {
	t := p.next()
	if !t.name() {
		p.i--
		return 0, "", p.unexpected()
	}
	name := t.s
	if name == "pg_catalog" && p.op(".") {
		name = p.next().s
	}
	switch {
	case name == "double" && p.word("precision"):
		name = "double precision"
	case name == "character" && p.word("varying"):
		name = "character varying"
	case (name == "timestamp" || name == "time") && p.word("with", "time", "zone"):
		name += " with time zone"
	case (name == "timestamp" || name == "time") && p.word("without", "time", "zone"):
	}
	if p.peek().op("(") {
		return 0, "", unsupported("a type with a length")
	}
	ty, pg, _, known := typeOf(name)
	if !known {
		return 0, "", unsupported(`the type "` + name + `"`)
	}
	return ty, pg, nil
}

func (p *policyParser) cast(n *node, t Type, pg string) (*node, error) {
	if n.typ == Unknown {
		n, err := p.coerce(n, t)
		if err != nil {
			return nil, err
		}
		c := *n
		c.pg = pg
		return &c, nil
	}
	if n.typ == t {
		c := *n
		if c.pg = pg; n.pg == pg || t == Text || t == JSON {
			return &c, nil
		}
	}
	ok := false
	switch t {
	case Text:
		ok = n.typ == UUID || n.typ == Int || n.typ == Bool
	case Int, Num, Bool, UUID, TSTZ, Date:
		ok = n.typ == Text || class(n.typ) == Int && class(t) == Int
	}
	if !ok {
		return nil, unsupported("a cast from " + n.pg + " to " + pg)
	}
	return &node{k: nCast, a: []*node{n}, typ: t, pg: pg}, nil
}

func (p *policyParser) primary() (*node, error) {
	t := p.peek()
	switch t.k {
	case tString:
		p.i++
		return &node{k: nLit, typ: Unknown, pg: "unknown", val: t.s}, nil
	case tNumber:
		p.i++
		if i, err := strconv.ParseInt(t.s, 10, 64); err == nil {
			return &node{k: nLit, typ: Int, pg: "integer", val: i}, nil
		}
		f, err := strconv.ParseFloat(t.s, 64)
		if err != nil || strings.ContainsAny(t.s, "xX_") {
			return nil, syntaxErr(t.s)
		}
		return &node{k: nLit, typ: Num, pg: "numeric", val: f}, nil
	case tOp:
		if t.s != "(" {
			return nil, syntaxErr(t.s)
		}
		p.i++
		if p.peek().is("select") {
			q, err := p.query(true)
			if err != nil {
				return nil, err
			}
			if len(q.from) == 0 {
				return q.sel, nil // (select auth.uid())
			}
			return &node{k: nScalar, sub: q, typ: q.sel.typ, pg: q.sel.pg}, nil
		}
		n, err := p.expr()
		if err != nil {
			return nil, err
		}
		if p.peek().op(",") {
			return nil, unsupported("a row value")
		}
		return n, p.want(")")
	case tIdent, tQuoted:
		return p.named()
	}
	return nil, p.unexpected()
}

func call(name string, typ Type, a ...*node) *node {
	return &node{k: nFunc, op: name, a: a, typ: typ, pg: pgNames[typ]}
}

// Words that start something this parser does not know.
var reserved = []string{"case", "row", "array", "interval", "select", "from", "where", "and", "or", "in", "is", "like", "ilike", "between", "with",
	"union", "group", "order", "having", "limit", "offset", "on", "join", "left", "right", "full", "cross", "inner", "outer", "natural", "using",
	"distinct", "all", "any", "some", "window", "collate", "extract", "overlaps", "similar", "values", "user", "session_user"}

func (p *policyParser) named() (*node, error) {
	t := p.next()
	if t.k == tIdent {
		switch t.s {
		case "true", "false":
			v := int64(0)
			if t.s == "true" {
				v = 1
			}
			return &node{k: nLit, typ: Bool, pg: "boolean", val: v}, nil
		case "null":
			return &node{k: nLit, typ: Unknown, pg: "unknown"}, nil
		case "current_timestamp":
			return &node{k: nNow, typ: TSTZ, pg: pgNames[TSTZ]}, nil
		case "current_date":
			return &node{k: nNow, typ: Date, pg: "date"}, nil
		case "current_user", "current_role":
			return &node{k: nRole, typ: Text, pg: "text"}, nil
		case "exists":
			if err := p.want("("); err != nil {
				return nil, err
			}
			if !p.peek().is("select") {
				return nil, p.unexpected()
			}
			q, err := p.query(false)
			if err != nil {
				return nil, err
			}
			return &node{k: nExists, sub: q, typ: Bool, pg: "boolean"}, nil
		case "cast":
			if err := p.want("("); err != nil {
				return nil, err
			}
			n, err := p.expr()
			if err != nil {
				return nil, err
			}
			if !p.word("as") {
				return nil, p.unexpected()
			}
			ty, pg, err := p.typeName()
			if err != nil {
				return nil, err
			}
			if n, err = p.cast(n, ty, pg); err != nil {
				return nil, err
			}
			return n, p.want(")")
		}
		if slices.Contains(reserved, t.s) && !p.peek().op(".") {
			return nil, unsupported(strings.ToUpper(t.s))
		}
	}
	parts := []string{t.s}
	for p.op(".") {
		q := p.next()
		if q.op("*") {
			return nil, unsupported("a whole row")
		}
		if !q.name() {
			p.i--
			return nil, p.unexpected()
		}
		parts = append(parts, q.s)
	}
	if !p.op("(") {
		return p.column(parts)
	}
	var args []*node
	if !p.op(")") {
		for {
			n, err := p.expr()
			if err != nil {
				return nil, err
			}
			args = append(args, n)
			if p.op(")") {
				break
			}
			if err = p.want(","); err != nil {
				return nil, err
			}
		}
	}
	return p.function(strings.Join(parts, "."), args)
}

func (p *policyParser) function(name string, args []*node) (*node, error) {
	name = strings.TrimPrefix(name, "pg_catalog.")
	texts := func(n int) error {
		if len(args) != n {
			return pgErr("42883", "function "+name+" does not take "+strconv.Itoa(len(args))+" arguments")
		}
		for i := range args {
			a, err := p.coerce(args[i], Text)
			if err != nil {
				return err
			}
			if a.typ != Text {
				return pgErr("42883", "function "+name+"("+a.pg+") does not exist")
			}
			args[i] = a
		}
		return nil
	}
	var out *node
	var err error
	switch name {
	case "auth.uid":
		err, out = texts(0), &node{k: nUID, typ: UUID, pg: "uuid"}
	case "auth.role":
		err, out = texts(0), &node{k: nRole, typ: Text, pg: "text"}
	case "auth.jwt":
		err, out = texts(0), &node{k: nClaims, typ: JSON, pg: "jsonb"}
	case "auth.email":
		err = texts(0)
		out = &node{k: nJSON, op: "->>", typ: Text, pg: "text", a: []*node{{k: nClaims, typ: JSON}, {k: nLit, typ: Text, val: "email"}}}
	case "realtime.topic":
		err, out = texts(0), &node{k: nTopic, typ: Text, pg: "text"}
	case "now", "transaction_timestamp", "statement_timestamp":
		err, out = texts(0), &node{k: nNow, typ: TSTZ, pg: pgNames[TSTZ]}
	case "lower", "upper", "btrim":
		err, out = texts(1), call(name, Text, args...)
	case "trim":
		err, out = texts(1), call("btrim", Text, args...)
	case "length", "char_length":
		err, out = texts(1), call("length", Int, args...)
	case "starts_with":
		err, out = texts(2), call(name, Bool, args...)
	case "split_part":
		if len(args) != 3 || args[2].typ != Int || args[2].k != nLit || args[2].val.(int64) < 1 {
			return nil, unsupported("split_part without a literal position")
		}
		last := args[2]
		args = args[:2]
		err, out = texts(2), call(name, Text, append(args[:2:2], last)...)
	case "coalesce", "nullif":
		if len(args) < 1 || name == "nullif" && len(args) != 2 {
			return nil, syntaxErr(")")
		}
		t := Text
		for _, a := range args {
			if a.typ != Unknown {
				t = a.typ
				break
			}
		}
		for i := range args {
			if args[i], err = p.coerce(args[i], t); err != nil {
				return nil, err
			}
			if class(args[i].typ) != class(t) {
				return nil, pgErr("42804", strings.ToUpper(name)+" types "+pgNames[t]+" and "+args[i].pg+" cannot be matched")
			}
		}
		if name == "nullif" && (t == JSON || t == Blob) {
			return nil, unsupported("nullif on " + pgNames[t])
		}
		out = call(name, t, args...)
	case "storage.foldername":
		err, out = texts(1), &node{k: nFolder, a: args, typ: Blob, pg: "text[]"}
	case "storage.filename", "storage.extension":
		err, out = texts(1), call(strings.TrimPrefix(name, "storage."), Text, args...)
	default:
		return nil, unsupported("the function " + name + "()")
	}
	return out, err
}

func (p *policyParser) column(parts []string) (*node, error) {
	name, tbl := parts[len(parts)-1], ""
	switch len(parts) {
	case 1:
	case 2:
		tbl = parts[0]
	case 3:
		if tbl = parts[1]; parts[0] != "public" {
			tbl = parts[0] + "." + parts[1]
		}
	default:
		return nil, syntaxErr(".")
	}
	known := false
	for sc := p.scope; sc != nil; sc = sc.up {
		var found *node
		for _, r := range sc.refs {
			if tbl != "" && tbl != r.name && tbl != r.table {
				continue
			}
			known = true
			c := p.s.Tables[r.table].Column(name)
			if c == nil {
				continue
			}
			if found != nil {
				return nil, pgErr("42702", `column reference "`+name+`" is ambiguous`)
			}
			found = &node{k: nCol, ref: r, col: c, typ: c.Type, pg: c.PGType}
		}
		if found != nil {
			return found, nil
		}
		if known && tbl != "" {
			break
		}
	}
	if tbl != "" && !known {
		return nil, pgErr("42P01", `missing FROM-clause entry for table "`+tbl+`"`)
	}
	if tbl != "" {
		return nil, pgErr("42703", "column "+tbl+"."+name+" does not exist")
	}
	return nil, pgErr("42703", `column "`+name+`" does not exist`)
}

// query reads a subquery up to and including its closing parenthesis.
func (p *policyParser) query(needValue bool) (*query, error) {
	if p.depth++; p.depth > 100 {
		return nil, pgErr("54001", "policy expression is nested too deeply")
	}
	defer func() { p.depth-- }()
	p.i++ // select
	p.word("distinct")
	// The FROM list names what the select list may use, so read it first.
	selStart, level := p.i, 0
	for ; ; p.i++ {
		t := p.peek()
		if t.k == tEOF {
			return nil, syntaxErr("")
		}
		if level == 0 && (t.is("from") || t.op(")")) {
			break
		}
		if t.op("(") || t.op("[") {
			level++
		} else if t.op(")") || t.op("]") {
			level--
		}
	}
	q := &query{}
	sc := &scope{up: p.scope}
	p.scope = sc
	defer func() { p.scope = sc.up }()
	selEnd := p.i
	and := func() error {
		n, err := p.expr()
		if err != nil {
			return err
		}
		if n, err = p.boolean(n); err != nil {
			return err
		}
		if q.where != nil {
			n = &node{k: nAnd, a: []*node{q.where, n}, typ: Bool, pg: "boolean"}
		}
		q.where = n
		return nil
	}
	if p.word("from") {
		for {
			r, err := p.table()
			if err != nil {
				return nil, err
			}
			for _, o := range sc.refs {
				if o.name == r.name {
					return nil, pgErr("42712", `table name "`+r.name+`" specified more than once`)
				}
			}
			sc.refs = append(sc.refs, r)
			if len(sc.refs) > 1 && p.word("on") {
				if err := and(); err != nil {
					return nil, err
				}
			}
			if p.op(",") || p.word("join") || p.word("inner", "join") {
				continue
			}
			break
		}
		q.from = sc.refs
	}
	if p.word("where") {
		if err := and(); err != nil {
			return nil, err
		}
	}
	if p.peek().is("limit") && !needValue && p.at(1).s == "1" {
		p.i += 2
	}
	if !p.peek().op(")") {
		if t := p.peek(); t.k == tIdent {
			return nil, unsupported(strings.ToUpper(t.s) + " in a subquery")
		}
		return nil, p.unexpected()
	}
	end := p.i + 1
	p.i = selStart
	if !needValue { // the select list of EXISTS has no effect
		p.i = end
		if len(q.from) == 0 {
			return nil, unsupported("EXISTS without FROM")
		}
		return q, nil
	}
	n, err := p.expr()
	if err != nil {
		return nil, err
	}
	if n.typ == Unknown {
		if n, err = p.coerce(n, Text); err != nil {
			return nil, err
		}
	}
	if p.i < selEnd && p.word("as") {
		p.i++
	}
	if p.i != selEnd {
		return nil, p.unexpected()
	}
	if len(q.from) == 0 && q.where != nil {
		return nil, unsupported("WHERE without FROM")
	}
	q.sel, p.i = n, end
	return q, nil
}

func (p *policyParser) table() (*tableRef, error) {
	t := p.next()
	if !t.name() {
		p.i--
		return nil, p.unexpected()
	}
	name := t.s
	if p.op(".") {
		if name = p.next().s; t.s != "public" {
			name = t.s + "." + name
		}
	}
	if p.peek().op("(") {
		return nil, unsupported("a function in FROM")
	}
	tb := p.s.Tables[name]
	if tb != nil && (strings.HasPrefix(name, "auth.") || tb.Virtual) {
		return nil, pgErr("42501", "permission denied for table "+tb.short())
	}
	if tb == nil {
		return nil, pgErr("42P01", `relation "`+name+`" does not exist`)
	}
	r := &tableRef{name: tb.short(), table: name}
	if p.word("as") {
		r.name = p.next().s
	} else if n := p.peek(); n.k == tQuoted || n.k == tIdent && !slices.Contains(reserved, n.s) {
		r.name = p.next().s
	}
	return r, nil
}
