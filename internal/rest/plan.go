package rest

import (
	"slices"
	"strings"
)

// action is what a request wants to do.
type action uint8

const (
	actRead action = iota
	actInsert
	actUpdate
	actUpsert // PUT
	actDelete
	actCall     // POST /rpc
	actCallRead // GET or HEAD /rpc
)

func (a action) mutation() bool { return a >= actInsert && a <= actDelete }
func (a action) rpc() bool      { return a >= actCall }

// cField is a column with what is known about its type and the function that
// converts it (domain representations).
type cField struct {
	field
	toJSON    bool
	tsv       bool
	tsLang    *string
	irType    string
	baseType  string
	transform string
	def       *string
	fullRow   bool
}

type cSelect struct {
	f     cField
	agg   string
	aggC  *string
	cast  *string
	alias *string
}

type cLogic struct {
	leaf      bool
	field     cField
	op        opExpr
	nullEmbed string // alias of the embed that must (not) be null
	not       bool
	sep       string
	kids      []cLogic
}

type cOrder struct {
	rel        string
	field      cField
	dir, nulls string
}

type spreadSel struct {
	name  string
	agg   string
	aggC  *string
	alias *string
}

type relSel struct {
	node   *readPlan
	spread bool
	name   string
	array  bool
	empty  bool
	sels   []spreadSel
}

type extraSel struct {
	rel string
	sel cSelect
}

type joinCond struct {
	t1 qi
	c1 string
	t2 qi
	c2 string
}

type readPlan struct {
	sel       []cSelect
	from      qi
	fromAlias string
	where     []cLogic
	order     []cOrder
	rows      rng
	relName   string
	rel       *relationship
	relTable  qi // the parent as visible to a computed relationship
	conds     []joinCond
	alias     *string
	aggAlias  string
	hint      *string
	join      string
	spread    bool
	many      bool // to-many spread
	extra     []extraSel
	sprOrder  []cOrder
	relSel    []relSel
	depth     int
	kids      []*readPlan
}

func (p *readPlan) visibleName() string {
	if p.alias != nil {
		return *p.alias
	}
	return p.relName
}

type planner struct {
	c   *schemaCache
	o   *options
	act action
	q   *queryParams
	// relation the request is about
	target qi
}

func str2(s string) *string { return &s }

func newRead(t qi, name string, depth int) *readPlan {
	return &readPlan{from: t, relName: name, depth: depth, rows: allRows}
}

func (pl *planner) read() (*readPlan, *apiError) {
	root := newRead(pl.target, pl.target.name, 0)
	pl.addSelect(root, pl.q.sel)
	if err := pl.addFilters(root); err != nil {
		return nil, err
	}
	for i := len(pl.q.order) - 1; i >= 0; i-- {
		o := pl.q.order[i]
		n, err := root.find(o.path)
		if err != nil {
			return nil, err
		}
		n.order = nil
		for _, t := range o.val {
			c := cOrder{rel: t.rel, field: cField{field: t.field}, dir: t.dir, nulls: t.nulls}
			if t.rel == "" {
				c.field = pl.resolve(pl.target, t.field)
			}
			n.order = append(n.order, c)
		}
	}
	if !pl.act.mutation() {
		for k, r := range pl.q.ranges {
			p, err := run(treePath, "failed to parse tree path ("+k+")", k)
			if err != nil {
				return nil, err
			}
			n, err := root.find(p.path)
			if err != nil {
				return nil, err
			}
			n.rows = r
		}
	}
	for i := len(pl.q.logic) - 1; i >= 0; i-- {
		l := pl.q.logic[i]
		if pl.act.mutation() && len(l.path) == 0 {
			continue
		}
		n, err := root.find(l.path)
		if err != nil {
			return nil, err
		}
		n.where = append([]cLogic{pl.logic(n.from, l.val)}, n.where...)
	}
	if err := pl.addRels(root, nil); err != nil {
		return nil, err
	}
	pl.expandStars(root, false)
	root.each(addAliases)
	if err := root.relatedOrders(); err != nil {
		return nil, err
	}
	root.each(func(n *readPlan) {
		for i := range n.where {
			n.where[i].nullEmbeds(n.kids)
		}
	})
	root.relSelects()
	if !pl.o.aggregates && root.hasAggregates() {
		return nil, &apiError{status: 400, Code: "PGRST123", Message: "Use of aggregate functions is not allowed"}
	}
	root.hoist()
	if err := root.toManyOrders(); err != nil {
		return nil, err
	}
	if !pl.act.mutation() {
		root.each(func(n *readPlan) {
			if n.rows.isLimit0() {
				n.rows = limit0
			} else {
				n.rows = n.rows.limited(pl.o.maxRows)
			}
		})
	}
	return root, nil
}

func (p *readPlan) each(f func(*readPlan)) {
	f(p)
	for _, k := range p.kids {
		k.each(f)
	}
}

func (pl *planner) addSelect(p *readPlan, items []selectItem) {
	for _, it := range items {
		if it.kind == selField {
			p.sel = append(p.sel, cSelect{f: pl.output(pl.resolve(p.from, it.field)), agg: it.agg, aggC: it.aggC, cast: it.cast, alias: it.alias})
			continue
		}
		n := newRead(qi{pl.target.schema, it.field.name}, it.field.name, p.depth+1)
		n.alias, n.hint, n.join, n.spread = it.alias, it.hint, it.join, it.kind == selSpread
		pl.addSelect(n, it.kids)
		p.kids = append(p.kids, n)
	}
}

func columnField(c *column) cField {
	return cField{field: field{name: c.Name}, irType: c.Nominal, baseType: c.Type, def: c.Default}
}

func (pl *planner) resolve(t qi, f field) cField {
	r := cField{field: field{name: f.name}}
	if tb := pl.c.tables[t]; tb != nil {
		if c := tb.byName[f.name]; c != nil {
			r = columnField(c)
		}
	}
	r.path = f.path
	r.toJSON = r.irType != "json" && r.irType != "jsonb"
	return r
}

func (pl *planner) cast(f cField, from, to string) cField {
	if fn, ok := pl.c.reps[[2]string{from, to}]; ok {
		f.irType, f.transform = from, fn
	}
	return f
}

func (pl *planner) output(f cField) cField { return pl.cast(f, f.irType, "json") }

func (pl *planner) filter(t qi, f filter) cLogic {
	r := pl.resolve(t, f.field)
	if f.op.kind == opFts && r.baseType != "" && r.baseType != "tsvector" {
		r.tsv, r.tsLang = true, f.op.lang
	}
	return cLogic{leaf: true, field: pl.cast(r, "text", r.irType), op: f.op}
}

func (pl *planner) logic(t qi, l logicTree) cLogic {
	if l.filter != nil {
		return pl.filter(t, *l.filter)
	}
	c := cLogic{not: l.not, sep: l.op}
	for _, k := range l.kids {
		c.kids = append(c.kids, pl.logic(t, k))
	}
	return c
}

func (pl *planner) addFilters(root *readPlan) *apiError {
	for i := len(pl.q.filters) - 1; i >= 0; i-- {
		f := pl.q.filters[i]
		if pl.act.mutation() && len(f.path) == 0 {
			continue
		}
		n, err := root.find(f.path)
		if err != nil {
			return err
		}
		n.where = append([]cLogic{pl.filter(n.from, f.val)}, n.where...)
	}
	return nil
}

// find returns the embed at path and moves it to the front, which is the
// order PostgREST ends up with too.
func (p *readPlan) find(path []string) (*readPlan, *apiError) {
	if len(path) == 0 {
		return p, nil
	}
	for i, k := range p.kids {
		if k.relName == path[0] || k.alias != nil && *k.alias == path[0] {
			p.kids = append([]*readPlan{k}, slices.Delete(slices.Clone(p.kids), i, i+1)...)
			return k.find(path[1:])
		}
	}
	return nil, errNotEmbedded(path[0])
}

func (pl *planner) addRels(p, parent *readPlan) *apiError {
	if parent == nil {
		if pl.act != actRead {
			p.fromAlias, p.from = p.from.name, qi{"", sourceCTE}
		}
	} else {
		origin := parent.from.name
		if p.depth == 1 && parent.fromAlias != "" {
			origin = parent.fromAlias
		}
		r, err := pl.c.findRel(pl.target.schema, origin, p.relName, p.hint)
		if err != nil {
			return err
		}
		p.rel, p.from = r, r.ftable
		p.aggAlias = r.table.name + "_" + p.visibleName() + "_" + itoa(p.depth)
		p.many = p.spread && !r.toOne()
		alias := r.ftable.name + "_" + itoa(p.depth)
		switch {
		case r.computed:
			p.fromAlias, p.relTable = alias, r.table
			if parent.fromAlias != "" {
				p.relTable = qi{"", parent.fromAlias}
			}
		case r.card == m2m:
			p.conds = joinConditions("", parent.fromAlias, r)
		default:
			p.fromAlias = alias
			p.conds = joinConditions(alias, parent.fromAlias, r)
		}
	}
	for _, k := range p.kids {
		if err := pl.addRels(k, p); err != nil {
			return err
		}
	}
	return nil
}

func joinConditions(alias, parentAlias string, r *relationship) (out []joinCond) {
	add := func(prAlias, newAlias, tb, ftb string, cols []colPair) {
		t1, t2 := qi{r.table.schema, ftb}, qi{r.table.schema, tb}
		if newAlias != "" {
			t1 = qi{"", newAlias}
		}
		if prAlias != "" {
			t2 = qi{"", prAlias}
		}
		for _, c := range cols {
			out = append(out, joinCond{t1, c[1], t2, c[0]})
		}
	}
	if r.card == m2m {
		add("", "", r.ftable.name, r.jun.table.name, r.jun.target)
		add(parentAlias, alias, r.table.name, r.jun.table.name, r.jun.source)
	} else {
		add(parentAlias, alias, r.table.name, r.ftable.name, r.cols)
	}
	return
}

func (c *schemaCache) findRel(schema, origin, target string, hint *string) (*relationship, *apiError) {
	var found []*relationship
	for _, r := range c.rels[relKey{qi{schema, origin}, schema}] {
		if r.matches(target, hint) {
			found = append(found, r)
		}
	}
	switch len(found) {
	case 0:
		return nil, c.errNoRel(schema, origin, target, hint)
	case 1:
		return found[0], nil
	}
	return nil, errAmbiguousRel(origin, target, found)
}

func (r *relationship) matches(target string, hint *string) bool {
	if r.computed {
		return target == r.fn.name
	}
	single := r.card != m2m && len(r.cols) == 1
	col := func(s string) bool { return single && r.cols[0][0] == s }
	refCol := func(s string) bool { return single && r.cols[0][1] == s }
	cons := func(s string) bool { return r.card != m2m && r.cons == s }
	byName := target == r.ftable.name
	switch {
	case r.self && hint == nil:
		// The table name gives the children, the column name the parent.
		return byName && r.card == o2m || col(target) && r.card == m2o
	case r.self:
		return byName && r.card == o2m && refCol(*hint)
	case hint == nil:
		return byName || !r.fIsView && (cons(target) || col(target))
	}
	return byName && (cons(*hint) || col(*hint) || refCol(*hint) || r.card == m2m && r.jun.table.name == *hint)
}

func (pl *planner) expandStars(p *readPlan, hasAgg bool) {
	for _, s := range p.sel {
		hasAgg = hasAgg || s.agg != ""
	}
	hasAgg = hasAgg || p.many
	t := p.from
	if t.schema == "" && t.name == sourceCTE && p.fromAlias != "" {
		t = qi{pl.target.schema, p.fromAlias}
	}
	if tb := pl.c.tables[t]; tb != nil {
		star, hasRep := false, false
		for _, s := range p.sel {
			star = star || s.f.name == "*" && (s.agg == "" || p.spread && s.agg == "COUNT")
		}
		for i := range tb.Columns {
			_, ok := pl.c.reps[[2]string{tb.Columns[i].Nominal, "json"}]
			hasRep = hasRep || ok
		}
		if star && (hasAgg || hasRep) {
			var out []cSelect
			for _, s := range p.sel {
				switch {
				case s.f.name == "*" && len(s.f.path) == 0 && s.agg == "":
					for i := range tb.Columns {
						c := s
						c.f = pl.output(columnField(&tb.Columns[i]))
						out = append(out, c)
					}
				case p.spread && s.f.name == "*" && len(s.f.path) == 0 && s.agg == "COUNT":
					s.f.fullRow = true
					out = append(out, s)
				default:
					out = append(out, s)
				}
			}
			p.sel = out
		}
	} else if p.spread {
		for i, s := range p.sel {
			if s.f.name == "*" && len(s.f.path) == 0 && s.agg == "COUNT" {
				p.sel[i].f.fullRow = true
			}
		}
	}
	for _, k := range p.kids {
		pl.expandStars(k, hasAgg)
	}
}

func addAliases(p *readPlan) {
	for i := range p.sel {
		s := &p.sel[i]
		switch {
		case s.alias != nil:
		case s.agg != "":
			if p.spread {
				s.alias = str2(strings.ToLower(s.agg))
			}
		case len(s.f.path) > 0:
			// The last key names the column, array indexes are skipped.
			name := s.f.name
			for _, o := range s.f.path {
				if !o.idx {
					name = o.val
				}
			}
			s.alias = &name
		case s.f.transform != "":
			s.alias = str2(s.f.name)
		}
	}
}

func (p *readPlan) relatedOrders() *apiError {
	for i := range p.order {
		o := &p.order[i]
		if o.rel == "" {
			continue
		}
		j := slices.IndexFunc(p.kids, func(k *readPlan) bool { return k.visibleName() == o.rel })
		if j < 0 {
			return errNotEmbedded(o.rel)
		}
		k := p.kids[j]
		if !k.rel.toOne() {
			return &apiError{status: 400, Code: "PGRST118", Message: "A related order on '" + k.visibleName() + "' is not possible",
				Details: "'" + p.from.name + "' and '" + k.visibleName() + "' do not form a many-to-one or one-to-one relationship"}
		}
		o.rel = k.aggAlias
	}
	for _, k := range p.kids {
		if err := k.relatedOrders(); err != nil {
			return err
		}
	}
	return nil
}

// nullEmbeds turns clients=is.null into a check of the embedded resource.
func (l *cLogic) nullEmbeds(kids []*readPlan) {
	for i := range l.kids {
		l.kids[i].nullEmbeds(kids)
	}
	if !l.leaf || len(l.field.path) > 0 || l.op.kind != opIs || l.op.sql != "NULL" {
		return
	}
	for _, k := range kids {
		if k.visibleName() == l.field.name {
			l.nullEmbed, l.not = k.aggAlias, l.op.not
			return
		}
	}
}

func (p *readPlan) onlyEmpty() bool {
	if len(p.sel) > 0 {
		return false
	}
	for _, k := range p.kids {
		if !k.onlyEmpty() {
			return false
		}
	}
	return true
}

func (p *readPlan) relSelects() {
	for _, k := range p.kids {
		k.relSelects()
		s := relSel{node: k, spread: k.spread, name: k.visibleName(), array: !k.rel.toOne()}
		if !k.spread {
			s.empty = k.onlyEmpty()
			p.relSel = append(p.relSel, s)
			continue
		}
		for _, c := range k.sel {
			n := c.f.name
			if c.alias != nil {
				n = *c.alias
			}
			s.sels = append(s.sels, spreadSel{name: n})
		}
		for _, r := range k.relSel {
			if r.spread {
				s.sels = append(s.sels, r.sels...)
			} else {
				s.sels = append(s.sels, spreadSel{name: r.name})
			}
		}
		p.relSel = append(p.relSel, s)
	}
}

func (p *readPlan) hasAggregates() bool {
	for _, s := range p.sel {
		if s.agg != "" {
			return true
		}
	}
	return slices.ContainsFunc(p.kids, (*readPlan).hasAggregates)
}

type hoisted struct {
	rel, name string
	agg       string
	aggC      *string
	alias     *string
}

// hoist moves aggregates of to-one spreads up to the first resource that is
// not a to-one spread, where grouping makes sense.
func (p *readPlan) hoist() (up []hoisted) {
	var below []hoisted
	for _, k := range p.kids {
		below = append(below, k.hoist()...)
	}
	toOne := p.spread && !p.many
	if toOne {
		for i := range p.sel {
			s := &p.sel[i]
			if s.agg == "" {
				continue
			}
			n := s.f.name
			if s.alias != nil {
				n = *s.alias
			}
			up = append(up, hoisted{p.aggAlias, n, s.agg, s.aggC, s.alias})
			s.agg, s.aggC = "", nil
		}
		for _, h := range below {
			h.rel = p.aggAlias
			up = append(up, h)
		}
		return up
	}
	for i := range p.relSel {
		r := &p.relSel[i]
		for j := range r.sels {
			s := &r.sels[j]
			for _, h := range below {
				if h.rel == r.node.aggAlias && h.name == s.name {
					s.agg, s.aggC, s.alias = h.agg, h.aggC, h.alias
					break
				}
			}
		}
	}
	return nil
}

func (p *readPlan) toManyOrders() *apiError {
	if p.many {
		agg := slices.ContainsFunc(p.sel, func(s cSelect) bool { return s.agg != "" })
		for _, r := range p.relSel {
			agg = agg || slices.ContainsFunc(r.sels, func(s spreadSel) bool { return s.agg != "" })
		}
		if agg {
			return &apiError{status: 400, Code: "PGRST127", Message: "Feature not implemented",
				Details: "Aggregates are not implemented for one-to-many or many-to-many spreads."}
		}
		for i, o := range p.order {
			a := p.aggAlias + "_" + o.field.name + "_" + itoa(i+1)
			f := o.field
			if o.rel != "" {
				f = cField{field: f.field}
			}
			p.extra = append(p.extra, extraSel{o.rel, cSelect{f: f, alias: &a}})
			p.sprOrder = append(p.sprOrder, cOrder{field: cField{field: field{name: a}}, dir: o.dir, nulls: o.nulls})
		}
		p.order = nil
	}
	for _, k := range p.kids {
		if err := k.toManyOrders(); err != nil {
			return err
		}
	}
	return nil
}

func (p *readPlan) defaultSelect() bool {
	return len(p.sel) == 1 && len(p.kids) == 0 && p.sel[0].f.name == "*"
}

// neededColumns lists what a mutation or call must return so that select,
// embeds and the Location header work.
func (p *readPlan) neededColumns(pk []string) []string {
	var out []string
	computed := false
	for _, s := range p.sel {
		if s.f.name == "*" {
			return []string{"*"}
		}
		out = append(out, s.f.name)
	}
	for _, k := range p.kids {
		cols := k.rel.cols
		if k.rel.card == m2m {
			cols = k.rel.jun.source
		}
		computed = computed || k.rel.computed
		for _, c := range cols {
			out = append(out, c[0])
		}
	}
	if computed {
		return []string{"*"}
	}
	return sortedSet(append(out, pk...))
}

func (p *readPlan) filterColumns() (out []string) {
	var walk func([]cLogic)
	walk = func(ls []cLogic) {
		for _, l := range ls {
			switch {
			case l.nullEmbed != "":
				out = append(out, l.nullEmbed)
			case l.leaf:
				out = append(out, l.field.name)
			default:
				walk(l.kids)
			}
		}
	}
	p.each(func(n *readPlan) { walk(n.where) })
	return
}

// mutation describes an INSERT, UPDATE or DELETE.
type mutation struct {
	act       action
	table     qi
	cols      []cField
	conflict  []string
	merge     bool
	ignore    bool
	where     []cLogic
	returning []string
	pk        []string
	defaults  bool
}

func (pl *planner) mutate(pref preferences, cols []string, read *readPlan) (*mutation, *apiError) {
	t := pl.c.tables[pl.target]
	m := &mutation{act: pl.act, table: pl.target, pk: t.PK, defaults: pref.missing == "missing=default"}
	if pref.ret != "" && pref.ret != "return=minimal" {
		m.returning = read.neededColumns(t.PK)
	}
	var root []filter
	embedded := false
	for _, f := range pl.q.filters {
		if len(f.path) > 0 {
			embedded = true
			continue
		}
		root = append(root, f.val)
		m.where = append(m.where, pl.filter(pl.target, f.val))
	}
	for _, l := range pl.q.logic {
		m.where = append(m.where, pl.logic(pl.target, l.val))
	}
	switch pl.act {
	case actDelete:
		return m, nil
	case actUpsert:
		ok := !embedded && len(pl.q.logic) == 0 && len(t.PK) > 0
		for _, f := range root {
			ok = ok && len(f.field.path) == 0 && !f.op.not && f.op.kind == opQuant && f.op.sql == "=" && f.op.quant == ""
		}
		if !ok || !slices.Equal(sortedSet(pl.q.filterKeys), sortedSet(t.PK)) {
			return nil, &apiError{status: 405, Code: "PGRST105", Message: "Filters must include all and only primary key columns with 'eq' operators"}
		}
		m.merge, m.conflict, m.defaults = true, t.PK, false
	case actInsert:
		m.where = nil
		m.conflict = t.PK
		if pl.q.hasOnConfl {
			m.conflict = pl.q.onConflict
		}
		m.merge, m.ignore = pref.resolution == "resolution=merge-duplicates", pref.resolution == "resolution=ignore-duplicates"
	}
	for _, c := range cols {
		col := t.byName[c]
		if col == nil {
			return nil, &apiError{status: 400, Code: "PGRST204", Message: "Could not find the '" + c + "' column of '" + t.Name + "' in the schema cache"}
		}
		f := columnField(col)
		m.cols = append(m.cols, pl.cast(f, "json", f.irType))
	}
	return m, nil
}

// findRoutine resolves an overloaded function by its argument names.
func (c *schemaCache) findRoutine(q qi, args []string, content mediaType, post bool) (*routine, *apiError) {
	var named, unnamed []*routine
	raw := content.name == mtOctet.name || content.name == "text/plain" || content.name == "text/xml"
	has := func(set []string, s string) bool { return slices.Contains(set, s) }
	for _, r := range c.routines[q] {
		ok := len(r.Params) > 0 || len(args) == 0 && !(post && raw)
		var all []string
		for _, p := range r.Params {
			all = append(all, p.Name)
			ok = ok && (!p.Required || has(args, p.Name))
		}
		for _, a := range args {
			ok = ok && has(all, a)
		}
		if ok {
			named = append(named, r)
			continue
		}
		if post && len(r.Params) == 1 && r.Params[0].Name == "" {
			switch t := r.Params[0].Type; {
			case content.name == mtJSON.name && (t == "json" || t == "jsonb"),
				content.name == "text/plain" && t == "text",
				content.name == "text/xml" && t == "xml",
				content.name == mtOctet.name && t == "bytea":
				unnamed = append(unnamed, r)
			}
		}
	}
	if len(named) == 0 {
		named = unnamed
	}
	switch len(named) {
	case 0:
		return nil, c.errNoRoutine(q, args, content, post)
	case 1:
		return named[0], nil
	}
	return nil, errAmbiguousRoutine(named)
}

func (c *schemaCache) negotiate(o *options, act action, head bool, pref preferences, t qi, accept []mediaType, defSelect bool) (mediaHandler, *apiError) {
	lookup := func(m mediaType) (mediaHandler, bool) {
		if defSelect {
			for _, name := range []string{mtAny.name, m.name} {
				if h, ok := c.handlers[handlerKey{rel: t, media: name}]; ok {
					return h, true
				}
			}
		}
		h, ok := c.handlers[handlerKey{any: true, media: m.name}]
		return h, ok
	}
	builtin := func(m mediaType) (mediaHandler, bool) {
		switch {
		case m.single && m.strip:
			return mediaHandler{kind: aggSingleStrip}, true
		case m.single:
			return mediaHandler{kind: aggSingle}, true
		case m.name == mtArray.name:
			return mediaHandler{kind: aggJSONStrip}, true
		}
		return lookup(m)
	}
	for _, m := range accept {
		inner := m
		if m.plan != nil {
			if !o.plan {
				continue
			}
			inner = m.plan.of
		}
		h, ok := builtin(inner)
		if !ok || m.plan != nil && inner.plan != nil {
			continue
		}
		if m.plan != nil || inner.single || inner.name == mtArray.name {
			h.media = m
		}
		if act.mutation() && !pref.full() || head {
			h.kind = aggNone
		}
		return h, nil
	}
	return mediaHandler{}, errMedia(accept)
}
