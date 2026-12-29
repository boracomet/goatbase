// Package litedb is the SQLite database of GoatBase's SQLite mode. It owns
// the file, understands PostgreSQL's policy statements and is the only place
// that builds the SQL which enforces them.
package litedb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// DB has one connection for writing and a few for reading.
type DB struct {
	w, r   *sql.DB
	schema atomic.Pointer[Schema]
	// commit is held while a schema change becomes visible, so that no reader
	// sees new rows with old policies.
	commit  sync.RWMutex
	order   sync.Mutex
	pending []rawChange // filled by the hook of the only writing connection
	hooks   []func([]Change)
	hookMu  sync.Mutex
	onLoad  []func(*Schema)
}

// Table describes a table or view.
type Table struct {
	Name    string // tables of the other schemas are called "auth.users"
	View    bool
	RLS     bool
	Columns []Column
	PK      []string
	Uniques [][]string
	FKs     []ForeignKey
	Virtual bool
	rowid   string // name that reaches the row's key, "" if there is none
	idAlias string // the INTEGER PRIMARY KEY column
	byName  map[string]*Column
}

// ForeignKey is a reference to another table.
type ForeignKey struct {
	Name  string
	Table string
	Cols  [][2]string // column, referenced column
	// What a delete does here: NO ACTION, RESTRICT, CASCADE, SET NULL or SET DEFAULT.
	OnDelete string
}

func (t *Table) Column(name string) *Column { return t.byName[name] }

func (t *Table) short() string { return t.Name[strings.IndexByte(t.Name, '.')+1:] }

func (t *Table) kind() string {
	if t.View {
		return "view"
	}
	return "table"
}

// Exposed tells whether the REST API may know the table.
func (t *Table) Exposed() bool { return !internal(t.Name) && !t.Virtual }

func internal(name string) bool {
	return strings.Contains(name, ".") || strings.HasPrefix(asciiLower(name), "sqlite_")
}

type grantKey struct{ table, role, priv string }

// Schema is an immutable snapshot of the tables, policies and grants.
type Schema struct {
	Tables   map[string]*Table
	policies map[string][]*Policy
	grants   map[grantKey]bool
	raw      map[string]string // CREATE statements, to notice changes
}

// Change is a committed row change. Records follow the column order.
type Change struct {
	Table  *Table
	Op     string // INSERT, UPDATE or DELETE
	Old    []any
	New    []any
	Time   time.Time
	schema *Schema
}

type rawChange struct {
	table    string
	op       string
	id       int64
	old, new []any
}

type connector struct {
	d   *sqlite.Driver
	dsn string
}

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.d.Open(c.dsn) }
func (c connector) Driver() driver.Driver                        { return c.d }

// Open opens or creates the database file.
func Open(ctx context.Context, path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Password hashes live here: only the owner may read the file.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db := &DB{}
	d := &sqlite.Driver{}
	register(d)
	d.RegisterConnectionHook(func(c sqlite.ExecQuerierContext, dsn string) error {
		if strings.Contains(dsn, "query_only") {
			return nil
		}
		h, ok := c.(sqlite.HookRegisterer)
		if !ok {
			return errors.New("sqlite: hooks are not available")
		}
		h.RegisterPreUpdateHook(db.record)
		return nil
	})
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := func(pragmas ...string) string {
		q := url.Values{"_dqs": {"0"}, "_pragma": append([]string{"busy_timeout(10000)", "foreign_keys(1)"}, pragmas...)}
		return (&url.URL{Scheme: "file", Path: abs}).String() + "?" + q.Encode()
	}
	db.w = sql.OpenDB(connector{d, dsn("journal_mode(WAL)", "synchronous(NORMAL)", "recursive_triggers(1)", "cache_size(-4000)") + "&_txlock=immediate"})
	db.w.SetMaxOpenConns(1)
	db.r = sql.OpenDB(connector{d, dsn("query_only(1)", "cache_size(-2000)")})
	db.r.SetMaxOpenConns(8)
	db.r.SetMaxIdleConns(2)
	db.r.SetConnMaxIdleTime(time.Minute)
	if err := db.init(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func (db *DB) init(ctx context.Context) error {
	return db.inTx(ctx, true, func(tx *Tx) error {
		_, err := tx.tx.ExecContext(ctx, schemaSQL)
		return err
	})
}

func (db *DB) Close() error {
	err := errors.Join(db.r.Close(), db.w.Close())
	return err
}

// OnChange registers a function that gets the row changes of each commit.
func (db *DB) OnChange(f func([]Change)) {
	db.hookMu.Lock()
	defer db.hookMu.Unlock()
	db.hooks = append(db.hooks, f)
}

// OnSchema registers a function that gets the schema now and after changes.
func (db *DB) OnSchema(f func(*Schema)) {
	db.commit.Lock()
	defer db.commit.Unlock()
	db.onLoad = append(db.onLoad, f)
	f(db.schema.Load())
}

// Schema returns the current snapshot.
func (db *DB) Schema() *Schema { return db.schema.Load() }

func (db *DB) record(d sqlite.SQLitePreUpdateData) {
	c := rawChange{table: d.TableName, id: d.NewRowID}
	if d.Op == opDelete {
		c.id = d.OldRowID
	}
	row := func(get func(...any) error) []any {
		vals := make([]any, d.Count())
		if get(vals...) != nil {
			return nil
		}
		return vals
	}
	switch d.Op {
	case opInsert:
		c.op, c.new = "INSERT", row(d.New)
	case opUpdate:
		c.op, c.old, c.new = "UPDATE", row(d.Old), row(d.New)
	case opDelete:
		c.op, c.old = "DELETE", row(d.Old)
	}
	db.pending = append(db.pending, c)
}

const (
	opDelete = 9
	opInsert = 18
	opUpdate = 23
)

// Tx is a transaction with the schema that belongs to it.
type Tx struct {
	S   *Schema
	ctx context.Context
	db  *DB
	tx  *sql.Tx
}

// Read runs f on a consistent snapshot.
func (db *DB) Read(ctx context.Context, f func(*Tx) error) error {
	db.commit.RLock()
	s := db.schema.Load()
	tx, err := db.r.BeginTx(ctx, nil)
	if err == nil {
		// The first read fixes the snapshot.
		var n int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT 1 FROM sqlite_schema LIMIT 1)").Scan(&n); err != nil {
			tx.Rollback()
		}
	}
	db.commit.RUnlock()
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	return dbErr(f(&Tx{s, ctx, db, tx}))
}

// Write runs f in a write transaction; there is only one at a time.
func (db *DB) Write(ctx context.Context, f func(*Tx) error) error { return db.inTx(ctx, false, f) }

// ErrRollback makes Write undo everything and return nil.
var ErrRollback = errors.New("rollback")

func (db *DB) inTx(ctx context.Context, ddl bool, f func(*Tx) error) error {
	tx, err := db.w.BeginTx(ctx, nil)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	db.pending = nil
	t := &Tx{db.schema.Load(), ctx, db, tx}
	if err := f(t); err != nil {
		if err == ErrRollback {
			return nil
		}
		return dbErr(err)
	}
	next := t.S
	if ddl {
		if next, err = loadSchema(ctx, tx, t.S); err != nil {
			return dbErr(err)
		}
		t.S = next
	}
	if err := t.canonical(); err != nil {
		return dbErr(err)
	}
	var out []Change
	at := time.Now()
	db.hookMu.Lock()
	hooks := slices.Clone(db.hooks)
	db.hookMu.Unlock()
	if len(hooks) > 0 {
		out = next.changes(db.pending, at)
	}
	db.pending = nil
	db.order.Lock() // the hooks see the commits in order
	defer db.order.Unlock()
	if ddl {
		db.commit.Lock()
		if err = tx.Commit(); err == nil {
			db.schema.Store(next)
			for _, f := range db.onLoad {
				f(next)
			}
		}
		db.commit.Unlock()
	} else {
		err = tx.Commit()
	}
	if err != nil {
		return dbErr(err)
	}
	if len(out) > 0 {
		for _, f := range hooks {
			f(out)
		}
	}
	return nil
}

func (s *Schema) changes(raw []rawChange, at time.Time) (out []Change) {
	for _, c := range raw {
		t := s.Tables[c.table]
		if t == nil || internal(t.Name) || t.Virtual {
			continue
		}
		o, ok1 := t.stored(c.old)
		n, ok2 := t.stored(c.new)
		if ok1 && ok2 {
			out = append(out, Change{Table: t, Op: c.op, Old: o, New: n, Time: at, schema: s})
		}
	}
	return
}

// stored spreads the values of a hook, which has no virtual columns.
func (t *Table) stored(vals []any) ([]any, bool) {
	if vals == nil {
		return nil, true
	}
	out := make([]any, len(t.Columns))
	n := 0
	for i := range t.Columns {
		if t.Columns[i].Virtual && len(vals) != len(t.Columns) {
			continue
		}
		if n >= len(vals) {
			return nil, false
		}
		out[i] = vals[n]
		n++
	}
	return out, n == len(vals)
}

// canonical brings what plain SQL and triggers wrote into the stored form of
// the column types and refuses values the type does not allow.
func (tx *Tx) canonical() error {
	type key struct {
		table string
		id    int64
	}
	raw := tx.db.pending
	last := make(map[key]int, len(raw))
	for i, c := range raw {
		last[key{c.table, c.id}] = i
	}
	for i := range raw {
		c := &raw[i]
		t := tx.S.Tables[c.table]
		if c.new == nil || t == nil || t.Virtual || t.rowid == "" || internal(t.Name) && !strings.HasPrefix(t.Name, "storage.") {
			continue
		}
		vals, ok := t.stored(c.new)
		if !ok {
			continue
		}
		final := last[key{c.table, c.id}] == i
		b := (&SQL{}).W("UPDATE main.", Quote(t.Name), " SET ")
		n := 0
		for j := range t.Columns {
			col := &t.Columns[j]
			if col.Generated {
				continue
			}
			v, err := col.canonical(vals[j])
			if err != nil {
				if final {
					return err
				}
				continue
			}
			if sameValue(v, vals[j]) {
				continue
			}
			if n++; n > 1 {
				b.W(", ")
			}
			b.W(Quote(col.Name), " = ").Arg(v)
			vals[j] = v
		}
		c.new = vals
		if n == 0 || !final {
			continue
		}
		b.W(" WHERE ", t.rowid, " = ").Arg(c.id)
		if err := tx.Exec(b); err != nil {
			return err
		}
	}
	// The corrections belong to the changes that are already recorded.
	tx.db.pending = raw
	return nil
}

func sameValue(a, b any) bool {
	if x, ok := a.([]byte); ok {
		y, ok := b.([]byte)
		return ok && string(x) == string(y)
	}
	if _, ok := b.([]byte); ok {
		return false
	}
	return a == b
}

// Exec runs a statement.
func (tx *Tx) Exec(q *SQL) error {
	_, err := tx.tx.ExecContext(tx.ctx, q.String(), q.Args...)
	return dbErr(err)
}

// Rows calls f for each row.
func (tx *Tx) Rows(q *SQL, f func(scan func(...any) error) error) error {
	rows, err := tx.tx.QueryContext(tx.ctx, q.String(), q.Args...)
	if err != nil {
		return dbErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := f(rows.Scan); err != nil {
			return dbErr(err)
		}
	}
	return dbErr(rows.Err())
}

// Row scans the first row; found is false when there is none.
func (tx *Tx) Row(q *SQL, dst ...any) (found bool, err error) {
	err = tx.Rows(q, func(scan func(...any) error) error {
		if found {
			return nil
		}
		found = true
		return scan(dst...)
	})
	return
}

var constraintRe = regexp.MustCompile(`(UNIQUE|NOT NULL|CHECK|FOREIGN KEY|datatype mismatch)(?: constraint failed)?(?:: (.*?))?(?: \(\d+\))?$`)

// constraintError is a violation before it is put in PostgreSQL's words.
type constraintError struct {
	kind string // UNIQUE, NOT NULL, CHECK, FOREIGN KEY
	what string // columns or the constraint's name
	err  error
}

func (e *constraintError) Error() string { return e.err.Error() }

func dbErr(err error) error {
	var se *sqlite.Error
	if err == nil || !errors.As(err, &se) {
		return err
	}
	msg := se.Error()
	if _, m, ok := strings.Cut(msg, failMark); ok && len(m) >= 5 {
		m, _, _ = strings.Cut(m, " (1)")
		return pgErr(m[:5], m[5:])
	}
	switch se.Code() & 0xff {
	case 19: // SQLITE_CONSTRAINT
		if m := constraintRe.FindStringSubmatch(msg); m != nil {
			return &constraintError{m[1], m[2], err}
		}
		msg = strings.TrimPrefix(msg, "constraint failed: ")
		if i := strings.LastIndex(msg, " ("); i > 0 {
			msg = msg[:i]
		}
		return pgErr("P0001", msg) // RAISE(ABORT) in a trigger
	case 20:
		return pgErr("42804", "datatype mismatch")
	case 5, 6:
		return pgErr("55P03", "the database is locked")
	case 13:
		return pgErr("53100", "the disk is full")
	case 18:
		return pgErr("54000", "the value is too big")
	case 9:
		return pgErr("57014", "canceling statement due to user request")
	case 1:
		msg = strings.TrimPrefix(msg, "SQL logic error: ")
		if i := strings.LastIndex(msg, " ("); i > 0 {
			msg = msg[:i]
		}
		return pgErr("42601", msg)
	}
	return err
}
