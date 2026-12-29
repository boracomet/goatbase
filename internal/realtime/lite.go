package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"gobibase/internal/config"
	"gobibase/internal/jwt"
	litedb "gobibase/internal/lite/db"
)

// NewLite starts the service of the SQLite mode: the same channels, with
// changes from the writes of this process instead of a replication slot.
// Broadcasts cannot be stored or replayed.
func NewLite(ctx context.Context, cfg *config.Config, v *jwt.Verifier, db *litedb.DB) http.Handler {
	s := &server{ctx: ctx, cfg: cfg, jwt: v, lim: loadLimits(), log: slog.Default(), instance: rand.Uint32(), hub: newHub(), lite: db}
	s.cdc, s.stream = newCDC(s), newStream(s)
	s.stream.running, s.stream.isReady = true, true
	changes := make(chan []litedb.Change, 256)
	db.OnChange(func(list []litedb.Change) {
		s.cdc.mu.Lock()
		idle := len(s.cdc.live) == 0
		s.cdc.mu.Unlock()
		if idle {
			return
		}
		select { // a full queue slows the writers down
		case changes <- list:
		case <-ctx.Done():
		}
	})
	go func() {
		for {
			select {
			case list := <-changes:
				if err := s.cdc.liteDeliver(list); err != nil && ctx.Err() == nil {
					s.log.Error("delivering postgres_changes failed", "error", err)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return s.routes()
}

func liteCaller(claims, topic string) *litedb.Caller {
	c := &litedb.Caller{Topic: topic}
	json.Unmarshal([]byte(claims), &c.Claims)
	c.Role, _ = c.Claims["role"].(string)
	return c
}

// liteAuthorize asks the policies on realtime.messages.
func (s *server) liteAuthorize(ctx context.Context, id *identity, topic string, read, write []string) (r, w []policy, cerr *clientError) {
	c := liteCaller(string(encode(id.claims)), topic)
	err := s.lite.Read(ctx, func(tx *litedb.Tx) error {
		t := tx.S.Tables["realtime.messages"]
		var now any
		if _, err := tx.Row((&litedb.SQL{}).W("SELECT now()"), &now); err != nil {
			return err
		}
		probe := func(ext string) map[string]any {
			return map[string]any{"id": uuid.NewString(), "topic": topic, "extension": ext, "private": int64(0), "inserted_at": now, "updated_at": now}
		}
		for _, ext := range read {
			vals := probe(ext)
			row := make([]any, len(t.Columns))
			for i := range t.Columns {
				row[i] = vals[t.Columns[i].Name]
			}
			ok, err := tx.Visible(c, t, row)
			if err != nil {
				return err
			}
			r = append(r, verdict(ok))
		}
		for _, ext := range write {
			err := tx.Permit(c, t, probe(ext), "INSERT", false)
			var pe *pgconn.PgError
			if err != nil && (!errors.As(err, &pe) || pe.Code != "42501") {
				return err
			}
			// There is no table to keep messages in.
			w = append(w, verdict(err == nil && ext != "persistence"))
		}
		return nil
	})
	if err != nil {
		s.log.Warn("realtime authorization failed", "topic", topic, "error", err)
		return nil, nil, errPolicy
	}
	return r, w, nil
}

func verdict(ok bool) policy {
	if ok {
		return allowed
	}
	return denied
}

// liteFilter is a filter with its value in stored form.
type liteFilter struct {
	filter
	col   int
	value any
	list  []any
}

// liteTables returns the tables of a binding.
func (b *binding) liteTables(sc *litedb.Schema) (out []*litedb.Table) {
	if b.schema != "public" && b.schema != "*" {
		return nil
	}
	for name, t := range sc.Tables {
		if t.Exposed() && !t.View && (b.table == "*" || b.table == name) {
			out = append(out, t)
		}
	}
	return out
}

func (b *binding) liteFilters(t *litedb.Table) ([]liteFilter, error) {
	bad := func(msg string) error {
		return &pgconn.PgError{Severity: "ERROR", Code: "P0001", Message: msg}
	}
	index := func(name string) int {
		return slices.IndexFunc(t.Columns, func(c litedb.Column) bool { return c.Name == name })
	}
	var out []liteFilter
	for _, f := range b.filters {
		x := liteFilter{filter: f, col: index(f.column)}
		if x.col < 0 {
			return nil, bad("invalid column for filter " + f.column)
		}
		col := &t.Columns[x.col]
		var err error
		switch f.op {
		case "in":
			for _, v := range splitArray(f.value) {
				var e any
				if e, err = col.FromText(v); err != nil {
					return nil, err
				}
				x.list = append(x.list, e)
			}
			if len(x.list) > 100 {
				return nil, bad("too many values for `in` filter. Maximum 100")
			}
		case "is":
			switch {
			case !slices.Contains([]string{"null", "true", "false", "unknown"}, f.value):
				return nil, bad("invalid value for is filter: must be null, true, false, or unknown")
			case f.value != "null" && col.Type != litedb.Bool:
				return nil, bad("is " + f.value + " filter requires a boolean column, got " + col.PGType)
			}
		case "like", "ilike":
			if col.Type != litedb.Text {
				return nil, bad("operator " + f.op + " requires a text-compatible column type, got " + col.PGType)
			}
		case "match", "imatch":
			return nil, bad("operator " + f.op + " is not supported in SQLite mode")
		default:
			if x.value, err = col.FromText(f.value); err != nil {
				return nil, err
			}
		}
		out = append(out, x)
	}
	for _, c := range b.columns {
		if index(c) < 0 {
			return nil, bad("invalid column for select " + c)
		}
	}
	return out, nil
}

// splitArray reads the elements of {a,"b,c"}.
func splitArray(s string) (out []string) {
	s = strings.TrimSuffix(strings.TrimPrefix(s, "{"), "}")
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var cur []byte
	quoted, was := false, false
	flush := func() {
		v := string(cur)
		if !was {
			v = strings.TrimSpace(v)
		}
		out, cur, was = append(out, v), nil, false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s):
			i++
			cur = append(cur, s[i])
		case c == '"':
			if quoted = !quoted; quoted {
				cur, was = nil, true
			}
		case c == ',' && !quoted:
			flush()
		case was && !quoted: // spaces after the closing quote
		default:
			cur = append(cur, c)
		}
	}
	flush()
	return out
}

func (f *liteFilter) match(t *litedb.Table, row []any) bool {
	col, v := &t.Columns[f.col], row[f.col]
	var ok bool
	switch f.op {
	case "is":
		switch f.filter.value {
		case "true":
			ok = v == int64(1)
		case "false":
			ok = v == int64(0)
		default:
			ok = v == nil
		}
		return ok != f.negate
	case "isdistinct":
		return (v == nil || col.Compare(v, f.value) != 0) != f.negate
	}
	if v == nil {
		return false
	}
	switch f.op {
	case "in":
		ok = slices.ContainsFunc(f.list, func(x any) bool { return col.Compare(v, x) == 0 })
	case "like", "ilike":
		s, _ := v.(string)
		ok = litedb.Like(s, f.filter.value, f.op == "ilike")
	case "eq":
		ok = col.Compare(v, f.value) == 0
	case "neq":
		ok = col.Compare(v, f.value) != 0
	case "lt":
		ok = col.Compare(v, f.value) < 0
	case "lte":
		ok = col.Compare(v, f.value) <= 0
	case "gt":
		ok = col.Compare(v, f.value) > 0
	case "gte":
		ok = col.Compare(v, f.value) >= 0
	default:
		return false
	}
	return ok != f.negate
}

// liteSubscribe checks the bindings against the schema.
func (d *cdc) liteSubscribe(bs []*binding, claims string) error {
	const failed = "Unable to subscribe to changes with given parameters. "
	sc := d.s.lite.Schema()
	for _, b := range bs {
		if b.err != nil {
			return b.err
		}
		tables := b.liteTables(sc)
		if len(tables) == 0 {
			return &subscribeError{failed + "Please check Realtime is enabled for the given connect parameters: [" + b.describe() + "]"}
		}
		for _, t := range tables {
			if _, err := b.liteFilters(t); err != nil {
				msg := err.Error()
				if pe, ok := err.(*pgconn.PgError); ok {
					msg = describePgError(pe)
				}
				return &subscribeError{failed + "An exception happened so please check your connect parameters: [" + b.describe() + "]. Exception: " + msg}
			}
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, b := range bs {
		select {
		case <-b.c.quit: // the channel ended meanwhile
		default:
			b.claims = claims
			d.live[b.id] = b
		}
	}
	return nil
}

// liteDeliver sends committed changes to the channels that may see them.
func (d *cdc) liteDeliver(list []litedb.Change) error {
	return d.s.lite.Read(d.s.ctx, func(tx *litedb.Tx) error {
		for i := range list {
			c := &list[i]
			t := tx.S.Tables[c.Table.Name]
			if t == nil || !t.Exposed() || !slices.EqualFunc(t.Columns, c.Table.Columns, func(a, b litedb.Column) bool { return a.Name == b.Name && a.Type == b.Type }) {
				continue // the table changed or is gone
			}
			if err := d.liteChange(tx, t, c); err != nil {
				return err
			}
		}
		return nil
	})
}

func (d *cdc) liteChange(tx *litedb.Tx, t *litedb.Table, c *litedb.Change) error {
	row := c.New
	if c.Op == "DELETE" {
		row = c.Old
	}
	type entry struct {
		b      *binding
		claims string
	}
	var want []entry
	d.mu.Lock()
	for _, b := range d.live {
		if (b.action == "*" || b.action == c.Op) && (b.schema == "public" || b.schema == "*") && (b.table == "*" || b.table == t.Name) {
			want = append(want, entry{b, b.claims})
		}
	}
	d.mu.Unlock()
	may := map[string]bool{} // by claims
	groups := map[string][]string{}
	cols := map[string][]string{}
	for _, e := range want {
		filters, err := e.b.liteFilters(t)
		if err != nil || slices.ContainsFunc(filters, func(f liteFilter) bool { return !f.match(t, row) }) {
			continue
		}
		ok, checked := may[e.claims]
		if !checked {
			ok, err = tx.Visible(liteCaller(e.claims, ""), t, row)
			if err != nil {
				if d.s.ctx.Err() != nil {
					return err
				}
				ok = false // no privilege, an unknown role or a policy that fails
			}
			may[e.claims] = ok
		}
		if !ok {
			continue
		}
		k := "*"
		if e.b.columns != nil {
			k = string(encode(e.b.columns))
		}
		groups[k], cols[k] = append(groups[k], e.b.id.String()), e.b.columns
	}
	for k, ids := range groups {
		d.deliver(c.Op, ids, d.litePayload(t, c, cols[k]))
	}
	return nil
}

var pgTypeNames = map[string]string{"smallint": "int2", "integer": "int4", "bigint": "int8", "real": "float4", "double precision": "float8",
	"boolean": "bool", "timestamp with time zone": "timestamptz", "timestamp without time zone": "timestamp", "time without time zone": "time",
	"character varying": "varchar", "character": "bpchar"}

func (d *cdc) litePayload(t *litedb.Table, c *litedb.Change, only []string) []byte {
	type column struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	key := func(n string) bool { return slices.Contains(t.PK, n) }
	columns := []column{}
	size := 0
	record := func(row []any, keys bool) map[string]json.RawMessage {
		out := map[string]json.RawMessage{}
		for i, col := range t.Columns {
			if (keys || only != nil && !slices.Contains(only, col.Name)) && !key(col.Name) {
				continue
			}
			v := col.JSON(row[i])
			size += len(col.Name) + len(v)
			out[col.Name] = v
		}
		return out
	}
	for _, col := range t.Columns {
		if only == nil || slices.Contains(only, col.Name) || key(col.Name) {
			typ := pgTypeNames[col.PGType]
			if typ == "" {
				typ = col.PGType
			}
			columns = append(columns, column{col.Name, typ})
		}
	}
	p := struct {
		Schema  string                     `json:"schema"`
		Table   string                     `json:"table"`
		Type    string                     `json:"type"`
		Time    string                     `json:"commit_timestamp"`
		Columns []column                   `json:"columns"`
		Record  map[string]json.RawMessage `json:"record,omitempty"`
		Old     map[string]json.RawMessage `json:"old_record,omitempty"`
		Errors  []string                   `json:"errors"`
	}{Schema: "public", Table: t.Name, Type: c.Op, Time: c.Time.UTC().Format("2006-01-02T15:04:05.000Z"), Columns: columns}
	if c.Op != "DELETE" {
		p.Record = record(c.New, false)
	}
	if c.Op != "INSERT" {
		p.Old = record(c.Old, true)
	}
	if size > d.s.lim.maxRecordBytes {
		p.Errors = []string{"Error 413: Payload Too Large"}
		for _, m := range []map[string]json.RawMessage{p.Record, p.Old} {
			for k, v := range m {
				if len(v) > 64 {
					delete(m, k)
				}
			}
		}
	}
	b, _ := json.Marshal(p)
	return b
}
