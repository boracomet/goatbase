package litedb

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

// loadSchema reads the tables, policies and grants. A policy that worked in
// old and no longer does is an error, one that was already broken stays so.
func loadSchema(ctx context.Context, tx *sql.Tx, old *Schema) (*Schema, error) {
	s := &Schema{Tables: map[string]*Table{}, policies: map[string][]*Policy{}, grants: map[grantKey]bool{}, raw: map[string]string{}}
	query := func(q string, args []any, f func(scan func(...any) error) error) error {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := f(rows.Scan); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	withoutRowid := map[string]bool{}
	err := query("SELECT name, type, wr FROM pragma_table_list WHERE schema = 'main'", nil, func(scan func(...any) error) error {
		var name, typ string
		var wr bool
		if err := scan(&name, &typ, &wr); err != nil {
			return err
		}
		if strings.HasPrefix(name, "sqlite_") || strings.HasPrefix(name, "gobibase.") {
			return nil
		}
		s.Tables[name] = &Table{Name: name, View: typ == "view", Virtual: typ == "virtual" || typ == "shadow", byName: map[string]*Column{}}
		withoutRowid[name] = wr
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = query("SELECT name, coalesce(sql, '') FROM sqlite_schema", nil, func(scan func(...any) error) error {
		var n, q string
		err := scan(&n, &q)
		s.raw[n] = q
		return err
	})
	if err != nil {
		return nil, err
	}
	for name, t := range s.Tables {
		if t.Virtual {
			continue
		}
		pks := map[int]string{}
		err := query("SELECT name, type, \"notnull\", dflt_value, pk, hidden FROM pragma_table_xinfo(?)", []any{name}, func(scan func(...any) error) error {
			var c Column
			var pk, hidden int
			if err := scan(&c.Name, &c.Decl, &c.NotNull, &c.Default, &pk, &hidden); err != nil {
				return err
			}
			c.Type, c.PGType, c.MaxLen, c.known = typeOf(strings.TrimSuffix(strings.ToUpper(c.Decl), " GENERATED ALWAYS"))
			c.Generated, c.Virtual = hidden >= 2, hidden == 2
			if hidden == 1 {
				return nil
			}
			if pk > 0 {
				pks[pk] = c.Name
			}
			t.Columns = append(t.Columns, c)
			return nil
		})
		if err != nil {
			return nil, err
		}
		for i := range t.Columns {
			t.byName[t.Columns[i].Name] = &t.Columns[i]
		}
		for i := 1; i <= len(pks); i++ {
			t.PK = append(t.PK, pks[i])
		}
		if t.View {
			continue
		}
		if !withoutRowid[name] {
			for _, r := range []string{"_rowid_", "rowid", "oid"} {
				if !slices.ContainsFunc(t.Columns, func(c Column) bool { return asciiLower(c.Name) == r }) {
					t.rowid = r
					break
				}
			}
			if len(t.PK) == 1 && asciiLower(t.byName[t.PK[0]].Decl) == "integer" {
				t.idAlias = t.PK[0]
			}
		}
		if err := loadKeys(t, s.raw[name], query); err != nil {
			return nil, err
		}
	}
	if err := s.checkTypes(old); err != nil {
		return nil, err
	}
	return s, s.loadPolicies(query, old)
}

// constraintNames reads the declared names of foreign keys, which SQLite does
// not list, by their columns.
func constraintNames(create string) map[string]string {
	toks, err := tokenize(create)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	depth, col := 0, ""
	for i, t := range toks {
		if i > 0 && depth == 1 && (toks[i-1].op("(") || toks[i-1].op(",")) {
			col = t.s
		}
		if t.op("(") {
			depth++
		} else if t.op(")") {
			depth--
		}
		if !t.is("constraint") || i+2 >= len(toks) || !toks[i+1].name() {
			continue
		}
		switch n := toks[i+2]; {
		case n.is("references"):
			out[asciiLower(col)] = toks[i+1].s
		case n.is("foreign"):
			var cols []string
			for _, c := range toks[min(i+5, len(toks)):] {
				if c.op(")") {
					break
				}
				if c.name() {
					cols = append(cols, asciiLower(c.s))
				}
			}
			out[strings.Join(cols, ",")] = toks[i+1].s
		}
	}
	return out
}

func loadKeys(t *Table, create string, query func(string, []any, func(func(...any) error) error) error) error {
	var indexes []string
	err := query(`SELECT name FROM pragma_index_list(?) WHERE "unique" = 1 AND partial = 0`, []any{t.Name}, func(scan func(...any) error) error {
		var n string
		err := scan(&n)
		indexes = append(indexes, n)
		return err
	})
	if err != nil {
		return err
	}
	if len(t.PK) > 0 {
		t.Uniques = append(t.Uniques, t.PK)
	}
	for _, i := range indexes {
		var cols []string
		err := query("SELECT coalesce(name, '') FROM pragma_index_info(?) ORDER BY seqno", []any{i}, func(scan func(...any) error) error {
			var n string
			err := scan(&n)
			cols = append(cols, n)
			return err
		})
		if err != nil {
			return err
		}
		if !slices.Contains(cols, "") {
			t.Uniques = append(t.Uniques, cols)
		}
	}
	fks := map[int]*ForeignKey{}
	var ids []int
	err = query(`SELECT id, "table", "from", coalesce("to", ''), on_delete FROM pragma_foreign_key_list(?) ORDER BY id, seq`, []any{t.Name}, func(scan func(...any) error) error {
		var id int
		var tb, from, to, del string
		if err := scan(&id, &tb, &from, &to, &del); err != nil {
			return err
		}
		if fks[id] == nil {
			fks[id] = &ForeignKey{Table: tb, OnDelete: del}
			ids = append(ids, id)
		}
		fks[id].Cols = append(fks[id].Cols, [2]string{from, to})
		return nil
	})
	if err != nil {
		return err
	}
	names := constraintNames(create)
	slices.Reverse(ids) // SQLite lists the last one first
	for _, id := range ids {
		f := fks[id]
		var cols []string
		for _, c := range f.Cols {
			cols = append(cols, c[0])
		}
		if f.Name = names[asciiLower(strings.Join(cols, ","))]; f.Name == "" { // PostgreSQL's automatic name
			f.Name = strings.Join(append([]string{t.short()}, cols...), "_") + "_fkey"
		}
		t.FKs = append(t.FKs, *f)
	}
	return nil
}

// find looks a name up like SQLite, which ignores the case of ASCII letters.
func (s *Schema) find(name string) *Table {
	if t := s.Tables[name]; t != nil {
		return t
	}
	for n, t := range s.Tables {
		if strings.EqualFold(n, name) {
			return t
		}
	}
	return nil
}

// References fills in the referenced columns that a foreign key leaves out.
func (s *Schema) References(f ForeignKey) (*Table, [][2]string) {
	t := s.find(f.Table)
	if t == nil {
		return nil, nil
	}
	out := slices.Clone(f.Cols)
	for i := range out {
		if out[i][1] == "" && i < len(t.PK) {
			out[i][1] = t.PK[i]
		}
		if t.byName[out[i][1]] == nil {
			for _, c := range t.Columns {
				if strings.EqualFold(c.Name, out[i][1]) {
					out[i][1] = c.Name
				}
			}
		}
		if t.byName[out[i][1]] == nil {
			return nil, nil
		}
	}
	return t, out
}

// checkTypes refuses new columns whose type SQLite would store in a form that
// compares differently from PostgreSQL.
func (s *Schema) checkTypes(old *Schema) error {
	for name, t := range s.Tables {
		if t.View || t.Virtual || internal(name) || old != nil && old.raw[name] == s.raw[name] {
			continue
		}
		for i := range t.Columns {
			c := &t.Columns[i]
			if !c.known {
				e := pgErr("42704", `type "`+asciiLower(c.Decl)+`" does not exist`)
				e.Detail = `Column "` + c.Name + `" of table "` + name + `".`
				e.Hint = "SQLite mode knows text, uuid, integer, bigint, real, numeric, boolean, json, jsonb, timestamptz, timestamp, date, time and bytea. Use text with a check constraint for enums."
				return e
			}
			if d := c.Default; d != nil && len(*d) > 1 && (*d)[0] == '\'' {
				lit := strings.ReplaceAll((*d)[1:len(*d)-1], "''", "'")
				v, err := c.FromText(lit)
				if err != nil {
					return err
				}
				if str, ok := v.(string); !ok && c.Type != Int && c.Type != Num || ok && str != lit {
					e := pgErr("42804", `the default of column "`+c.Name+`" is not in its stored form`)
					e.Hint = "Write true instead of 'true', a UUID in lower case and a time as 2024-01-31T12:00:00+00:00."
					return e
				}
			}
		}
	}
	return nil
}

func (s *Schema) loadPolicies(query func(string, []any, func(func(...any) error) error) error, old *Schema) error {
	err := query(`SELECT name, rls FROM "gobibase.tables"`, nil, func(scan func(...any) error) error {
		var n string
		var rls bool
		if err := scan(&n, &rls); err != nil {
			return err
		}
		if t := s.Tables[n]; t != nil {
			t.RLS = rls && !t.View
		}
		return nil
	})
	if err != nil {
		return err
	}
	err = query(`SELECT "table", role, privilege, granted FROM "gobibase.grants"`, nil, func(scan func(...any) error) error {
		var k grantKey
		var on bool
		if err := scan(&k.table, &k.role, &k.priv, &on); err != nil {
			return err
		}
		s.grants[k] = on
		return nil
	})
	if err != nil {
		return err
	}
	return query(`SELECT "table", name, permissive, command, roles, coalesce("using", ''), coalesce("check", '') FROM "gobibase.policies" ORDER BY "table", name`, nil,
		func(scan func(...any) error) error {
			p := &Policy{}
			var roles string
			if err := scan(&p.Table, &p.Name, &p.Permissive, &p.Command, &roles, &p.Using, &p.Check); err != nil {
				return err
			}
			p.Roles = strings.Split(roles, ",")
			if err := s.compile(p); err != nil {
				if old != nil {
					was := old.policy(p)
					switch {
					case was == nil || was.Using != p.Using || was.Check != p.Check:
						return err
					case !was.broken:
						e := pgErr("2BP01", `policy "`+p.Name+`" on table "`+p.Table+`" depends on this`)
						e.Detail, e.Hint = err.Error(), "Drop or replace the policy first."
						return e
					}
				}
				p.broken = true
			}
			s.policies[p.Table] = append(s.policies[p.Table], p)
			return nil
		})
}

func (s *Schema) policy(p *Policy) *Policy {
	for _, o := range s.policies[p.Table] {
		if o.Name == p.Name {
			return o
		}
	}
	return nil
}

func (s *Schema) compile(p *Policy) (err error) {
	t := s.Tables[p.Table]
	if t == nil {
		return pgErr("42P01", `relation "`+p.Table+`" does not exist`)
	}
	if p.Using != "" {
		if p.using, err = s.parsePolicyExpr(t, p.Using); err != nil {
			return err
		}
	}
	if p.Check != "" {
		p.check, err = s.parsePolicyExpr(t, p.Check)
	}
	return err
}

// Policies lists the policies of all tables by table and name.
func (s *Schema) Policies() (out []Policy) {
	for _, ps := range s.policies {
		for _, p := range ps {
			out = append(out, *p)
		}
	}
	slices.SortFunc(out, func(a, b Policy) int {
		if c := strings.Compare(a.Table, b.Table); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return
}

// Broken tells that a stored policy cannot be translated and denies access.
func (p Policy) Broken() bool { return p.broken }

// Grants lists what was granted (true) or revoked (false) explicitly on a
// table, by role and privilege.
func (s *Schema) Grants(table string) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for k, v := range s.grants {
		if k.table == table {
			if out[k.role] == nil {
				out[k.role] = map[string]bool{}
			}
			out[k.role][k.priv] = v
		}
	}
	return out
}
