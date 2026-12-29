package rest

import (
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

type jsonOp struct {
	text bool // ->> instead of ->
	idx  bool // array index, val is signed
	val  string
}

type field struct {
	name string
	path []jsonOp
}

type opKind uint8

const (
	opSimple opKind = iota
	opQuant         // may carry any/all
	opIn
	opIs
	opDistinct
	opFts
)

type opExpr struct {
	not   bool
	kind  opKind
	sql   string // whitelisted SQL operator or IS operand
	quant string // "", "ANY" or "ALL"
	lang  *string
	val   string
	list  []string
}

type filter struct {
	field field
	op    opExpr
}

type logicTree struct {
	filter *filter // leaf
	not    bool
	op     string // " AND " or " OR "
	kids   []logicTree
}

type orderTerm struct {
	rel   string // order by a column of an embedded resource
	field field
	dir   string
	nulls string
}

type selKind uint8

const (
	selField selKind = iota
	selRel
	selSpread
)

type selectItem struct {
	kind  selKind
	field field // for relations only the name is used
	alias *string
	cast  *string
	agg   string
	aggC  *string
	hint  *string
	join  string // "", "inner" or "left"
	kids  []selectItem
}

type pathed[T any] struct {
	path []string
	val  T
}

type param struct{ name, val string }

type queryParams struct {
	canonical  string
	params     []param // RPC arguments
	ranges     map[string]rng
	order      []pathed[[]orderTerm]
	logic      []pathed[logicTree]
	columns    []string
	hasColumns bool
	sel        []selectItem
	filters    []pathed[filter]
	filterKeys []string // names of the filters as sent
	onConflict []string
	hasOnConfl bool
}

type embedParam struct {
	hint string
	join string
}

var (
	ws        = many(oneOf(" \t"))
	delimiter = label(char('.'), "delimiter (.)")
	comma     = lexeme(char(','))

	quotedValue = text(between(char('"'), char('"'), many(or(noneOf(`\"`), then(char('\\'), anyChar)))))

	identChar  = or(letter, digit, oneOf("_ $"))
	identifier = mapP(text(many1(identChar)), strings.TrimSpace)
	fieldName  = label(or(quotedValue, sepByDash(identifier)), "field name (* or [a..z0..9_$])")

	jsonKeyIdent = mapP(text(many1(noneOf("(-:.,>)"))), strings.TrimSpace)
	jsonKeyName  = label(or(quotedValue, sepByDash(jsonKeyIdent)), "any non reserved character different from: .,>()")
	jsonPath     = manyErr(bind(or(as(try(str("->>")), true), as(try(str("->")), false)), func(t bool) parser[jsonOp] {
		return mapP(jsonOperand, func(o jsonOp) jsonOp { o.text = t; return o })
	}), true)
	jsonIdxEnd = or(try(lookAhead(str("->"))), try(lookAhead(str("::"))), try(lookAhead(str("."))), try(lookAhead(str(","))), try(eof))
	jsonIdx    = bind(or(char('-'), pure('+')), func(sign rune) parser[jsonOp] {
		return skip(mapP(many1(digit), func(d []rune) jsonOp { return jsonOp{idx: true, val: string(sign) + string(d)} }), jsonIdxEnd)
	})
	jsonOperand = or(try(jsonIdx), try(mapP(jsonKeyName, func(k string) jsonOp { return jsonOp{val: k} })))
	noPath      = pure[[]jsonOp](nil)
	fieldP      = lexeme(fieldAndPath)

	fieldAndPath = bind(fieldName, func(n string) parser[field] {
		return mapP(or(jsonPath, noPath), func(p []jsonOp) field { return field{n, p} })
	})

	treePath = bind(sepBy1(fieldName, delimiter), func(p []string) parser[pathed[field]] {
		return mapP(or(jsonPath, noPath), func(j []jsonOp) pathed[field] {
			return pathed[field]{p[:len(p)-1], field{p[len(p)-1], j}}
		})
	})

	aliasP = optional(try(skip(fieldName, then(char(':'), notFollowedBy(char(':'))))))
	castP  = optional(then(str("::"), identifier))

	embedParamP = then(char('!'), or(
		as(try(str("left")), embedParam{join: "left"}),
		as(try(str("inner")), embedParam{join: "inner"}),
		try(mapP(fieldName, func(h string) embedParam { return embedParam{hint: h} })),
	))
	embedParams = bind(optional(embedParamP), func(a *embedParam) parser[[2]*embedParam] {
		return mapP(optional(embedParamP), func(b *embedParam) [2]*embedParam { return [2]*embedParam{a, b} })
	})

	selEnd   = or(try(lookAhead(str(")"))), try(lookAhead(str(","))), try(eof))
	aggNames = or(str("sum"), str("avg"), str("count"), try(str("max")), try(str("min")))

	relationSelect = lexeme(bind(aliasP, func(alias *string) parser[selectItem] {
		return bind(fieldName, func(n string) parser[selectItem] {
			if n == "count" {
				return fail[selectItem]()
			}
			return relationTail(selectItem{kind: selRel, field: field{name: n}, alias: alias})
		})
	}))
	spreadSelect = lexeme(bind(then(str("..."), fieldName), func(n string) parser[selectItem] {
		return relationTail(selectItem{kind: selSpread, field: field{name: n}})
	}))
	fieldSelect = lexeme(or(
		try(skip(as(str("*"), selectItem{field: field{name: "*"}}), selEnd)),
		try(bind(aliasP, func(alias *string) parser[selectItem] {
			return skip(mapP(then(str("count()"), castP), func(c *string) selectItem {
				return selectItem{field: field{name: "*"}, agg: "COUNT", aggC: c, alias: alias}
			}), selEnd)
		})),
		bind(aliasP, func(alias *string) parser[selectItem] {
			return bind(fieldP, func(f field) parser[selectItem] {
				return bind(castP, func(cast *string) parser[selectItem] {
					return bind(optional(try(skip(then(char('.'), aggNames), str("()")))), func(agg *string) parser[selectItem] {
						return skip(mapP(castP, func(ac *string) selectItem {
							it := selectItem{field: f, cast: cast, aggC: ac, alias: alias}
							if agg != nil {
								it.agg = strings.ToUpper(*agg)
							}
							return it
						}), selEnd)
					})
				})
			})
		}),
	))

	listElement = or(try(skip(quotedValue, notFollowedBy(noneOf(",)")))), text(many(noneOf(",)"))))
	listVal     = between(lexeme(char('(')), lexeme(char(')')), sepBy1(listElement, char(',')))

	singleVal = text(many(anyChar))
	pgArray   = bind(str("{"), func(string) parser[string] {
		return bind(text(many(noneOf("{}"))), func(b string) parser[string] { return as(str("}"), "{"+b+"}") })
	})
	logicSingleVal = or(try(skip(quotedValue, notFollowedBy(noneOf(",)")))), try(pgArray), text(many(noneOf(",)"))))

	filterOp = opExprP(singleVal)
	logicOp  = opExprP(logicSingleVal)

	logicFilter = bind(skip(fieldP, delimiter), func(f field) parser[logicTree] {
		return mapP(logicOp, func(o opExpr) logicTree { return logicTree{filter: &filter{f, o}} })
	})
	negation  = label(or(as(try(then(str("not"), delimiter)), true), pure(false)), "negation operator (not)")
	logicName = label(or(as(try(str("and")), " AND "), as(str("or"), " OR ")), "logic operator (and, or)")

	orderEnd = or(try(lookAhead(char(','))), try(eof))
	orderDir = or(as(try(then(delimiter, str("asc"))), "ASC"), as(try(then(delimiter, str("desc"))), "DESC"))
	orderNul = or(as(try(then(delimiter, str("nullsfirst"))), "NULLS FIRST"), as(try(then(delimiter, str("nullslast"))), "NULLS LAST"))
	orderP   = sepBy1(lexeme(or(
		try(bind(fieldName, func(rel string) parser[orderTerm] {
			return bind(between(char('('), char(')'), fieldP), func(f field) parser[orderTerm] { return orderTail(orderTerm{rel: rel, field: f}) })
		})),
		bind(fieldP, func(f field) parser[orderTerm] { return orderTail(orderTerm{field: f}) }),
	)), char(','))

	columnsP  = sepBy1(fieldName, comma)
	logicPath = sepBy1(fieldName, delimiter)
)

func lexeme[T any](p parser[T]) parser[T] { return skip(then(ws, p), ws) }

func sepByDash(p parser[string]) parser[string] {
	dash := try(then(char('-'), notFollowedBy(char('>'))))
	return mapP(sepBy1(p, dash), func(s []string) string { return strings.Join(s, "-") })
}

func relationTail(it selectItem) parser[selectItem] {
	return skip(mapP(embedParams, func(ps [2]*embedParam) selectItem {
		for _, p := range ps {
			if p == nil {
				continue
			}
			if p.join != "" {
				if it.join == "" {
					it.join = p.join
				}
			} else if it.hint == nil {
				it.hint = &p.hint
			}
		}
		return it
	}), try(lookAhead(str("("))))
}

// selectForest is recursive, hence a function.
func selectForest(in []rune, pos int) result[[]selectItem] {
	nested := func(head parser[selectItem]) parser[selectItem] {
		return bind(head, func(it selectItem) parser[selectItem] {
			return mapP(between(char('('), char(')'), parser[[]selectItem](selectForest)), func(k []selectItem) selectItem {
				it.kids = k
				return it
			})
		})
	}
	return sepBy(or(nested(try(spreadSelect)), nested(try(relationSelect)), fieldSelect), comma)(in, pos)
}

func orderTail(t orderTerm) parser[orderTerm] {
	return bind(optional(orderDir), func(d *string) parser[orderTerm] {
		return mapP(or(skip(optional(orderNul), orderEnd), as(orderEnd, (*string)(nil))), func(n *string) orderTerm {
			if d != nil {
				t.dir = *d
			}
			if n != nil {
				t.nulls = *n
			}
			return t
		})
	})
}

func logicTreeP(in []rune, pos int) result[logicTree] {
	return or(try(logicFilter), bind(negation, func(not bool) parser[logicTree] {
		return bind(logicName, func(op string) parser[logicTree] {
			return mapP(between(lexeme(char('(')), lexeme(char(')')), sepBy1(parser[logicTree](logicTreeP), comma)),
				func(k []logicTree) logicTree { return logicTree{not: not, op: op, kids: k} })
		})
	}))(in, pos)
}

func ciStr(s string) parser[string] {
	p := pure("")
	for _, c := range s {
		one := or(char(c), char(unicode.ToUpper(c)))
		p = skip(p, one)
	}
	return p
}

// names tries each alternative in order and yields its SQL form.
func names(pairs ...string) parser[string] {
	var ps []parser[string]
	for i := 0; i < len(pairs); i += 2 {
		ps = append(ps, as(try(str(pairs[i])), pairs[i+1]))
	}
	return or(ps...)
}

func opExprP(val parser[string]) parser[opExpr] {
	withVal := func(o opExpr) parser[opExpr] {
		return then(delimiter, mapP(val, func(v string) opExpr { o.val = v; return o }))
	}
	in := then(try(then(str("in"), delimiter)), mapP(listVal, func(l []string) opExpr { return opExpr{kind: opIn, list: l} }))
	isVal := label(or(
		as(try(ciStr("null")), "NULL"), as(try(ciStr("not_null")), "NOT NULL"), as(try(ciStr("true")), "TRUE"),
		as(try(ciStr("false")), "FALSE"), as(try(ciStr("unknown")), "UNKNOWN"),
	), "isVal: (null, not_null, true, false, unknown)")
	is := then(try(then(str("is"), delimiter)), mapP(isVal, func(v string) opExpr { return opExpr{kind: opIs, sql: v} }))
	dist := then(try(then(str("isdistinct"), delimiter)), mapP(val, func(v string) opExpr { return opExpr{kind: opDistinct, val: v} }))
	fts := bind(names("fts", "to_tsquery", "plfts", "plainto_tsquery", "phfts", "phraseto_tsquery", "wfts", "websearch_to_tsquery"),
		func(f string) parser[opExpr] {
			return bind(optional(try(between(char('('), char(')'), identifier))), func(l *string) parser[opExpr] {
				return withVal(opExpr{kind: opFts, sql: f, lang: l})
			})
		})
	simple := bind(label(names("neq", "<>", "cs", "@>", "cd", "<@", "ov", "&&", "sl", "<<", "sr", ">>", "nxr", "&<", "nxl", "&>", "adj", "-|-"),
		"unknown single value operator"), func(o string) parser[opExpr] { return withVal(opExpr{kind: opSimple, sql: o}) })
	quant := bind(label(names("eq", "=", "gte", ">=", "gt", ">", "lte", "<=", "lt", "<", "like", "like", "ilike", "ilike", "match", "~", "imatch", "~*"),
		"unknown single value operator"), func(o string) parser[opExpr] {
		anyAll := or(as(try(str("any")), "ANY"), as(str("all"), "ALL"))
		return bind(optional(try(between(char('('), char(')'), anyAll))), func(q *string) parser[opExpr] {
			e := opExpr{kind: opQuant, sql: o}
			if q != nil {
				e.quant = *q
			}
			return withVal(e)
		})
	})
	op := label(or(in, is, dist, try(fts), try(simple), try(quant)), "operator (eq, gt, ...)")
	return bind(or(as(try(then(str("not"), delimiter)), true), pure(false)), func(not bool) parser[opExpr] {
		return mapP(op, func(o opExpr) opExpr { o.not = not; return o })
	})
}

type rawParam struct {
	param
	hasVal bool
}

func lastSegment(k string) string { return k[strings.LastIndexByte(k, '.')+1:] }

func parseQuery(raw string, rpcRead bool) (q queryParams, err *apiError) {
	ps := splitQuery(raw)
	q.canonical = canonicalQuery(ps)
	lookup := func(name string) (string, bool) {
		for _, p := range ps {
			if p.name == name {
				return p.val, p.hasVal
			}
		}
		return "", false
	}
	var order, logic, limits, offsets, filters []param
	for _, p := range ps {
		if !p.hasVal {
			continue
		}
		switch lastSegment(p.name) {
		case "order":
			order = append(order, p.param)
		case "and", "or":
			logic = append(logic, p.param)
		case "limit":
			limits = append(limits, p.param)
		case "offset":
			offsets = append(offsets, param{strings.TrimSuffix(p.name, "offset") + "limit", p.val})
		default:
			if p.name != "select" && p.name != "columns" && p.name != "on_conflict" {
				filters = append(filters, p.param)
			}
		}
	}
	for _, p := range order {
		k, err := run(treePath, "failed to parse tree path ("+p.name+")", p.name)
		if err != nil {
			return q, err
		}
		o, err := run(orderP, "failed to parse order ("+p.val+")", p.val)
		if err != nil {
			return q, err
		}
		q.order = append(q.order, pathed[[]orderTerm]{k.path, o})
	}
	for _, p := range logic {
		k, err := run(logicPath, "failed to parse logic path ("+p.name+")", p.name)
		if err != nil {
			return q, err
		}
		op := k[len(k)-1]
		if slices.Contains(k, "not") {
			op = "not." + op
		}
		path := slices.DeleteFunc(slices.Clone(k[:len(k)-1]), func(s string) bool { return s == "not" })
		t, err := run(logicTreeP, "failed to parse logic tree ("+p.val+")", op+p.val)
		if err != nil {
			return q, err
		}
		q.logic = append(q.logic, pathed[logicTree]{path, t})
	}
	if c, ok := lookup("columns"); ok {
		if q.columns, err = run(columnsP, "failed to parse columns parameter ("+c+")", c); err != nil {
			return q, err
		}
		q.hasColumns, q.columns = true, sortedSet(q.columns)
	}
	sel, ok := lookup("select")
	if !ok {
		sel = "*"
	}
	if q.sel, err = run(selectForest, "failed to parse select parameter ("+sel+")", sel); err != nil {
		return q, err
	}
	for _, p := range filters {
		k, err := run(treePath, "failed to parse tree path ("+p.name+")", p.name)
		if err != nil {
			return q, err
		}
		o, err := run(filterOp, "failed to parse filter ("+p.val+")", p.val)
		if err != nil {
			// On GET /rpc a value without an operator is an argument. An operator
			// that fails after consuming input is still an error.
			if rpcRead && !filterOp([]rune(p.val), 0).consumed {
				q.params = append(q.params, param{k.val.name, p.val})
				continue
			}
			return q, err
		}
		q.filterKeys = append(q.filterKeys, p.name)
		q.filters = append(q.filters, pathed[filter]{k.path, filter{k.val, o}})
	}
	if c, ok := lookup("on_conflict"); ok {
		if q.onConflict, err = run(columnsP, "failed to parse on_conflict parameter ("+c+")", c); err != nil {
			return q, err
		}
		q.hasOnConfl = true
	}
	q.ranges = queryRanges(limits, offsets)
	return q, nil
}

func queryRanges(limits, offsets []param) map[string]rng {
	out := map[string]rng{}
	for _, p := range limits {
		r := allRows
		if n, ok := readInt(p.val); ok {
			r = r.limited(&n)
		}
		out[p.name] = r
	}
	off := map[string]rng{}
	for _, p := range offsets {
		off[p.name] = allRows
		if n, ok := readInt(p.val); ok {
			off[p.name] = rng{lo: n}
		}
	}
	for k, o := range off {
		l, ok := out[k]
		if !ok {
			out[k] = o
			continue
		}
		n, ok := l.limit()
		if !ok {
			n = 0 // an unreadable limit
		}
		out[k] = rng{lo: o.lo, hi: o.lo + n - 1, bounded: true}
	}
	return out
}

// readInt follows Haskell's read: spaces around are fine, a plus sign is not.
func readInt(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "+") {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

func sortedSet(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

func splitQuery(raw string) (out []rawParam) {
	for raw != "" {
		part := raw
		if i := strings.IndexAny(raw, "&;"); i >= 0 {
			part, raw = raw[:i], raw[i+1:]
		} else {
			raw = ""
		}
		k, v, has := strings.Cut(part, "=")
		out = append(out, rawParam{param{unescape(k), unescape(v)}, has})
	}
	return
}

// unescape keeps malformed escapes as they are.
func unescape(s string) string {
	if u, err := url.QueryUnescape(s); err == nil {
		return u
	}
	s = strings.ReplaceAll(s, "+", " ")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(n))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// canonicalQuery is the query of Content-Location: sorted by name, with the
// values of repeated names joined by commas.
func canonicalQuery(ps []rawParam) string {
	ps = slices.Clone(ps)
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].name < ps[j].name })
	var b strings.Builder
	for i, p := range ps {
		if i > 0 && ps[i-1].name == p.name {
			b.WriteByte(',')
		} else {
			if i > 0 {
				b.WriteByte('&')
			}
			b.WriteString(escapeVar(latin1(p.name)) + "=")
		}
		b.WriteString(escapeVar(latin1(p.val)))
	}
	return b.String()
}

// latin1 reads every byte as a character: PostgREST encodes non-ASCII text
// twice in Content-Location.
func latin1(s string) string {
	r := make([]rune, len(s))
	for i := range len(s) {
		r[i] = rune(s[i])
	}
	return string(r)
}

func escapeVar(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			b.WriteByte(c)
		} else {
			b.Write([]byte{'%', hex[c>>4], hex[c&15]})
		}
	}
	return b.String()
}
