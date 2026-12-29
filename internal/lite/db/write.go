package litedb

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Row is a new row or a set of changes: values in stored form by column.
type Row struct {
	Cols []*Column
	Vals []any
}

func (r *Row) get(col string) (any, bool) {
	for i, c := range r.Cols {
		if c.Name == col {
			return r.Vals[i], true
		}
	}
	return nil, false
}

func (r *Row) set(c *Column, v any) {
	for i := range r.Cols {
		if r.Cols[i] == c {
			r.Vals[i] = v
			return
		}
	}
	r.Cols, r.Vals = append(r.Cols, c), append(r.Vals, v)
}

func errCheck(t *Table) error {
	return pgErr("42501", `new row violates row-level security policy for table "`+t.short()+`"`)
}

// Conflict says what an insert does when a unique key exists already.
type Conflict struct {
	Cols   []string // the arbiter columns
	Update bool     // merge, otherwise skip the row
}

func (tx *Tx) writable(t *Table) error {
	if t.View {
		return pgErr("55000", `cannot change view "`+t.Name+`"`)
	}
	if t.rowid == "" || t.Virtual {
		return notSupported("writing to a table without rowid")
	}
	return nil
}

func generated(t *Table, r *Row) error {
	for _, c := range r.Cols {
		if c.Generated {
			e := pgErr("428C9", `cannot insert a non-DEFAULT value into column "`+c.Name+`"`)
			e.Detail = `Column "` + c.Name + `" is a generated column.`
			return e
		}
	}
	return nil
}

// Insert adds rows and returns their keys in order. needSelect says that the
// caller wants to read them back, which takes the select policies too.
// updated counts the rows an upsert changed instead.
func (tx *Tx) Insert(c *Caller, t *Table, rows []Row, needSelect bool, on *Conflict) (ids []int64, updated int, err error) {
	if err = tx.writable(t); err != nil {
		return
	}
	cmds := []string{"INSERT"}
	if on != nil {
		if needSelect = true; on.Update {
			cmds = append(cmds, "UPDATE")
		}
		if !slices.ContainsFunc(t.Uniques, func(u []string) bool { return sameSet(u, on.Cols) }) {
			for _, n := range on.Cols {
				if t.Column(n) == nil {
					return nil, 0, pgErr("42703", `column "`+n+`" does not exist`)
				}
			}
			return nil, 0, pgErr("42P10", "there is no unique or exclusion constraint matching the ON CONFLICT specification")
		}
	}
	if needSelect {
		cmds = append(cmds, "SELECT")
	}
	for _, cmd := range cmds {
		if err = tx.S.Allowed(c, t, cmd); err != nil {
			return
		}
	}
	seen := map[int64]bool{}
	for i := range rows {
		r := rows[i]
		r.Cols, r.Vals = slices.Clone(r.Cols), slices.Clone(r.Vals)
		if err = generated(t, &r); err != nil {
			return
		}
		if err = tx.defaults(c, t, &r, on); err != nil {
			return
		}
		if on != nil {
			id, found, err := tx.conflicting(t, &r, on.Cols)
			if err != nil {
				return nil, 0, err
			}
			if found {
				// PostgreSQL checks the row that was proposed for insertion, too.
				// Without that the answer would reveal hidden rows.
				if ok, err := tx.candidate(c, t, &r, 0, checks("INSERT", true)); err != nil || !ok {
					return nil, 0, errors.Join(err, orNil(!ok && err == nil, errCheck(t)))
				}
				if !on.Update {
					continue
				}
				if seen[id] {
					e := pgErr("21000", "ON CONFLICT DO UPDATE command cannot affect row a second time")
					e.Hint = "Ensure that no rows proposed for insertion within the same command have duplicate constrained values."
					return nil, 0, e
				}
				if id, err = tx.merge(c, t, &rows[i], id); err != nil {
					return nil, 0, err
				}
				seen[id] = true
				ids = append(ids, id)
				updated++
				continue
			}
		}
		id, ok, err := tx.insertRow(c, t, &r, needSelect)
		if err != nil {
			return nil, 0, err
		}
		if ok {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return
}

func orNil(on bool, err error) error {
	if on {
		return err
	}
	return nil
}

func sameSet(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(s string) bool { return !slices.Contains(b, s) })
}

// defaults fills in what has to be known before the row is written: values
// that depend on the caller and the arbiter columns of an upsert.
func (tx *Tx) defaults(c *Caller, t *Table, r *Row, on *Conflict) error {
	for i := range t.Columns {
		col := &t.Columns[i]
		if _, set := r.get(col.Name); set || col.Default == nil {
			continue
		}
		if strings.HasPrefix(*col.Default, `"auth.`) || on != nil && slices.Contains(on.Cols, col.Name) {
			v, err := tx.DefaultValue(c, col)
			if err != nil {
				return err
			}
			r.set(col, v)
		}
	}
	return nil
}

// DefaultValue evaluates the default of a column for the caller.
func (tx *Tx) DefaultValue(c *Caller, col *Column) (any, error) {
	switch strings.ReplaceAll(*col.Default, " ", "") {
	case `"auth.uid"()`:
		return c.uid(), nil
	case `"auth.role"()`:
		return c.Role, nil
	case `"auth.email"()`:
		v, _ := c.Claims["email"].(string)
		return v, nil
	}
	var v any
	if _, err := tx.Row((&SQL{}).W("SELECT ", *col.Default), &v); err != nil {
		return nil, err
	}
	return col.canonical(v)
}

func (tx *Tx) conflicting(t *Table, r *Row, cols []string) (id int64, found bool, err error) {
	q := (&SQL{}).W("SELECT ", t.rowid, " FROM main.", Quote(t.Name), " WHERE ")
	for i, n := range cols {
		v, _ := r.get(n)
		if v == nil { // NULLs never conflict
			return 0, false, nil
		}
		if i > 0 {
			q.W(" AND ")
		}
		q.W(Quote(n), " = ").Arg(v)
	}
	found, err = tx.Row(q, &id)
	return
}

func (tx *Tx) insertRow(c *Caller, t *Table, r *Row, needSelect bool) (id int64, ok bool, err error) {
	for _, n := range t.PK {
		if v, set := r.get(n); v == nil && n != t.idAlias && (set || t.Column(n).Default == nil) {
			err = &constraintError{"NOT NULL", t.Name + "." + n, nil}
		}
	}
	if err == nil {
		q := (&SQL{}).W("INSERT INTO main.", Quote(t.Name))
		if len(r.Cols) == 0 {
			q.W(" DEFAULT VALUES")
		} else {
			for i, col := range r.Cols {
				q.W([]string{" (", ", "}[min(i, 1)], Quote(col.Name))
			}
			for i, v := range r.Vals {
				q.W([]string{") VALUES (", ", "}[min(i, 1)]).Arg(v)
			}
			q.W(")")
		}
		q.W(" RETURNING ", t.rowid)
		ok, err = tx.Row(q, &id)
	}
	cks := checks("INSERT", needSelect)
	if err != nil {
		// The policies come first: a caller must not learn from a unique key
		// or a foreign key what it may not write anyway.
		return 0, false, tx.violation(c, t, r, 0, cks, err)
	}
	if !ok { // a trigger ignored the row
		return 0, false, nil
	}
	return id, true, tx.verify(c, t, []int64{id}, cks)
}

type check struct {
	cmd string
	new bool // the WITH CHECK side
}

// checks lists the policies a new row must meet for a command.
func checks(cmd string, needSelect bool) []check {
	out := []check{{cmd, true}}
	if needSelect {
		out = append(out, check{"SELECT", false})
	}
	return out
}

func (tx *Tx) conditions(q *SQL, c *Caller, t *Table, alias string, cks []check) error {
	for i, k := range cks {
		if i > 0 {
			q.W(" AND ")
		}
		var err error
		if k.new {
			err = tx.S.Check(q, c, t, alias, k.cmd)
		} else {
			err = tx.S.Using(q, c, t, alias, k.cmd)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// verify checks rows as they are after the write.
func (tx *Tx) verify(c *Caller, t *Table, ids []int64, cks []check) error {
	if c.admin() || !t.RLS || len(ids) == 0 {
		return nil
	}
	q := &SQL{}
	a := q.Alias()
	q.W("SELECT count(*) FROM main.", Quote(t.Name), " AS ", a, " WHERE ", a, ".", t.rowid, " IN (SELECT value FROM json_each(").Arg(jsonIDs(ids)).W(")) AND ")
	if err := tx.conditions(q, c, t, a, cks); err != nil {
		return err
	}
	var n int
	if _, err := tx.Row(q, &n); err != nil {
		return err
	}
	if n != len(ids) {
		return errCheck(t)
	}
	return nil
}

// candidate checks a row that was not written. With id it is the stored row
// with the changes applied.
func (tx *Tx) candidate(c *Caller, t *Table, r *Row, id int64, cks []check) (bool, error) {
	if c.admin() || !t.RLS {
		return true, nil
	}
	q := &SQL{}
	a, in := q.Alias(), q.Alias()
	q.W("SELECT 1 FROM (SELECT ")
	for i := range t.Columns {
		col := &t.Columns[i]
		if i > 0 {
			q.W(", ")
		}
		switch v, set := r.get(col.Name); {
		case set:
			q.Arg(v)
		case id != 0:
			q.W(in, ".", Quote(col.Name))
		case col.Default != nil && !col.Generated:
			q.W("(", *col.Default, ")")
		default:
			q.W("NULL")
		}
		q.W(" AS ", Quote(col.Name))
	}
	if id != 0 {
		q.W(" FROM main.", Quote(t.Name), " AS ", in, " WHERE ", in, ".", t.rowid, " = ").Arg(id)
	}
	q.W(") AS ", a, " WHERE ")
	if err := tx.conditions(q, c, t, a, cks); err != nil {
		return false, err
	}
	var one int
	return tx.Row(q, &one)
}

func (tx *Tx) merge(c *Caller, t *Table, r *Row, id int64) (int64, error) {
	if !c.admin() && t.RLS {
		q := &SQL{}
		a := q.Alias()
		q.W("SELECT 1 FROM main.", Quote(t.Name), " AS ", a, " WHERE ", a, ".", t.rowid, " = ").Arg(id).W(" AND ")
		if err := tx.conditions(q, c, t, a, []check{{"UPDATE", false}, {"SELECT", false}}); err != nil {
			return 0, err
		}
		var one int
		ok, err := tx.Row(q, &one)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, pgErr("42501", `new row violates row-level security policy (USING expression) for table "`+t.short()+`"`)
		}
	}
	ids, err := tx.updateRows(c, t, r, []int64{id}, checks("UPDATE", true))
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return id, nil
	}
	return ids[0], nil
}

// Update changes the rows with the given keys, which the caller must have
// selected through Source with the UPDATE policies.
func (tx *Tx) Update(c *Caller, t *Table, r *Row, ids []int64, needSelect bool) ([]int64, error) {
	if err := tx.writable(t); err != nil {
		return nil, err
	}
	if err := generated(t, r); err != nil {
		return nil, err
	}
	if err := tx.S.Allowed(c, t, "UPDATE"); err != nil {
		return nil, err
	}
	return tx.updateRows(c, t, r, ids, checks("UPDATE", needSelect))
}

func (tx *Tx) updateRows(c *Caller, t *Table, r *Row, ids []int64, cks []check) ([]int64, error) {
	if len(ids) == 0 || len(r.Cols) == 0 {
		return ids, nil
	}
	var err error
	for _, n := range t.PK {
		if v, set := r.get(n); set && v == nil {
			err = &constraintError{"NOT NULL", t.Name + "." + n, nil}
		}
	}
	var out []int64
	if err == nil {
		q := (&SQL{}).W("UPDATE main.", Quote(t.Name), " SET ")
		for i, col := range r.Cols {
			if i > 0 {
				q.W(", ")
			}
			q.W(Quote(col.Name), " = ").Arg(r.Vals[i])
		}
		q.W(" WHERE ", t.rowid, " IN (SELECT value FROM json_each(").Arg(jsonIDs(ids)).W(")) RETURNING ", t.rowid)
		err = tx.Rows(q, func(scan func(...any) error) error {
			var id int64
			err := scan(&id)
			out = append(out, id)
			return err
		})
	}
	if err != nil {
		for _, id := range ids {
			if e := tx.violation(c, t, r, id, cks, err); isDenied(e) || id == ids[len(ids)-1] {
				return nil, e
			}
		}
	}
	return out, tx.verify(c, t, out, cks)
}

func isDenied(err error) bool {
	pg, ok := err.(*pgconn.PgError)
	return ok && pg.Code == "42501"
}

func jsonIDs(ids []int64) string {
	b, _ := json.Marshal(ids)
	return string(b)
}

// Delete removes the rows with the given keys, selected through Source with
// the DELETE policies.
func (tx *Tx) Delete(c *Caller, t *Table, ids []int64) error {
	if err := tx.writable(t); err != nil {
		return err
	}
	if err := tx.S.Allowed(c, t, "DELETE"); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	q := (&SQL{}).W("DELETE FROM main.", Quote(t.Name), " WHERE ", t.rowid, " IN (SELECT value FROM json_each(").Arg(jsonIDs(ids)).W("))")
	err := tx.Exec(q)
	var ce *constraintError
	if errors.As(err, &ce) && ce.kind == "FOREIGN KEY" {
		return tx.referenced(c, t, ids)
	}
	return tx.violation(Admin, t, &Row{}, 0, nil, err)
}

// violation words a constraint error like PostgreSQL, after the policies.
func (tx *Tx) violation(c *Caller, t *Table, r *Row, id int64, cks []check, err error) error {
	var ce *constraintError
	if err == nil || !errors.As(err, &ce) {
		return err
	}
	if len(cks) > 0 {
		ok, e := tx.candidate(c, t, r, id, cks)
		if e != nil {
			return e
		}
		if !ok {
			return errCheck(t)
		}
	}
	open := c.admin() || !t.RLS // PostgreSQL hides the values otherwise
	cols := strings.Split(ce.what, ", ")
	for i := range cols {
		cols[i] = strings.TrimPrefix(cols[i], t.Name+".")
	}
	pg := &pgconn.PgError{Severity: "ERROR"}
	switch ce.kind {
	case "UNIQUE":
		name := t.short() + "_" + strings.Join(cols, "_") + "_key"
		if sameSet(cols, t.PK) {
			name = t.short() + "_pkey"
		}
		pg.Code, pg.Message, pg.ConstraintName = "23505", `duplicate key value violates unique constraint "`+name+`"`, name
		if vals, ok := r.show(cols); ok && open {
			pg.Detail = "Key (" + strings.Join(cols, ", ") + ")=(" + vals + ") already exists."
		}
	case "NOT NULL":
		pg.Code, pg.Message = "23502", `null value in column "`+cols[0]+`" of relation "`+t.short()+`" violates not-null constraint`
	case "CHECK":
		pg.Code, pg.Message = "23514", `new row for relation "`+t.short()+`" violates check constraint "`+ce.what+`"`
	case "FOREIGN KEY":
		pg.Code, pg.Message = "23503", `insert or update on table "`+t.short()+`" violates a foreign key constraint`
		for _, f := range t.FKs {
			ref, pairs := tx.S.References(f)
			if ref == nil {
				continue
			}
			q := (&SQL{}).W("SELECT 1 FROM main.", Quote(ref.Name), " WHERE 1")
			var from, to []string
			known := true
			for _, p := range pairs {
				v, _ := r.get(p[0])
				known = known && v != nil
				q.W(" AND ", Quote(p[1]), " = ").Arg(v)
				from, to = append(from, p[0]), append(to, p[1])
			}
			var one int
			if !known {
				continue
			}
			if found, err := tx.Row(q, &one); err != nil || found {
				continue
			}
			pg.Message = `insert or update on table "` + t.short() + `" violates foreign key constraint "` + f.Name + `"`
			pg.Detail = `Key is not present in table "` + ref.short() + `".`
			if vals, ok := r.show(from); ok && open {
				pg.Detail = "Key (" + strings.Join(from, ", ") + ")=(" + vals + `) is not present in table "` + ref.short() + `".`
			}
			break
		}
	}
	return pg
}

func (r *Row) show(cols []string) (string, bool) {
	var out []string
	for _, c := range cols {
		v, ok := r.get(c)
		s, isText := text(v)
		if !ok || !isText {
			return "", false
		}
		out = append(out, s)
	}
	return strings.Join(out, ", "), true
}

// referenced names the table that still points to one of the rows.
func (tx *Tx) referenced(c *Caller, t *Table, ids []int64) error {
	e := pgErr("23503", `update or delete on table "`+t.short()+`" violates a foreign key constraint`)
	for _, name := range slices.Sorted(maps.Keys(tx.S.Tables)) {
		o := tx.S.Tables[name]
		for _, f := range o.FKs {
			ref, pairs := tx.S.References(f)
			if ref != t || f.OnDelete == "CASCADE" || f.OnDelete == "SET NULL" {
				continue
			}
			q := (&SQL{}).W("SELECT ")
			var to []string
			for i, p := range pairs {
				if i > 0 {
					q.W(" || ', ' || ")
				}
				q.W("p.", Quote(p[1]))
				to = append(to, p[1])
			}
			q.W(" FROM main.", Quote(o.Name), " AS c JOIN main.", Quote(t.Name), " AS p ON 1")
			for _, p := range pairs {
				q.W(" AND c.", Quote(p[0]), " = p.", Quote(p[1]))
			}
			q.W(" WHERE p.", t.rowid, " IN (SELECT value FROM json_each(").Arg(jsonIDs(ids)).W(")) LIMIT 1")
			var vals string
			if found, err := tx.Row(q, &vals); err == nil && found {
				e := &pgconn.PgError{Severity: "ERROR", Code: "23503", Message: `update or delete on table "` + t.short() + `" violates foreign key constraint "` + f.Name + `" on table "` + o.short() + `"`,
					Detail: `Key is still referenced from table "` + o.short() + `".`}
				if c.admin() || !t.RLS && !o.RLS {
					e.Detail = "Key (" + strings.Join(to, ", ") + ")=(" + vals + `) is still referenced from table "` + o.short() + `".`
				}
				return e
			}
		}
	}
	return e
}

// Visible tells whether the caller may see a record that is not (or no
// longer) stored, by its select policies.
func (tx *Tx) Visible(c *Caller, t *Table, record []any) (bool, error) {
	if err := tx.S.Allowed(c, t, "SELECT"); err != nil {
		return false, err
	}
	r := Row{}
	for i := range t.Columns {
		r.Cols, r.Vals = append(r.Cols, &t.Columns[i]), append(r.Vals, record[i])
	}
	return tx.candidate(c, t, &r, 0, []check{{"SELECT", false}})
}

// Permit tells whether a new row for the table would pass the policies of a
// command, without writing it.
func (tx *Tx) Permit(c *Caller, t *Table, vals map[string]any, cmd string, needSelect bool) error {
	if err := tx.S.Allowed(c, t, cmd); err != nil {
		return err
	}
	r := Row{}
	for i := range t.Columns {
		if v, ok := vals[t.Columns[i].Name]; ok {
			r.Cols, r.Vals = append(r.Cols, &t.Columns[i]), append(r.Vals, v)
		}
	}
	ok, err := tx.candidate(c, t, &r, 0, checks(cmd, needSelect))
	if err == nil && !ok {
		err = errCheck(t)
	}
	return err
}
