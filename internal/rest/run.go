package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// transaction runs a request's queries. Everything is sent as unnamed
// statements, so neither DDL nor a role change can meet a stale plan.
type transaction struct {
	pg       *pgconn.PgConn
	rollback bool
}

type txSetup struct {
	write     bool
	isolation string
	settings  []setting // of the called function
	timezone  string
}

// row is the answer of the main query.
type row struct {
	total    *int64
	page     int64
	location []string
	body     []byte
	headers  []byte
	status   []byte
	inserted *int64
}

func (st *state) setup(r *request, x txSetup) (begin string, vars *statement) {
	begin = "BEGIN ISOLATION LEVEL " + isolation(x.isolation) + " READ ONLY"
	if x.write {
		begin = strings.TrimSuffix(begin, "READ ONLY") + "READ WRITE"
	}
	headers := map[string]string{}
	for k, v := range r.Header {
		if k != "Cookie" {
			headers[strings.ToLower(k)] = v[len(v)-1]
		}
	}
	headers["host"] = r.Host
	cookies := map[string]string{}
	if h := r.Header.Get("Cookie"); h != "" {
		for part := range strings.SplitSeq(h, ";") {
			name, val, _ := strings.Cut(strings.TrimLeft(part, " "), "=")
			cookies[name] = val
		}
	}
	claims := map[string]any{}
	for k, v := range r.id.claims {
		claims[k] = v
	}
	claims["role"] = r.id.role
	paths := []string{ident(r.schema)}
	for _, p := range st.o.extraSearchPath {
		paths = append(paths, ident(p))
	}
	// Role settings come before the role: the authenticator may be allowed to
	// set parameters that the role may not.
	vs := append([]setting{{"search_path", strings.Join(paths, ", ")}}, st.o.roleSettings[r.id.role]...)
	vs = append(vs,
		setting{"role", r.id.role},
		setting{"request.jwt.claims", string(toJSON(claims))},
		setting{"request.method", r.Method},
		setting{"request.path", r.path},
		setting{"request.headers", string(toJSON(headers))},
		setting{"request.cookies", string(toJSON(cookies))})
	if x.timezone != "" {
		vs = append(vs, setting{"timezone", x.timezone})
	}
	vs = append(append(vs, x.settings...), st.o.appSettings...)
	vars = &statement{}
	vars.w("SELECT ")
	each(vars, ", ", vs, func(v setting) { vars.w("set_config(").arg(v.Name).w(", ").arg(v.Value).w(", true)") })
	return begin, vars
}

func (s *server) inTx(ctx context.Context, st *state, r *request, x txSetup, main *statement, format []int16, f func(*transaction, *pgconn.Result) error) error {
	if x.isolation == "" {
		x.isolation = st.o.roleIsolation[r.id.role]
	}
	c, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	tx := &transaction{pg: c.Conn().PgConn()}
	defer func() {
		// A connection that is still in a transaction would be thrown away.
		if tx.pg.TxStatus() != 'I' && !tx.pg.IsClosed() {
			tx.pg.Exec(context.WithoutCancel(ctx), "ROLLBACK").Close()
		}
	}()
	begin, vars := st.setup(r, x)
	stmts := []*statement{raw(begin), vars}
	if p := st.o.preRequest; p != nil {
		stmts = append(stmts, raw("SELECT "+p.sql()+"()"))
	}
	n := len(stmts)
	if main != nil {
		stmts = append(stmts, main)
	}
	res, err := tx.query(ctx, format, stmts...)
	if err != nil {
		return err
	}
	var first *pgconn.Result
	if main != nil {
		first = res[n]
	}
	if err = f(tx, first); err != nil {
		return err
	}
	end := []*statement{raw("COMMIT")}
	if r.pref.tx == "tx=rollback" || st.o.txRollback && r.pref.tx != "tx=commit" {
		end = []*statement{raw("SET CONSTRAINTS ALL IMMEDIATE"), raw("ROLLBACK")}
	}
	_, err = tx.query(ctx, nil, end...)
	return err
}

func raw(sql string) *statement { return (&statement{}).w(sql) }

// query sends all statements in one round trip. format applies to the last.
func (t *transaction) query(ctx context.Context, format []int16, stmts ...*statement) ([]*pgconn.Result, error) {
	p := t.pg.StartPipeline(ctx)
	for i, s := range stmts {
		var f []int16
		if i == len(stmts)-1 {
			f = format
		}
		p.SendQueryParams(s.b.String(), s.vals, s.oids, s.bins, f)
	}
	if err := p.Sync(); err != nil {
		p.Close()
		return nil, err
	}
	var out []*pgconn.Result
	var first error
	for len(out) < len(stmts) && first == nil {
		r, err := p.GetResults()
		if err != nil {
			first = err
			break
		}
		rr, ok := r.(*pgconn.ResultReader)
		if !ok {
			first = fmt.Errorf("rest: unexpected pipeline result %T", r)
			break
		}
		x := rr.Read()
		first = x.Err
		out = append(out, x)
	}
	if err := p.Close(); first == nil {
		first = err
	}
	return out, first
}

// The body is read in binary format to get its raw bytes, whatever its type.
var (
	readFormat     = []int16{0, 0, 1, 0, 0, 0}
	mutationFormat = []int16{0, 0, 0, 1, 0, 0, 0}
)

func parseRow(res *pgconn.Result) (row, error) {
	if len(res.Rows) == 0 {
		return row{}, nil
	}
	v := res.Rows[0]
	var location []byte
	if len(v) == len(mutationFormat) {
		location, v = v[2], append(v[:2:2], v[3:]...)
	}
	if len(v) != len(readFormat) {
		return row{}, fmt.Errorf("rest: %d result columns", len(v))
	}
	num := func(b []byte) *int64 {
		if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
			return &n
		}
		return nil
	}
	out := row{total: num(v[0]), body: v[2], headers: v[3], status: v[4], inserted: num(v[5])}
	if n := num(v[1]); n != nil {
		out.page = *n
	}
	if location == nil {
		return out, nil
	}
	err := pgtype.NewMap().Scan(pgtype.TextArrayOID, pgtype.TextFormatCode, location, &out.location)
	return out, err
}

func (t *transaction) estimate(ctx context.Context, p *readPlan) (*int64, error) {
	s := raw("EXPLAIN (FORMAT JSON) ")
	s.count(p)
	res, err := t.query(ctx, nil, s)
	if err != nil {
		return nil, err
	}
	var plan []struct {
		Plan struct {
			Rows int64 `json:"Plan Rows"`
		}
	}
	if len(res[0].Rows) == 0 || json.Unmarshal(res[0].Rows[0][0], &plan) != nil || len(plan) == 0 {
		return nil, nil
	}
	return &plan[0].Plan.Rows, nil
}

func planResponse(r *request, h mediaHandler, res *pgconn.Result) *response {
	var b []byte
	for _, l := range res.Rows {
		b = append(append(b, l[0]...), '\n')
	}
	resp := &response{status: 200, body: b}
	resp.length()
	resp.content(r, h.media)
	return resp
}

func format(h mediaHandler, act action) []int16 {
	switch {
	case h.media.plan != nil:
		return nil
	case act.mutation():
		return mutationFormat
	}
	return readFormat
}

func notSingle(m mediaType, n int64) error {
	if m.single && n != 1 {
		return errSingular(n)
	}
	return nil
}

func tooMany(p preferences, n int64) error {
	if p.strict() && p.maxAffected != nil && n > *p.maxAffected {
		return &apiError{status: 400, Code: "PGRST124", Message: "Query result exceeds max-affected preference constraint",
			Details: fmt.Sprintf("The query affects %d rows", n)}
	}
	return nil
}

func (s *server) runRead(st *state, r *request, t qi, p *readPlan, h mediaHandler) (resp *response, err error) {
	ctx := r.Context()
	x := txSetup{timezone: r.pref.timezone}
	err = s.inTx(ctx, st, r, x, readSQL(p, h, r.pref, st.o, r.top), format(h, r.act), func(tx *transaction, res *pgconn.Result) error {
		if h.media.plan != nil {
			resp = planResponse(r, h, res)
			return nil
		}
		o, err := parseRow(res)
		if err != nil {
			return err
		}
		if err = notSingle(h.media, o.page); err != nil {
			return err
		}
		if r.pref.count == "count=planned" || r.pref.count == "count=estimated" {
			n, err := tx.estimate(ctx, p)
			if err != nil {
				return err
			}
			if r.pref.count == "count=planned" {
				o.total = n
			} else if o.total != nil && n != nil && (st.o.maxRows == nil || *o.total > *st.o.maxRows) {
				o.total = new(max(*o.total, *n))
			}
		}
		loc := "/" + t.name
		if r.q.canonical != "" {
			loc += "?" + r.q.canonical
		}
		resp = &response{}
		resp.rows(r, o)
		resp.set("Content-Location", loc)
		if r.head {
			resp.body = nil
		} else {
			resp.length()
		}
		resp.content(r, h.media)
		resp.preferences(r.pref, preferences{})
		return resp.override(o)
	})
	return
}

func (s *server) runMutation(st *state, r *request, tb *table, p *readPlan, m *mutation, h mediaHandler) (resp *response, err error) {
	x := txSetup{write: true, timezone: r.pref.timezone}
	err = s.inTx(r.Context(), st, r, x, mutateSQL(p, m, r.body.raw, h, r.pref), format(h, r.act), func(_ *transaction, res *pgconn.Result) error {
		if h.media.plan != nil {
			resp = planResponse(r, h, res)
			return nil
		}
		o, err := parseRow(res)
		if err != nil {
			return err
		}
		if r.act == actUpsert {
			if o.page != 1 {
				return &apiError{status: 400, Code: "PGRST115", Message: "Payload values do not match URL in primary key column(s)"}
			}
		} else if err = notSingle(h.media, o.page); err != nil {
			return err
		}
		if r.act == actUpdate || r.act == actDelete {
			if err = tooMany(r.pref, o.page); err != nil {
				return err
			}
		}
		resp = &response{status: 204}
		full := r.pref.full()
		if full {
			resp.status, resp.body = 200, o.body
		}
		var total *int64
		if r.pref.counted() {
			total = &o.page
		}
		applied := preferences{ret: r.pref.ret}
		switch r.act {
		case actInsert:
			if len(o.location) > 0 {
				resp.set("Location", "/"+tb.Name+"?"+locationQuery(o.location))
			}
			resp.set("Content-Range", contentRange(1, 0, total))
			if resp.status = 201; m.merge && (o.inserted == nil || *o.inserted <= 0) {
				resp.status = 200
			}
			if len(tb.PK) > 0 || r.q.hasOnConfl {
				applied.resolution = r.pref.resolution
			}
			applied.missing = r.pref.missing
			resp.length()
		case actUpdate:
			resp.set("Content-Range", contentRange(0, o.page-1, total))
			applied.missing, applied.maxAffected = r.pref.missing, r.pref.maxAffected
		case actDelete:
			resp.set("Content-Range", contentRange(1, 0, total))
			applied.maxAffected = r.pref.maxAffected
		case actUpsert:
			if full && o.inserted != nil && *o.inserted > 0 {
				resp.status = 201
			}
		}
		if full {
			resp.length()
			resp.content(r, h.media)
		}
		resp.preferences(r.pref, applied)
		return resp.override(o)
	})
	return
}

func locationQuery(kv []string) string {
	out := make([]string, len(kv))
	for i, p := range kv {
		k, v, _ := strings.Cut(p, "=")
		out[i] = escapeVar(k) + "=" + escapeVar(v)
	}
	return strings.Join(out, "&")
}

func (s *server) call(st *state, r *request, t qi) (resp *response, err error) {
	keys := r.body.keys
	args := callArgs{raw: r.body.raw, direct: r.body.isUE, params: r.body.form}
	if r.act == actCallRead {
		keys = nil
		for _, p := range r.q.params {
			keys = append(keys, p.name)
		}
		keys = sortedSet(keys)
		args = callArgs{direct: true, params: r.q.params}
	}
	fn, e := st.c.findRoutine(t, keys, r.content, r.act == actCall)
	if e != nil {
		return nil, e
	}
	target := qi{fn.Schema, fn.Name}
	if fn.Composite {
		target.name = fn.RetName
	}
	p, e := (&planner{c: st.c, o: st.o, act: r.act, q: &r.q, target: target}).read()
	if e != nil {
		return nil, e
	}
	h, e := st.c.negotiate(st.o, r.act, r.head, r.pref, target, r.accept, p.defaultSelect())
	if e != nil {
		return nil, e
	}
	if r.pref.strict() && r.pref.maxAffected != nil && !fn.SetOf {
		return nil, &apiError{status: 400, Code: "PGRST128",
			Message: "Function must return SETOF or TABLE when max-affected preference is used with handling=strict"}
	}
	x := txSetup{write: r.act == actCall && fn.Volatility == "v", settings: fn.Settings, timezone: r.pref.timezone}
	if fn.Isolation != nil {
		x.isolation = *fn.Isolation
	}
	err = s.inTx(r.Context(), st, r, x, callSQL(p, fn, args, keys, h, r.pref, st.o, r.top), format(h, r.act), func(_ *transaction, res *pgconn.Result) error {
		if h.media.plan != nil {
			resp = planResponse(r, h, res)
			return nil
		}
		o, err := parseRow(res)
		if err != nil {
			return err
		}
		if err = notSingle(h.media, o.page); err != nil {
			return err
		}
		if err = tooMany(r.pref, o.page); err != nil {
			return err
		}
		resp = &response{}
		resp.rows(r, o)
		switch {
		case fn.void():
			resp.status, resp.body = 204, nil
		case r.head:
			resp.body = nil
			resp.content(r, h.media)
		default:
			resp.length()
			resp.content(r, h.media)
		}
		resp.preferences(r.pref, preferences{maxAffected: r.pref.maxAffected})
		return resp.override(o)
	})
	return
}

// response is built inside the transaction, so that a bad response.headers
// setting rolls it back.
type response struct {
	status  int
	headers [][2]string
	body    []byte
}

func (p *response) set(k, v string) { p.headers = append(p.headers, [2]string{k, headerSafe(v)}) }

// length replaces an earlier value: Node's HTTP client rejects a response that
// has the header twice, even with equal values.
func (p *response) length() {
	p.headers = slices.DeleteFunc(p.headers, func(h [2]string) bool { return h[0] == "Content-Length" })
	p.set("Content-Length", strconv.Itoa(len(p.body)))
}

func (p *response) content(r *request, m mediaType) {
	p.set("Content-Type", m.contentType())
	p.profile(r)
}

func (p *response) profile(r *request) {
	if r.negotiated {
		p.set("Content-Profile", r.schema)
	}
}

// rows sets status, body and Content-Range of a read.
func (p *response) rows(r *request, o row) {
	lo, hi := r.top.lo, r.top.lo+o.page-1
	p.status, p.body = 200, o.body
	if o.total != nil {
		if t := *o.total; lo > t {
			p.status = 416
			p.body = toJSON(errRange(fmt.Sprintf("An offset of %d was requested, but there are only %d rows.", lo, t)))
		} else if o.page < t {
			p.status = 206
		}
	}
	p.set("Content-Range", contentRange(lo, hi, o.total))
}

// preferences sets Preference-Applied; specific holds those that only apply
// to some kinds of requests.
func (p *response) preferences(all, specific preferences) {
	specific.count, specific.tx, specific.handling, specific.timezone = all.count, all.tx, all.handling, all.timezone
	if v := specific.applied(); v != "" {
		p.set("Preference-Applied", v)
	}
}

// override applies the response.status and response.headers settings.
func (p *response) override(o row) error {
	if o.status != nil {
		digits := string(o.status)
		if i := strings.IndexFunc(digits, func(c rune) bool { return c < '0' || c > '9' }); i >= 0 {
			digits = digits[:i]
		}
		n, err := strconv.Atoi(digits)
		if err != nil {
			return &apiError{status: 500, Code: "PGRST112", Message: "response.status guc must be a valid status code"}
		}
		p.status = validStatus(n)
	}
	if o.headers == nil {
		return nil
	}
	var hs []map[string]*string
	err := json.Unmarshal(o.headers, &hs)
	bad := err != nil || hs == nil
	var own [][2]string
	for _, h := range hs {
		bad = bad || len(h) != 1
		for k, v := range h {
			if v == nil {
				bad = true
				continue
			}
			own = append(own, [2]string{k, headerSafe(*v)})
		}
	}
	if bad {
		return &apiError{status: 500, Code: "PGRST111",
			Message: "response.headers guc must be a JSON array composed of objects with a single key and a string value"}
	}
	p.headers = slices.DeleteFunc(p.headers, func(h [2]string) bool {
		return slices.ContainsFunc(own, func(x [2]string) bool { return strings.EqualFold(x[0], h[0]) })
	})
	p.headers = append(p.headers, own...)
	return nil
}

func (p *response) write(w http.ResponseWriter, head bool) {
	h := w.Header()
	seen := map[string]bool{}
	for _, kv := range p.headers {
		k := http.CanonicalHeaderKey(kv[0])
		if !seen[k] {
			h.Del(k)
			seen[k] = true
		}
		h.Add(k, kv[1])
	}
	if h.Get("Content-Type") == "" {
		h["Content-Type"] = nil // no sniffing
	}
	w.WriteHeader(p.status)
	if !head && p.status != http.StatusNoContent && p.status != http.StatusNotModified {
		w.Write(p.body)
	}
}

// info answers OPTIONS from the schema cache.
func (st *state) info(r *request, t qi) (*response, error) {
	allow := "OPTIONS,GET,HEAD"
	switch {
	case r.root:
	case r.rpc:
		var keys []string
		for _, p := range r.q.params {
			keys = append(keys, p.name)
		}
		fn, e := st.c.findRoutine(t, sortedSet(keys), r.content, false)
		if e != nil {
			return nil, e
		}
		if allow = "OPTIONS,GET,HEAD,POST"; fn.Volatility == "v" {
			allow = "OPTIONS,POST"
		}
	default:
		tb := st.c.tables[t]
		if tb == nil {
			return nil, st.c.errNoTable(t)
		}
		for _, m := range []struct {
			on   bool
			name string
		}{{tb.Insertable, "POST"}, {tb.Insertable && tb.Updatable && len(tb.PK) > 0, "PUT"}, {tb.Updatable, "PATCH"}, {tb.Deletable, "DELETE"}} {
			if m.on {
				allow += "," + m.name
			}
		}
	}
	p := &response{status: 200}
	p.length()
	p.set("Access-Control-Allow-Origin", "*")
	p.set("Allow", allow)
	return p, nil
}
