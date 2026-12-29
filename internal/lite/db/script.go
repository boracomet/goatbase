package litedb

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Exec runs a script as administrator in one transaction. Besides SQLite's
// own statements it takes PostgreSQL's policy and grant statements and the
// column forms that migrations for Supabase use.
func (db *DB) Exec(ctx context.Context, script string) error {
	_, _, err := db.run(ctx, script, nil)
	return err
}

// Query runs SQL as administrator and returns the rows of the last statement.
func (db *DB) Query(ctx context.Context, query string, args ...any) ([]string, [][]any, error) {
	return db.run(ctx, query, args)
}

func (db *DB) run(ctx context.Context, script string, args []any) (cols []string, rows [][]any, err error) {
	toks, err := tokenize(script)
	if err != nil {
		return nil, nil, err
	}
	var stmts [][]token
	for _, st := range split(toks) {
		switch w := st[0]; {
		case w.is("begin") || w.is("commit") || w.is("end") || w.is("start") || w.is("abort"):
			continue // the script is one transaction anyway
		case w.is("rollback") || w.is("savepoint") || w.is("release"):
			return nil, nil, notSupported(strings.ToUpper(w.s))
		}
		if err := guard(st); err != nil {
			return nil, nil, err
		}
		stmts = append(stmts, st)
	}
	if len(stmts) == 0 {
		return nil, nil, nil
	}
	if len(stmts) > 1 && len(args) > 0 {
		return nil, nil, pgErr("42601", "cannot insert multiple commands into a prepared statement")
	}
	if !slices.ContainsFunc(stmts, writes) {
		err = db.Read(ctx, func(tx *Tx) error {
			for _, st := range stmts {
				if cols, rows, err = collect(ctx, tx.tx, render(rewrite(st)), args); err != nil {
					return err
				}
			}
			return nil
		})
		return cols, rows, plain(err)
	}
	ddl := slices.ContainsFunc(stmts, func(st []token) bool {
		return !slices.Contains([]string{"insert", "update", "delete", "replace", "with", "select", "values"}, st[0].s)
	})
	err = db.inTx(ctx, ddl, func(tx *Tx) error {
		for _, st := range stmts {
			if cols, rows, err = tx.statement(st, args); err != nil {
				return err
			}
		}
		return nil
	})
	return cols, rows, plain(err)
}

// plain words a constraint violation for the administrator.
func plain(err error) error {
	c, ok := err.(*constraintError)
	if !ok {
		return err
	}
	code := map[string]string{"UNIQUE": "23505", "NOT NULL": "23502", "CHECK": "23514", "FOREIGN KEY": "23503"}[c.kind]
	msg := c.kind + " constraint failed"
	if c.what != "" {
		msg += ": " + c.what
	}
	return pgErr(code, msg)
}

func notSupported(what string) error {
	return pgErr("0A000", what+" is not supported in SQLite mode")
}

func writes(st []token) bool {
	switch st[0].s {
	case "select", "values", "explain", "pragma":
		return false
	case "with":
		return slices.ContainsFunc(st, func(t token) bool {
			return t.is("insert") || t.is("update") || t.is("delete") || t.is("replace")
		})
	}
	return true
}

var pragmas = []string{"table_info", "table_xinfo", "table_list", "index_list", "index_info", "index_xinfo", "foreign_key_list", "foreign_key_check",
	"integrity_check", "quick_check", "page_count", "page_size", "freelist_count", "compile_options", "user_version", "encoding", "journal_mode",
	"function_list", "collation_list", "foreign_keys", "schema_version"}

// guard refuses what would reach outside the database file or behind the
// access rules.
func guard(st []token) error {
	at := func(i int) token {
		if i < len(st) {
			return st[i]
		}
		return token{}
	}
	switch w := st[0]; {
	case w.k != tIdent && !w.op("("):
		return syntaxErr(w.s)
	case w.is("attach"), w.is("detach"), w.is("vacuum"), w.is("reindex"), w.is("copy"), w.is("do"), w.is("call"), w.is("set"), w.is("notify"), w.is("listen"), w.is("truncate"):
		return notSupported(strings.ToUpper(w.s))
	case w.is("pragma"):
		if !slices.Contains(pragmas, at(1).s) || slices.ContainsFunc(st, func(t token) bool { return t.op("=") }) ||
			len(st) > 2 && slices.Contains([]string{"journal_mode", "foreign_keys", "user_version", "schema_version", "encoding", "page_size"}, at(1).s) {
			return notSupported("this PRAGMA")
		}
	case w.is("create"):
		i := 1
		if at(1).is("or") && at(2).is("replace") {
			i = 3
		}
		switch k := at(i).s; k {
		case "table", "index", "unique", "view", "trigger", "policy":
			if i == 3 {
				return notSupported("CREATE OR REPLACE")
			}
		case "virtual":
			if !slices.ContainsFunc(st, func(t token) bool { return t.is("fts5") || t.is("rtree") }) {
				return notSupported("this virtual table")
			}
		default:
			return notSupported("CREATE " + strings.ToUpper(k))
		}
	case w.is("alter"):
		if !at(1).is("table") && !at(1).is("publication") {
			return notSupported("ALTER " + strings.ToUpper(at(1).s))
		}
	}
	if st[0].is("select") || st[0].is("explain") || st[0].is("pragma") || st[0].is("values") {
		return nil
	}
	for i, t := range st {
		if t.k == tQuoted && strings.HasPrefix(asciiLower(t.s), "goatbase.") || t.name() && asciiLower(t.s) == "goatbase" && at(i+1).op(".") ||
			t.is("sqlite_schema") || t.is("sqlite_master") {
			return pgErr("42501", "the internal tables can only be read")
		}
	}
	return nil
}

// spaced keeps tokens together that were written together: SQLite names a
// column like its expression.
func spaced(a, b token) bool {
	switch {
	case a.op("."), b.op("."), a.op("("), b.op(")"), b.op(","):
		return false
	case b.op("(") && b.end == 0: // made by tableDDL
		return false
	}
	return b.end == 0 || a.end != b.pos || a.k == tString && b.k == tString
}

func render(st []token) string {
	var b strings.Builder
	for i, t := range st {
		if i > 0 && spaced(st[i-1], t) {
			b.WriteByte(' ')
		}
		switch t.k {
		case tQuoted:
			b.WriteString(Quote(t.s))
		case tString:
			b.WriteString("'" + strings.ReplaceAll(t.s, "'", "''") + "'")
		default:
			b.WriteString(t.s)
		}
	}
	return b.String()
}

var internalSchemas = []string{"auth", "storage", "realtime"}

// rewrite resolves the schemas: public disappears, auth.users is the table
// "auth.users".
func rewrite(st []token) []token {
	var out []token
	for i := 0; i < len(st); i++ {
		t := st[i]
		if t.name() && i+2 < len(st) && st[i+1].op(".") && st[i+2].name() && (i == 0 || !st[i-1].op(".")) {
			switch n := st[i+2]; {
			case t.s == "public":
				i++
				continue
			case slices.Contains(internalSchemas, t.s):
				out = append(out, token{k: tQuoted, s: t.s + "." + n.s})
				i += 2
				continue
			}
		}
		// '...'::type is how pg_dump writes literals.
		if t.op("::") && i > 0 && st[i-1].k == tString && i+1 < len(st) {
			i++
			if st[i].is("character") || st[i].is("double") {
				i++
			}
			for i+1 < len(st) && (st[i+1].op("[") || st[i+1].op("]")) {
				i++
			}
			continue
		}
		out = append(out, t)
	}
	return out
}

func collect(ctx context.Context, tx *sql.Tx, q string, args []any) ([]string, [][]any, error) {
	res, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, dbErr(err)
	}
	defer res.Close()
	cols, err := res.Columns()
	if err != nil {
		return nil, nil, err
	}
	types, err := res.ColumnTypes()
	if err != nil {
		return nil, nil, err
	}
	rows := [][]any{}
	for res.Next() {
		row, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range row {
			ptrs[i] = &row[i]
		}
		if err := res.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		for i, v := range row {
			t, _, _, _ := typeOf(types[i].DatabaseTypeName())
			switch x := v.(type) {
			case time.Time: // the driver parses some declared types
				row[i] = formatTime(t, x)
			case int64:
				if t == Bool && (x == 0 || x == 1) && types[i].DatabaseTypeName() != "" {
					row[i] = x == 1
				}
			}
		}
		rows = append(rows, row)
	}
	return cols, rows, dbErr(res.Err())
}

// statement runs one statement of a script.
func (tx *Tx) statement(st []token, args []any) ([]string, [][]any, error) {
	at := func(i int) token {
		if i < len(st) {
			return st[i]
		}
		return token{}
	}
	switch {
	case st[0].is("comment"), st[0].is("alter") && at(1).is("publication"):
		return nil, nil, publication(st)
	case at(1).is("policy") && st[0].is("create"):
		return nil, nil, tx.createPolicy(st)
	case at(1).is("policy") && st[0].is("drop"):
		return nil, nil, tx.dropPolicy(st)
	case st[0].is("grant"), st[0].is("revoke"):
		return nil, nil, tx.grant(st)
	}
	if st[0].is("alter") {
		if done, err := tx.rowSecurity(st); done || err != nil {
			return nil, nil, err
		}
	}
	st = rewrite(st)
	if st[0].is("create") && (at(1).is("table")) || st[0].is("alter") {
		var err error
		if st, err = tableDDL(st); err != nil {
			return nil, nil, err
		}
	}
	if internalDDL(st) {
		return nil, nil, pgErr("42501", "the tables of auth, storage and realtime cannot be changed")
	}
	cols, rows, err := collect(tx.ctx, tx.tx, render(st), args)
	if err != nil {
		return nil, nil, err
	}
	switch st[0].s {
	case "drop":
		err = tx.forget()
	case "alter":
		err = tx.renamed(st)
	}
	return cols, rows, err
}

func publication(st []token) error {
	// Every table can send its changes; there are no publications to fill.
	if st[0].is("comment") || len(st) > 4 && st[2].s == "supabase_realtime" {
		return nil
	}
	return notSupported("ALTER PUBLICATION")
}

// internalDDL finds DROP, ALTER and the like on an internal table. Foreign
// keys to and triggers on auth.users are allowed.
func internalDDL(st []token) bool {
	hit := func(t token) bool {
		if t.k != tQuoted {
			return false
		}
		s, _, ok := strings.Cut(t.s, ".")
		return ok && slices.Contains(internalSchemas, asciiLower(s))
	}
	switch st[0].s {
	case "drop":
		return slices.ContainsFunc(st, hit)
	case "alter":
		return len(st) > 2 && (hit(st[2]) || slices.ContainsFunc(st[:min(len(st), 6)], hit) && !slices.ContainsFunc(st, func(t token) bool { return t.is("references") }))
	case "create":
		if st[1].is("trigger") {
			return false
		}
		for _, t := range st {
			if t.op("(") || t.is("references") || t.is("as") {
				return false
			}
			if hit(t) {
				return true
			}
		}
	}
	return false
}

func (tx *Tx) meta(q string, args ...any) error {
	_, err := tx.tx.ExecContext(tx.ctx, q, args...)
	return dbErr(err)
}

// forget removes the rules of dropped tables, so that a new table of the
// same name starts closed.
func (tx *Tx) forget() error {
	for _, t := range [][2]string{{"tables", "name"}, {"policies", `"table"`}, {"grants", `"table"`}} {
		if err := tx.meta(fmt.Sprintf(`DELETE FROM "goatbase.%s" WHERE %s NOT IN (SELECT name FROM sqlite_schema WHERE type IN ('table', 'view'))`, t[0], t[1])); err != nil {
			return err
		}
	}
	return nil
}

func (tx *Tx) renamed(st []token) error {
	// ALTER TABLE a RENAME TO b
	n := len(st)
	if n < 6 || !st[n-2].is("to") || !st[n-3].is("rename") {
		return nil
	}
	from, to := st[n-4].s, st[n-1].s
	if err := tx.tx.QueryRowContext(tx.ctx, "SELECT name FROM sqlite_schema WHERE type = 'table' AND name = ? COLLATE NOCASE", to).Scan(&to); err != nil {
		return err
	}
	for _, t := range [][2]string{{"tables", "name"}, {"policies", `"table"`}, {"grants", `"table"`}} {
		if err := tx.meta(fmt.Sprintf(`UPDATE "goatbase.%s" SET %s = ? WHERE %s = ? COLLATE NOCASE`, t[0], t[1], t[1]), to, from); err != nil {
			return err
		}
	}
	return nil
}

// reader walks over the tokens of one of PostgreSQL's own statements.
type reader struct {
	policyParser
	src []token
}

func newReader(st []token) *reader {
	return &reader{policyParser{toks: rewrite(st)}, st}
}

func (r *reader) ident() (string, error) {
	t := r.next()
	if !t.name() {
		r.i--
		return "", r.unexpected()
	}
	return t.s, nil
}

func (r *reader) end() error {
	if r.i < len(r.toks) {
		return r.unexpected()
	}
	return nil
}

// relation finds a table that exists at this point of the script.
func (tx *Tx) relation(name string) (string, bool, error) {
	var got, typ string
	err := tx.tx.QueryRowContext(tx.ctx, "SELECT name, type FROM sqlite_schema WHERE type IN ('table', 'view') AND name = ? COLLATE NOCASE", name).Scan(&got, &typ)
	if err == sql.ErrNoRows {
		return "", false, pgErr("42P01", `relation "`+name+`" does not exist`)
	}
	if err == nil && (strings.HasPrefix(got, "goatbase.") || strings.HasPrefix(got, "auth.") || strings.HasPrefix(got, "sqlite_")) {
		return "", false, pgErr("42501", `must be owner of table `+name)
	}
	return got, typ == "view", dbErr(err)
}

func (tx *Tx) createPolicy(st []token) error {
	r := newReader(st)
	r.i = 2
	p := Policy{Permissive: true, Command: "ALL"}
	var err error
	if p.Name, err = r.ident(); err != nil {
		return err
	}
	if !r.word("on") {
		return r.unexpected()
	}
	tb, err := r.ident()
	if err != nil {
		return err
	}
	var view bool
	if p.Table, view, err = tx.relation(tb); err != nil {
		return err
	}
	if view {
		return pgErr("42809", `"`+tb+`" is not a table`)
	}
	if r.word("as") {
		switch {
		case r.word("permissive"):
		case r.word("restrictive"):
			p.Permissive = false
		default:
			return r.unexpected()
		}
	}
	if r.word("for") {
		c := r.next().s
		if !slices.Contains([]string{"all", "select", "insert", "update", "delete"}, c) {
			r.i--
			return r.unexpected()
		}
		p.Command = strings.ToUpper(c)
	}
	if r.word("to") {
		for {
			role, err := r.ident()
			if err != nil {
				return err
			}
			if !slices.Contains(knownRoles, role) {
				return pgErr("42704", `role "`+role+`" does not exist`)
			}
			p.Roles = append(p.Roles, role)
			if !r.op(",") {
				break
			}
		}
	} else {
		p.Roles = []string{"public"}
	}
	clause := func() (string, error) {
		if err := r.want("("); err != nil {
			return "", err
		}
		start, level := r.i, 1
		for ; r.i < len(r.toks); r.i++ {
			if t := r.toks[r.i]; t.op("(") {
				level++
			} else if t.op(")") {
				if level--; level == 0 {
					break
				}
			}
		}
		if level > 0 || r.i == start {
			return "", r.unexpected()
		}
		r.i++
		return source(r.toks[start : r.i-1]), nil
	}
	if r.word("using") {
		if p.Using, err = clause(); err != nil {
			return err
		}
		if p.Command == "INSERT" {
			return pgErr("42601", "only WITH CHECK expression allowed for INSERT")
		}
	}
	if r.word("with", "check") {
		if p.Check, err = clause(); err != nil {
			return err
		}
		if p.Command == "SELECT" || p.Command == "DELETE" {
			return pgErr("42601", "WITH CHECK cannot be applied to SELECT or DELETE")
		}
	}
	if err := r.end(); err != nil {
		return err
	}
	var n int
	if err := tx.tx.QueryRowContext(tx.ctx, `SELECT count(*) FROM "goatbase.policies" WHERE "table" = ? AND name = ?`, p.Table, p.Name).Scan(&n); err != nil {
		return dbErr(err)
	}
	if n > 0 {
		return pgErr("42710", `policy "`+p.Name+`" for table "`+tb+`" already exists`)
	}
	null := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	// The expressions are translated when the whole script has run.
	return tx.meta(`INSERT INTO "goatbase.policies" VALUES (?, ?, ?, ?, ?, ?, ?)`, p.Table, p.Name, p.Permissive, p.Command, strings.Join(p.Roles, ","), null(p.Using), null(p.Check))
}

var knownRoles = []string{"public", "anon", "authenticated", "service_role"}

// source writes tokens back so that tokenize reads the same again.
func source(toks []token) string {
	s := render(toks)
	return strings.NewReplacer("( ", "(", " )", ")", " ,", ",").Replace(s)
}

func (tx *Tx) dropPolicy(st []token) error {
	r := newReader(st)
	r.i = 2
	quiet := r.word("if", "exists")
	name, err := r.ident()
	if err != nil {
		return err
	}
	if !r.word("on") {
		return r.unexpected()
	}
	tb, err := r.ident()
	if err != nil {
		return err
	}
	if !r.word("cascade") {
		r.word("restrict")
	}
	if err := r.end(); err != nil {
		return err
	}
	got, _, err := tx.relation(tb)
	if err != nil {
		if quiet {
			return nil
		}
		return err
	}
	res, err := tx.tx.ExecContext(tx.ctx, `DELETE FROM "goatbase.policies" WHERE "table" = ? AND name = ?`, got, name)
	if err != nil {
		return dbErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 && !quiet {
		return pgErr("42704", `policy "`+name+`" for table "`+tb+`" does not exist`)
	}
	return nil
}

// rowSecurity handles ALTER TABLE ... ENABLE ROW LEVEL SECURITY.
func (tx *Tx) rowSecurity(st []token) (bool, error) {
	r := newReader(st)
	n := len(r.toks)
	if n < 6 || !r.toks[n-1].is("security") || !r.toks[n-2].is("level") || !r.toks[n-3].is("row") {
		return false, nil
	}
	r.i = 2
	quiet := r.word("if", "exists")
	r.word("only")
	tb, err := r.ident()
	if err != nil {
		return true, err
	}
	got, view, err := tx.relation(tb)
	if err != nil {
		if quiet {
			return true, nil
		}
		return true, err
	}
	if view {
		return true, pgErr("42809", `"`+tb+`" is not a table`)
	}
	on := 0
	switch {
	case r.word("force") || r.word("no", "force"):
		return true, nil // nobody but the administrator owns tables
	case r.word("enable"):
		on = 1
	case r.word("disable"):
		if strings.Contains(got, ".") {
			return true, pgErr("42501", "row level security of "+got+" cannot be disabled")
		}
	default:
		return true, r.unexpected()
	}
	return true, tx.meta(`INSERT INTO "goatbase.tables" (name, rls) VALUES (?1, ?2) ON CONFLICT (name) DO UPDATE SET rls = ?2`, got, on)
}

var privileges = []string{"SELECT", "INSERT", "UPDATE", "DELETE"}

// grant handles GRANT and REVOKE on tables.
func (tx *Tx) grant(st []token) error {
	r := newReader(st)
	on := r.next().is("grant")
	if !on && r.word("grant", "option", "for") {
		return notSupported("GRANT OPTION")
	}
	var privs []string
	for {
		w := strings.ToUpper(r.next().s)
		switch {
		case w == "ALL":
			r.word("privileges")
			privs = privileges
		case slices.Contains(privileges, w):
			privs = append(privs, w)
		case slices.Contains([]string{"USAGE", "REFERENCES", "TRIGGER", "TRUNCATE", "EXECUTE", "MAINTAIN"}, w):
		default:
			return notSupported("this privilege or role grant")
		}
		if r.peek().op("(") {
			return notSupported("GRANT on columns")
		}
		if !r.op(",") {
			break
		}
	}
	if !r.word("on") {
		return r.unexpected()
	}
	var tables []string
	ignore := false
	switch {
	case r.word("schema"), r.word("sequence"), r.word("function"), r.word("all", "sequences", "in", "schema"), r.word("all", "functions", "in", "schema"), r.word("all", "routines", "in", "schema"):
		ignore = true // there is nothing of the kind to protect
		for r.i < len(r.toks) && !r.peek().is("to") && !r.peek().is("from") {
			r.i++
		}
	case r.word("all", "tables", "in", "schema"):
		if s, err := r.ident(); err != nil || s != "public" {
			return notSupported("GRANT on another schema than public")
		}
		rows, err := tx.tx.QueryContext(tx.ctx, "SELECT name FROM sqlite_schema WHERE type IN ('table', 'view') AND name NOT LIKE '%.%' AND name NOT LIKE 'sqlite\\_%' ESCAPE '\\'")
		if err != nil {
			return dbErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			tables = append(tables, n)
		}
		if err := rows.Err(); err != nil {
			return err
		}
	default:
		r.word("table")
		for {
			n, err := r.ident()
			if err != nil {
				return err
			}
			got, _, err := tx.relation(n)
			if err != nil {
				return err
			}
			tables = append(tables, got)
			if !r.op(",") {
				break
			}
		}
	}
	if on && !r.word("to") || !on && !r.word("from") {
		return r.unexpected()
	}
	var roles []string
	for {
		role, err := r.ident()
		if err != nil {
			return err
		}
		switch role {
		case "public":
			roles = append(roles, "anon", "authenticated")
		case "anon", "authenticated":
			roles = append(roles, role)
		case "service_role", "postgres", "supabase_admin", "authenticator":
		default:
			return pgErr("42704", `role "`+role+`" does not exist`)
		}
		if !r.op(",") {
			break
		}
	}
	if !r.word("cascade") {
		r.word("restrict")
	}
	if err := r.end(); err != nil || ignore {
		return err
	}
	for _, t := range tables {
		for _, role := range roles {
			for _, p := range privs {
				if err := tx.meta(`INSERT INTO "goatbase.grants" VALUES (?1, ?2, ?3, ?4) ON CONFLICT DO UPDATE SET granted = ?4`, t, role, p, on); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func word(s string) token { return token{k: tIdent, s: s} }
func oper(s string) token { return token{k: tOp, s: s} }

// tableDDL turns the column forms of PostgreSQL into SQLite's.
func tableDDL(st []token) ([]token, error) {
	var out []token
	depth := 0
	start := 0 // first token of the current column in out
	identity, key := false, false
	flush := func() error {
		if !identity {
			// PostgreSQL's primary keys are never null, SQLite's can be.
			def := out[start:]
			i := slices.IndexFunc(def, func(t token) bool { return t.is("primary") })
			if key && i > 0 && !(len(def) > 1 && def[1].is("integer") && i == 2) &&
				!slices.ContainsFunc(def, func(t token) bool { return t.is("null") }) {
				out = append(out, word("not"), word("null"))
			}
			key = false
			return nil
		}
		def := slices.Clone(out[start:])
		out = append(out[:start:start], def[0], word("integer"))
		rest := def[1:]
		if len(rest) > 0 && rest[0].k == tIdent && !rest[0].is("primary") && !rest[0].is("not") {
			rest = rest[1:]
		}
		if key {
			out = append(out, word("primary"), word("key"), word("autoincrement"))
			for i := 0; i < len(rest); i++ {
				if rest[i].is("primary") {
					i++
					continue
				}
				out = append(out, rest[i])
			}
		} else {
			out = append(out, rest...)
		}
		identity, key = false, false
		return nil
	}
	for i := 0; i < len(st); i++ {
		t := st[i]
		next := func(n int) token {
			if i+n < len(st) {
				return st[i+n]
			}
			return token{}
		}
		switch {
		case t.op("("):
			depth++
			out = append(out, t)
			if depth == 1 && st[0].is("create") {
				start = len(out)
			}
			continue
		case t.op(")"):
			if depth == 1 {
				if err := flush(); err != nil {
					return nil, err
				}
			}
			depth--
		case t.op(",") && depth == 1:
			if err := flush(); err != nil {
				return nil, err
			}
			out = append(out, t)
			start = len(out)
			continue
		case st[0].is("alter") && t.is("add"):
			out = append(out, t)
			if next(1).is("column") {
				out = append(out, st[i+1])
				i++
			}
			if next(1).is("if") {
				return nil, notSupported("ADD COLUMN IF NOT EXISTS")
			}
			start = len(out)
			continue
		case t.is("primary") && next(1).is("key") && len(out) > start && !next(2).op("("):
			key = true
		case t.is("generated") && (next(1).is("always") || next(1).is("by")):
			j := i + 2
			if next(1).is("by") {
				j++
			}
			if j+1 < len(st) && st[j].is("as") && st[j+1].is("identity") {
				identity = true
				i = j + 1
				if next(1).op("(") {
					for i++; i < len(st) && !st[i].op(")"); i++ {
					}
				}
				continue
			}
		case (t.is("serial") || t.is("bigserial") || t.is("smallserial")) && len(out) == start+1:
			identity = true
			out = append(out, word("integer"))
			continue
		case t.is("default") && next(1).k != tEOF:
			out = append(out, t)
			n := next(1)
			call := n.name() && next(2).op("(")
			if n.is("current_timestamp") || n.is("localtimestamp") {
				out = append(out, oper("("), word("now"), oper("("), oper(")"), oper(")"))
				i++
				continue
			}
			if !call {
				continue
			}
			out = append(out, oper("("))
			level := 0
			for i++; i < len(st); i++ {
				if st[i].op("::") { // a cast inside, as in timezone('utc'::text, now())
					i++
					continue
				}
				out = append(out, st[i])
				if st[i].op("(") {
					level++
				} else if st[i].op(")") {
					if level--; level == 0 {
						break
					}
				}
			}
			out = append(out, oper(")"))
			if next(1).op("::") {
				i += 2
			}
			continue
		}
		out = append(out, t)
	}
	if st[0].is("alter") {
		if err := flush(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
