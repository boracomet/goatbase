package studio

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"

	"goatbase/internal/config"
	"goatbase/internal/lite"
	litedb "goatbase/internal/lite/db"
)

// The dashboard in SQLite mode: the same screens, with the lists that
// PostgreSQL reads from its catalogs taken from the SQLite server.

// NewLite is New for the SQLite server.
func NewLite(cfg *config.Config, db *lite.Server, svc Services) *Studio {
	return (&Studio{cfg: cfg, lite: db, svc: svc}).build()
}

var liteSchemas = []string{"auth", "public", "realtime", "storage"}

// liteID stands in for an oid: SQLite only knows names.
func liteID(parts ...string) int64 {
	h := fnv.New32a()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return max(int64(h.Sum32()), 1)
}

func (s *Studio) liteSchema() *litedb.Schema { return s.lite.Schema() }

// liteName splits the name of a table into schema and name.
func liteName(name string) (string, string) {
	if a, b, ok := strings.Cut(name, "."); ok {
		return a, b
	}
	return "public", name
}

func liteRef(name string) string { return ident(liteName(name)) }

func (s *Studio) liteTablesIn(schema string) (out []*litedb.Table) {
	all := s.liteSchema().Tables
	for _, n := range slices.Sorted(maps.Keys(all)) {
		if x, _ := liteName(n); x == schema {
			out = append(out, all[n])
		}
	}
	return
}

func (s *Studio) liteFind(id uint32) (*litedb.Table, error) {
	for n, t := range s.liteSchema().Tables {
		if x, _ := liteName(n); slices.Contains(liteSchemas, x) && liteID(n) == int64(id) {
			return t, nil
		}
	}
	return nil, errNotFound
}

func liteKind(t *litedb.Table) (string, string) {
	if t.View {
		return "v", "view"
	}
	return "r", "table"
}

func liteEditable(t *litedb.Table) bool {
	x, _ := liteName(t.Name)
	return x == "public" && !t.View && !t.Virtual
}

func (s *Studio) liteRelation(id uint32) (row, error) {
	t, err := s.liteFind(id)
	if err != nil {
		return nil, err
	}
	schema, name := liteName(t.Name)
	kind, _ := liteKind(t)
	return row{"oid": int64(id), "schema": schema, "name": name, "kind": kind, "rls": t.RLS, "comment": nil}, nil
}

// litePublic tells whether the public key reaches a table with one of the
// commands, apart from its policies.
func (s *Studio) litePublic(t *litedb.Table, cmds ...string) bool {
	if !t.Exposed() || !s.exposed("public") {
		return false
	}
	for _, role := range []string{"anon", "authenticated"} {
		for _, cmd := range cmds {
			if s.liteSchema().Allowed(&litedb.Caller{Role: role}, t, cmd) == nil {
				return true
			}
		}
	}
	return false
}

func (s *Studio) liteTableList(schema string) (out []row) {
	for _, t := range s.liteTablesIn(schema) {
		kind, kindname := liteKind(t)
		open := ""
		if !t.RLS && s.litePublic(t, "SELECT", "INSERT", "UPDATE", "DELETE") {
			if open = "This table can be accessed by anyone via the Data API as RLS is disabled"; t.View {
				open = "This view can be accessed via the Data API and bypasses RLS"
			}
		}
		_, name := liteName(t.Name)
		out = append(out, row{"oid": liteID(t.Name), "name": name, "kind": kind, "kindname": kindname, "open": open, "comment": nil, "columns": len(t.Columns), "realtime": !t.View && t.Exposed()})
	}
	return
}

func (s *Studio) liteTables(c *gin.Context, p *Page) (row, error) {
	list := s.liteTableList(p.Schema)
	err := s.lite.Read(c, func(tx *litedb.Tx) error {
		for i, t := range s.liteTablesIn(p.Schema) {
			if t.View {
				continue
			}
			var n, bytes int64
			if _, err := tx.Row(new(litedb.SQL).W("SELECT count(*) FROM ", litedb.Quote(t.Name)), &n); err != nil {
				return err
			}
			if _, err := tx.Row(new(litedb.SQL).W("SELECT coalesce(sum(pgsize), 0) FROM dbstat WHERE aggregate = 1 AND name IN (SELECT name FROM sqlite_schema WHERE tbl_name = ").Arg(t.Name).W(")"), &bytes); err != nil {
				return err
			}
			list[i]["rows"], list[i]["size"] = n, size(bytes)
		}
		return nil
	})
	return row{"rows": list}, err
}

// ---- columns

var liteTypes = []string{"int2", "int4", "int8", "float4", "float8", "numeric", "json", "jsonb", "text", "varchar", "uuid", "date", "time", "timestamp", "timestamptz", "bool", "bytea"}

var liteFormats = map[string]string{"smallint": "int2", "integer": "int4", "bigint": "int8", "real": "float4", "double precision": "float8", "boolean": "bool",
	"character varying": "varchar", "character": "bpchar", "timestamp with time zone": "timestamptz", "timestamp without time zone": "timestamp", "time without time zone": "time"}

func (s *Studio) liteEditorColumns(t *litedb.Table) (out []editorColumn) {
	for i := range t.Columns {
		c := &t.Columns[i]
		k := editorColumn{Num: i + 1, Name: c.Name, Type: strings.ToLower(c.Decl), Format: cmp.Or(liteFormats[c.PGType], c.PGType), PK: slices.Contains(t.PK, c.Name), lite: c}
		k.Type, k.Nullable = cmp.Or(k.Type, "text"), !c.NotNull && !k.PK
		if c.Default != nil {
			k.Default = *c.Default
		}
		if c.Generated {
			k.Generated = "s"
		}
		if k.PK && len(t.PK) == 1 && strings.EqualFold(c.Decl, "integer") {
			k.Identity = "d" // the row's key, which SQLite fills in
		}
		k.Unique = slices.ContainsFunc(t.Uniques, func(u []string) bool { return len(u) == 1 && u[0] == c.Name }) && !(k.PK && len(t.PK) == 1)
		for _, f := range t.FKs {
			if to, cols := s.liteSchema().References(f); to != nil && len(cols) == 1 && strings.EqualFold(cols[0][0], c.Name) {
				schema, name := liteName(to.Name)
				k.RefOid, k.RefTable, k.RefColumn = liteID(to.Name), schema+"."+name, cols[0][1]
			}
		}
		out = append(out, k)
	}
	return
}

func (s *Studio) liteColumns(t row) (row, error) {
	x, err := s.liteFind(uint32(t["oid"].(int64)))
	if err != nil {
		return nil, err
	}
	var out []row
	for _, k := range s.liteEditorColumns(x) {
		out = append(out, row{"num": k.Num, "name": k.Name, "comment": nil, "type": k.Type, "format": k.Format, "nullable": k.Nullable})
	}
	return row{"title": t["name"], "desc": nil, "table": t, "rows": out, "editable": liteEditable(x)}, nil
}

// ---- table editor

func (s *Studio) liteTable(c *gin.Context, id uint32) (*editorTable, error) {
	x, err := s.liteFind(id)
	if err != nil {
		return nil, err
	}
	t := &editorTable{Oid: int64(id), RLS: x.RLS, Editable: liteEditable(x), Columns: s.liteEditorColumns(x), URL: c.Request.URL.Query()}
	t.Schema, t.Name = liteName(x.Name)
	t.Kind, _ = liteKind(x)
	t.widths()
	return t, nil
}

// liteText writes a column as text.
func liteText(k *editorColumn) string {
	q := ident(k.Name)
	switch k.lite.Type {
	case litedb.Bool:
		return "CASE " + q + " WHEN 1 THEN 'true' WHEN 0 THEN 'false' ELSE CAST(" + q + " AS TEXT) END"
	case litedb.Blob:
		return `'\x' || lower(hex(` + q + "))"
	case litedb.Num:
		return fmt.Sprintf("goat_to(%s, %d, %d)", q, litedb.Num, litedb.Text)
	}
	return "CAST(" + q + " AS TEXT)"
}

func (t *editorTable) liteSelect(b *litedb.SQL, long bool) {
	b.W("SELECT ")
	for i := range t.Columns {
		if i > 0 {
			b.W(", ")
		}
		if x := liteText(&t.Columns[i]); long {
			b.W(x)
		} else {
			b.W("substr(", x, ", 1, ", strconv.Itoa(maxCell+1), ")")
		}
	}
}

func (t *editorTable) liteScan(tx *litedb.Tx, b *litedb.SQL, f func([]*string) error) error {
	return tx.Rows(b, func(scan func(...any) error) error {
		v, d := make([]*string, len(t.Columns)), make([]any, len(t.Columns))
		for i := range v {
			d[i] = &v[i]
		}
		if err := scan(d...); err != nil {
			return err
		}
		return f(v)
	})
}

func (t *editorTable) liteFull() string {
	if t.Schema == "public" {
		return t.Name
	}
	return t.Schema + "." + t.Name
}

func (s *Studio) liteRows(c *gin.Context, t *editorTable) error {
	for _, p := range s.liteSchema().Policies() {
		if p.Table == t.liteFull() {
			t.Policies++
		}
	}
	if t.View == "definition" {
		var err error
		t.Definition, err = s.liteDefinition(c, t.liteFull())
		return err
	}
	where, err := t.where()
	if err != nil {
		return err
	}
	order, err := t.order(c.Query("sort"))
	if err != nil {
		return err
	}
	who := litedb.Admin
	switch t.Role {
	case "postgres", "service_role":
	case "anon", "authenticated":
		who = &litedb.Caller{Role: t.Role, Claims: map[string]any{"role": t.Role}}
		if t.Role == "authenticated" && t.Sub != "" {
			who.Claims["sub"], who.Claims["aud"] = t.Sub, t.Role
		}
	default:
		return fmt.Errorf("%q is not a valid value", t.Role)
	}
	return s.lite.Read(c, func(tx *litedb.Tx) error {
		x := tx.S.Tables[t.liteFull()]
		if x == nil {
			return errNotFound
		}
		n := new(litedb.SQL).W("SELECT count(*) FROM ")
		if err := tx.S.Source(n, who, x, "t", "SELECT"); err != nil {
			return err
		}
		if _, err := tx.Row(n.W(where), &t.Total); err != nil {
			return err
		}
		t.Pages = max(int((t.Total+int64(t.Limit)-1)/int64(t.Limit)), 1)
		b := new(litedb.SQL)
		t.liteSelect(b, false)
		if err := tx.S.Source(b.W(" FROM "), who, x, "t", "SELECT"); err != nil {
			return err
		}
		b.W(where, order, fmt.Sprintf(" LIMIT %d OFFSET %d", t.Limit, (t.Page-1)*t.Limit))
		return t.liteScan(tx, b, func(v []*string) error { t.add(v); return nil })
	})
}

// liteRow reads one row in full.
func (s *Studio) liteRow(c *gin.Context, t *editorTable, where string) (out []*string, err error) {
	err = s.lite.Read(c, func(tx *litedb.Tx) error {
		b := new(litedb.SQL)
		t.liteSelect(b, true)
		b.W(" FROM ", litedb.Quote(t.liteFull()), " WHERE ", where)
		return t.liteScan(tx, b, func(v []*string) error { out = v; return nil })
	})
	if err == nil && out == nil {
		err = errNotFound
	}
	return
}

// liteValue checks a value like PostgreSQL does and writes it as a literal.
func liteValue(k *litedb.Column, s string) (string, error) {
	v, err := k.FromText(s)
	if err != nil {
		return "", err
	}
	switch v := v.(type) {
	case nil:
		return "null", nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case float64:
		return strconv.FormatFloat(v, 'e', -1, 64), nil
	case []byte:
		return "x'" + hex.EncodeToString(v) + "'", nil
	case string:
		return liteString(v), nil
	}
	return "", fmt.Errorf("unexpected value for %s", k.Name)
}

func liteString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// liteDefinition lists the statements that made a table, with a line for
// each column.
func (s *Studio) liteDefinition(ctx context.Context, name string) (string, error) {
	_, r, err := s.lite.Query(ctx, `select sql from sqlite_schema where tbl_name = ? and sql is not null order by type <> 'table' and type <> 'view', type, name`, name)
	if err != nil {
		return "", err
	}
	var out []string
	for i, x := range r {
		q := text(x[0])
		if i == 0 && !strings.HasPrefix(strings.ToLower(q), "create view") {
			q = liteLines(q)
		}
		out = append(out, q+";\n")
	}
	return strings.Join(out, "\n"), nil
}

func liteLines(q string) string {
	var b strings.Builder
	depth, quote := 0, rune(0)
	for _, r := range q {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '(':
			if depth++; depth == 1 {
				b.WriteString("(\n ")
				continue
			}
		case r == ')':
			if depth--; depth == 0 {
				b.WriteString("\n)")
				continue
			}
		case r == ',' && depth == 1:
			b.WriteString(",\n ")
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *Studio) liteImport(c *gin.Context, t *editorTable, head []string, f io.ReadSeeker) (result, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	r := csv.NewReader(f)
	names, err := r.Read()
	if err != nil {
		return nil, err
	}
	cols := make([]*editorColumn, len(names))
	for i, n := range names {
		if cols[i], err = t.col(strings.TrimPrefix(n, "\ufeff")); err != nil {
			return nil, err
		}
	}
	var q strings.Builder
	n := 0
	for ; ; n++ {
		rec, err := r.Read()
		if err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		if n%500 == 0 {
			q.WriteString("; insert into " + t.Ref() + " (" + strings.Join(head, ", ") + ") values (")
		} else {
			q.WriteString(", (")
		}
		for i := range rec {
			v := &rec[i]
			if *v == "" {
				v = nil // an empty field is NULL, as in COPY
			}
			x, err := cols[i].value(v)
			if err != nil {
				line, _ := r.FieldPos(i)
				return nil, fmt.Errorf("Line %d, column %s: %s", line, cols[i].Name, message(err))
			}
			if i > 0 {
				q.WriteString(", ")
			}
			q.WriteString(x)
		}
		q.WriteString(")")
	}
	return done(fmt.Sprintf("Imported %d rows", n)), s.exec(c, q.String())
}

func (s *Studio) liteExport(c *gin.Context, t *editorTable) {
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(t.Name+"_rows.csv"))
	w := csv.NewWriter(c.Writer)
	line := make([]string, len(t.Columns))
	for i, k := range t.Columns {
		line[i] = k.Name
	}
	err := s.lite.Read(c, func(tx *litedb.Tx) error {
		b := new(litedb.SQL)
		t.liteSelect(b, true)
		w.Write(line)
		return t.liteScan(tx, b.W(" FROM ", litedb.Quote(t.liteFull())), func(v []*string) error {
			for i, x := range v {
				if line[i] = ""; x != nil {
					line[i] = *x
				}
			}
			return w.Write(line)
		})
	})
	if w.Flush(); err != nil || w.Error() != nil {
		panic(http.ErrAbortHandler) // a cut-off download must not look complete
	}
}

// ---- table and column sheets

func (s *Studio) liteOptions(d *tableDraft) {
	d.Lite, d.Types, d.Refs = true, options(liteTypes...), []Option{{Label: "No foreign key"}}
	for _, k := range d.Columns {
		if b := k.BaseType; b != "" && !slices.ContainsFunc(d.Types, func(o Option) bool { return o.Value == b }) {
			d.Types = append(d.Types, Option{Value: b, Label: b})
		}
	}
	for _, t := range append(s.liteTablesIn("public"), s.liteSchema().Tables["auth.users"]) {
		for _, k := range s.liteEditorColumns(t) {
			if k.Unique || k.PK && len(t.PK) == 1 {
				schema, name := liteName(t.Name)
				d.Refs = append(d.Refs, Option{Value: fmt.Sprintf("%d.%s", liteID(t.Name), k.Name), Label: schema + "." + name + "." + k.Name})
			}
		}
	}
}

// liteDefine writes a column; key tells that it is the whole primary key.
func (s *Studio) liteDefine(k *draftColumn, key bool) (string, error) {
	q := ident(k.Name) + " " + k.Type
	if k.Identity != "" {
		if !key || !slices.Contains([]string{"int2", "int4", "int8", "integer", "bigint"}, k.Type) {
			return "", fmt.Errorf("Column %q cannot be an identity: in SQLite only a primary key of one integer column can be.", k.Name)
		}
		return ident(k.Name) + " bigint generated by default as identity primary key", nil
	}
	if k.Default != "" {
		if expression.MatchString(k.Default) {
			q += " default " + k.Default
		} else {
			q += " default " + liteString(k.Default)
		}
	}
	if !k.Nullable || k.PK {
		q += " not null"
	}
	if key {
		q += " primary key"
	}
	if k.Ref == "" {
		return q, nil
	}
	id, col, _ := strings.Cut(k.Ref, ".")
	t, err := s.liteFind(oid(id))
	if err != nil {
		return "", errors.New("Choose the column that the foreign key points to.")
	}
	q += " references " + liteRef(t.Name) + " (" + ident(col) + ")"
	if k.OnDelete != "" {
		a, err := pick(k.OnDelete, "cascade", "set null", "set default", "restrict")
		if err != nil {
			return "", err
		}
		q += " on delete " + a
	}
	return q, nil
}

func (s *Studio) liteUnique(table string, k *draftColumn) string {
	return "create unique index " + ident(s.liteIndexName(table, k.Name, "key")) + " on " + liteRef(table) + " (" + ident(k.Name) + ");"
}

func (s *Studio) liteSaveTable(c *gin.Context) (result, error) {
	cols, err := readColumns(c)
	if err != nil {
		return nil, err
	}
	name, rls := c.PostForm("name"), c.PostForm("rls") != ""
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("The table needs a name.")
	}
	if strings.Contains(name, ".") {
		return nil, errors.New("The name of a table cannot contain a dot in SQLite mode.")
	}
	to := result{"message": "Table updated", "redirect": fmt.Sprintf("%s/editor/%d", base, liteID(name))}
	if id := oid(c.Query("oid")); id != 0 {
		t, err := s.liteTable(c, id)
		if err != nil {
			return nil, err
		}
		q, err := s.liteAlter(t, cols, true)
		if err != nil {
			return nil, err
		}
		if rls != t.RLS {
			q += "alter table " + t.Ref() + map[bool]string{true: " enable", false: " disable"}[rls] + " row level security;"
		}
		if name == t.Name {
			delete(to, "redirect")
		} else {
			q += "alter table " + t.Ref() + " rename to " + ident(name) + ";"
		}
		return to, s.exec(c, q)
	}
	if c.DefaultQuery("schema", "public") != "public" {
		return nil, errors.New("In SQLite mode tables can only be created in the schema public.")
	}
	var defs []string
	pk, more := strings.Split(primaryKey(cols), ", "), ""
	for i := range cols {
		d, err := s.liteDefine(&cols[i], cols[i].PK && len(pk) == 1)
		if err != nil {
			return nil, err
		}
		if defs = append(defs, d); cols[i].Unique && !cols[i].PK {
			more += s.liteUnique(name, &cols[i])
		}
	}
	if len(pk) > 1 {
		defs = append(defs, "primary key ("+strings.Join(pk, ", ")+")")
	}
	if len(defs) == 0 {
		return nil, errors.New("The table needs a column.")
	}
	q := "create table " + ident(name) + " (" + strings.Join(defs, ", ") + ");" + more
	if rls {
		q += "alter table " + ident(name) + " enable row level security;"
	}
	to["message"] = "Table " + name + " created"
	return to, s.exec(c, q)
}

func (s *Studio) liteSaveColumn(c *gin.Context) (result, error) {
	t, err := s.liteTable(c, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	cols, err := readColumns(c)
	if err != nil {
		return nil, err
	}
	if len(cols) != 1 || cols[0].Num != int(oid(c.Query("num"))) {
		return nil, errors.New("The form does not match the column.")
	}
	q, err := s.liteAlter(t, cols, false)
	if err != nil {
		return nil, err
	}
	if q == "" {
		return done("Nothing was changed"), nil
	}
	return done("Column saved"), s.exec(c, q)
}

// liteAlter compares the posted columns with the table. SQLite can add, drop
// and rename columns, but not change them.
func (s *Studio) liteAlter(t *editorTable, cols []draftColumn, all bool) (string, error) {
	n, q := t.Ref(), ""
	for i, o := range t.Columns {
		p := slices.IndexFunc(cols, func(k draftColumn) bool { return k.Num == o.Num })
		if p < 0 {
			if all {
				q += "alter table " + n + " drop column " + ident(o.Name) + ";"
			}
			continue
		}
		was, k := draft(i, o), &cols[p]
		if k.Type != was.BaseType || k.Default != o.Default && o.Generated == "" || k.PK != o.PK || (k.Identity != "") != (o.Identity != "") ||
			k.Nullable != o.Nullable && !k.PK || k.Ref != was.OldRef || o.Unique && !k.Unique {
			return "", fmt.Errorf("SQLite can rename column %q, but not change its type, default, keys or whether it is nullable. Add a new column, or create a new table and copy the rows.", o.Name)
		}
		if k.Unique && !o.Unique && !k.PK {
			q += s.liteUnique(t.Name, &draftColumn{editorColumn: o})
		}
		if k.Name != o.Name {
			q += "alter table " + n + " rename column " + ident(o.Name) + " to " + ident(k.Name) + ";"
		}
	}
	for i := range cols {
		k := &cols[i]
		if k.Num != 0 {
			continue
		}
		if k.PK {
			return "", errors.New("SQLite cannot change the primary key of a table that exists.")
		}
		d, err := s.liteDefine(k, false)
		if err != nil {
			return "", err
		}
		q += "alter table " + n + " add column " + d + ";"
		if k.Unique {
			q += s.liteUnique(t.Name, k)
		}
	}
	return q, nil
}

func (s *Studio) liteDuplicate(c *gin.Context) (result, error) {
	t, err := s.liteTable(c, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	name := c.PostForm("name")
	if strings.TrimSpace(name) == "" || strings.Contains(name, ".") {
		return nil, errors.New("The table needs a name without a dot.")
	}
	_, r, err := s.lite.Query(c, `select sql from sqlite_schema where type = 'table' and name = ?`, t.Name)
	if err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, errNotFound
	}
	def, quoted := text(r[0][0]), false
	at := strings.IndexFunc(def, func(r rune) bool {
		if r == '"' {
			quoted = !quoted
		}
		return r == '(' && !quoted
	})
	if at < 0 {
		return nil, errors.New("The definition of the table could not be read.")
	}
	q := "create table " + ident(name) + " " + def[at:] + ";"
	list, err := s.liteIndexList(c)
	if err != nil {
		return nil, err
	}
	for i, x := range list {
		if x.table == t.Name && x.sql != "" && !x.partial && !slices.Contains(x.cols, "") {
			q += "create " + map[bool]string{true: "unique "}[x.unique] + "index " + ident(fmt.Sprintf("%s_%d_idx", name, i)) + " on " + ident(name) + " (" + identList(x.cols) + ");"
		}
	}
	if t.RLS {
		q += "alter table " + ident(name) + " enable row level security;"
	}
	if c.PostForm("data") != "" {
		var cols []string
		for _, k := range t.Columns {
			if k.Generated == "" {
				cols = append(cols, k.Name)
			}
		}
		q += "insert into " + ident(name) + " (" + identList(cols) + ") select " + identList(cols) + " from " + t.Ref() + ";"
	}
	return done("Table duplicated"), s.exec(c, q)
}

func identList(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = ident(n)
	}
	return strings.Join(out, ", ")
}

// ---- indexes

type liteIndex struct {
	table, name     string
	unique, partial bool
	cols            []string // "" stands for an expression
	sql             string   // empty for the index of a constraint
}

func (s *Studio) liteIndexList(ctx context.Context) (out []liteIndex, err error) {
	_, r, err := s.lite.Query(ctx, `select t.name, i.name, i."unique", i.partial, (select json_group_array(coalesce(c.name, '')) from pragma_index_info(i.name) c),
 (select x.sql from sqlite_schema x where x.type = 'index' and x.name = i.name) from sqlite_schema t, pragma_index_list(t.name) i where t.type = 'table' order by 1, 2`)
	for _, x := range r {
		i := liteIndex{table: text(x[0]), name: text(x[1]), unique: x[2] == int64(1), partial: x[3] == int64(1), sql: text(x[5])}
		json.Unmarshal([]byte(text(x[4])), &i.cols)
		out = append(out, i)
	}
	return
}

func (x *liteIndex) definition() string {
	if x.sql != "" {
		return x.sql
	}
	return "unique (" + identList(x.cols) + ")\n-- made by a constraint of " + liteRef(x.table)
}

// liteIndexName finds a free name like the ones PostgreSQL gives.
func (s *Studio) liteIndexName(table, col, end string) string {
	list, _ := s.liteIndexList(context.Background())
	name := table + "_" + col + "_" + end
	for n, try := 1, name; ; n++ {
		if !slices.ContainsFunc(list, func(x liteIndex) bool { return strings.EqualFold(x.name, try) }) {
			return try
		}
		try = name + strconv.Itoa(n)
	}
}

func (s *Studio) liteIndexes(c *gin.Context, p *Page) (row, error) {
	list, err := s.liteIndexList(c)
	var out []row
	for _, x := range list {
		schema, table := liteName(x.table)
		if schema != p.Schema {
			continue
		}
		cols := slices.Clone(x.cols)
		for i := range cols {
			cols[i] = cmp.Or(cols[i], "(expression)")
		}
		_, name := liteName(x.name)
		out = append(out, row{"oid": liteID(x.name), "table": table, "name": name, "columns": cols})
	}
	return row{"rows": out}, err
}

func (s *Studio) liteFindIndex(c *gin.Context) (*liteIndex, error) {
	list, err := s.liteIndexList(c)
	for i := range list {
		if liteID(list[i].name) == int64(oid(c.Query("oid"))) {
			return &list[i], nil
		}
	}
	return nil, cmp.Or(err, errNotFound)
}

func (s *Studio) liteViewIndex(c *gin.Context) (*Form, error) {
	x, err := s.liteFindIndex(c)
	if err != nil {
		return nil, err
	}
	return &Form{Title: "Index: " + x.name, Fields: []Field{{Name: "def", Type: "code", Label: "Definition", Value: x.definition(), ReadOnly: true, Wide: true}}}, nil
}

func (s *Studio) liteDropIndex(c *gin.Context) (result, error) {
	x, err := s.liteFindIndex(c)
	if err != nil {
		return nil, err
	}
	if x.sql == "" {
		return nil, errors.New("This index belongs to a primary key or unique constraint of the table.")
	}
	return done("Index deleted"), s.exec(c, "drop index "+ident(x.name))
}

func (s *Studio) liteIndexForm(c *gin.Context) (*Form, error) {
	var cols []Option
	for _, t := range s.liteTablesIn("public") {
		for i, k := range t.Columns {
			if !t.View && !t.Virtual {
				cols = append(cols, Option{Value: fmt.Sprintf("%d.%d", liteID(t.Name), i+1), Label: t.Name + " → " + k.Name})
			}
		}
	}
	return &Form{Title: "Create new index", Submit: "Create index", Fields: []Field{
		{Name: "columns", Label: "Columns in \"public\"", Type: "checks", Options: cols, Desc: "Choose columns of one table"}, separator,
		{Name: "unique", Label: "Unique", Type: "switch", Desc: "Refuse rows with the same values in these columns"}}}, nil
}

func (s *Studio) liteSaveIndex(c *gin.Context) (result, error) {
	var t *litedb.Table
	var cols []string
	for _, v := range c.PostFormArray("columns") {
		id, n, _ := strings.Cut(v, ".")
		x, err := s.liteFind(oid(id))
		if err != nil {
			return nil, err
		}
		if t != nil && t.Name != x.Name {
			return nil, errors.New("Choose columns of one table only.")
		}
		i := int(oid(n)) - 1
		if t = x; i < 0 || i >= len(t.Columns) {
			return nil, errNotFound
		}
		cols = append(cols, t.Columns[i].Name)
	}
	if t == nil {
		return nil, errors.New("Choose at least one column.")
	}
	name := s.liteIndexName(t.Name, strings.Join(cols, "_"), "idx")
	return done("Index created"), s.exec(c, "create "+map[bool]string{true: "unique "}[c.PostForm("unique") != ""]+"index "+ident(name)+" on "+liteRef(t.Name)+" ("+identList(cols)+")")
}

// ---- policies

func litePolicy(p litedb.Policy) row {
	return row{"oid": liteID(p.Table, p.Name), "table": liteID(p.Table), "name": p.Name, "permissive": p.Permissive, "command": p.Command, "roles": p.Roles, "using": p.Using, "check": p.Check}
}

func (s *Studio) litePoliciesOf(table string) (out []row) {
	for _, p := range s.liteSchema().Policies() {
		if p.Table == table {
			out = append(out, litePolicy(p))
		}
	}
	return
}

func (s *Studio) litePolicies(schema string) row {
	var out []row
	for _, t := range s.liteTablesIn(schema) {
		if _, name := liteName(t.Name); !t.View {
			out = append(out, row{"oid": liteID(t.Name), "name": name, "rls": t.RLS, "policies": s.litePoliciesOf(t.Name), "api": s.litePublic(t, "SELECT")})
		}
	}
	return row{"rows": out}
}

func (s *Studio) liteFindPolicy(c *gin.Context) (*litedb.Policy, error) {
	for _, p := range s.liteSchema().Policies() {
		if liteID(p.Table, p.Name) == int64(oid(c.Query("oid"))) {
			return &p, nil
		}
	}
	return nil, errNotFound
}

// liteAlterPolicy replaces a policy; both statements run in one transaction.
func (s *Studio) liteAlterPolicy(c *gin.Context, name, cmd, rest string) (result, error) {
	p, err := s.liteFindPolicy(c)
	if err != nil {
		return nil, err
	}
	b, err := pick(c.PostForm("behavior"), "permissive", "restrictive")
	if err != nil {
		return nil, err
	}
	on := " on " + liteRef(p.Table)
	return done("Policy updated"), s.exec(c, "drop policy "+ident(p.Name)+on+"; create policy "+name+on+" as "+b+" for "+cmd+rest)
}

func (s *Studio) liteForms(forms map[string]form, actions map[string]action) {
	for _, n := range []string{"function", "trigger", "type", "view-migration", "role", "extension", "cron", "queue", "queue-send", "secret", "webhook", "wrapper", "wrapper-table"} {
		delete(forms, n)
	}
	forms["table"], forms["column"] = form{s.tableForm, s.liteSaveTable}, form{s.columnForm, s.liteSaveColumn}
	forms["duplicate-table"] = form{s.duplicateForm, s.liteDuplicate}
	forms["index"], forms["view-index"] = form{s.liteIndexForm, s.liteSaveIndex}, form{open: s.liteViewIndex}
	user, bucket, relation, update := actions["user"], actions["bucket"], actions["drop-relation"], actions["update-check"]
	clear(actions)
	actions["user"], actions["bucket"], actions["drop-relation"], actions["update-check"], actions["drop-index"] = user, bucket, relation, update, s.liteDropIndex
	actions["drop-column"] = func(c *gin.Context) (result, error) {
		t, err := s.liteTable(c, oid(c.Query("oid")))
		if err != nil {
			return nil, err
		}
		n := int(oid(c.Query("num"))) - 1
		if n < 0 || n >= len(t.Columns) {
			return nil, errNotFound
		}
		return done("Column deleted"), s.exec(c, "alter table "+t.Ref()+" drop column "+ident(t.Columns[n].Name))
	}
	actions["drop-policy"] = func(c *gin.Context) (result, error) {
		p, err := s.liteFindPolicy(c)
		if err != nil {
			return nil, err
		}
		return done("Policy deleted"), s.exec(c, "drop policy "+ident(p.Name)+" on "+liteRef(p.Table))
	}
	actions["rls"] = func(c *gin.Context) (result, error) {
		t, err := s.liteFind(oid(c.Query("oid")))
		if err != nil {
			return nil, err
		}
		verb := "disable"
		if c.Query("on") == "1" {
			verb = "enable"
		}
		return done("Row Level Security " + verb + "d"), s.exec(c, "alter table "+liteRef(t.Name)+" "+verb+" row level security")
	}
}

// ---- schema visualizer and settings

func (s *Studio) liteVisualizer(schema string) row {
	tables, links := []row{}, []row{}
	for _, t := range s.liteTablesIn(schema) {
		if t.View {
			continue
		}
		var cols []row
		for _, k := range s.liteEditorColumns(t) {
			cols = append(cols, row{"n": k.Name, "t": k.Format, "pk": k.PK, "nn": !k.Nullable, "u": k.Unique, "id": k.Identity != ""})
		}
		_, name := liteName(t.Name)
		tables = append(tables, row{"id": liteID(t.Name), "name": name, "cols": cols})
		for _, f := range t.FKs {
			if to, c := s.liteSchema().References(f); to != nil {
				links = append(links, row{"a": liteID(t.Name), "b": liteID(to.Name), "ac": c[0][0], "bc": c[0][1]})
			}
		}
	}
	return row{"graph": row{"tables": tables, "links": links}, "n": len(tables)}
}

func (s *Studio) liteSettings(*gin.Context, *Page) (row, error) {
	file, err := filepath.Abs(filepath.Join(s.cfg.DataDir, "goatbase.db"))
	if err != nil {
		return nil, err
	}
	var n int64
	for _, end := range []string{"", "-wal"} {
		if i, err := os.Stat(file + end); err == nil {
			n += i.Size()
		}
	}
	return row{"file": file, "size": size(n)}, nil
}

// ---- SQL editor

func (s *Studio) liteQuery(c *gin.Context, ctx context.Context, sql string) {
	start := time.Now()
	cols, rows, err := s.lite.Query(ctx, sql)
	if err != nil {
		e := gin.H{"message": message(err)}
		if pg, ok := errors.AsType[*pgconn.PgError](err); ok {
			e["code"] = pg.Code
		}
		c.JSON(http.StatusBadRequest, e)
		return
	}
	out, size, cut := [][]*string{}, 0, false
	for _, r := range rows {
		if cut = len(out) >= maxResultRows || size > maxResultBytes; cut {
			break
		}
		line := make([]*string, len(r))
		for i, v := range r {
			if v != nil {
				x := liteShow(v)
				line[i], size = &x, size+len(x)
			}
		}
		out = append(out, line)
	}
	if cols == nil {
		cols = []string{}
	}
	c.JSON(http.StatusOK, gin.H{"columns": cols, "rows": out, "cut": cut, "ms": time.Since(start).Milliseconds()})
}

func liteShow(v any) string {
	switch v := v.(type) {
	case []byte:
		return `\x` + hex.EncodeToString(v)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	return fmt.Sprint(v)
}

// ---- users and buckets

// liteList runs a query and names the values.
func (s *Studio) liteList(ctx context.Context, sql string, args ...any) ([]row, error) {
	cols, r, err := s.lite.Query(ctx, sql, args...)
	var out []row
	for _, x := range r {
		m := row{}
		for i, c := range cols {
			m[c] = x[i]
		}
		out = append(out, m)
	}
	return out, err
}

const liteUserColumns = `u.*, coalesce(u.banned_until > now(), 0) as banned, (select count(*) from auth.sessions s where s.user_id = u.id) as sessions,
 (select group_concat(distinct i.provider) from auth.identities i where i.user_id = u.id) as providers from auth.users u where u.deleted_at is null`

// liteUserRow gives a user the form that PostgreSQL's queries have.
func liteUserRow(u row) row {
	raw := row{}
	for k, v := range u {
		if x, ok := v.(string); ok && strings.HasPrefix(k, "raw_") {
			v = json.RawMessage(x)
		}
		if !slices.Contains([]string{"encrypted_password", "banned", "sessions", "providers"}, k) {
			raw[k] = v
		}
	}
	for k, v := range u {
		if x, ok := v.(string); ok && (strings.HasSuffix(k, "_at") || k == "banned_until") {
			if t, err := time.Parse(time.RFC3339Nano, x); err == nil {
				u[k] = t
			}
		}
	}
	var meta map[string]any
	json.Unmarshal([]byte(text(u["raw_user_meta_data"])), &meta)
	u["j"], u["meta"], u["email"], u["phone"] = raw, meta, text(u["email"]), text(u["phone"])
	u["confirmed_at"] = u["email_confirmed_at"]
	if u["confirmed_at"] == nil {
		u["confirmed_at"] = u["phone_confirmed_at"]
	}
	u["confirmed"], u["anonymous"], u["banned"], u["sso"] = u["confirmed_at"] != nil, u["is_anonymous"] == true, u["banned"] == int64(1), false
	u["factors"], u["sessions"] = 0, int(u["sessions"].(int64))
	var p []string
	if x := text(u["providers"]); x != "" {
		p = strings.Split(x, ",")
		slices.Sort(p)
	}
	u["providers"] = p
	return u
}

func (s *Studio) liteUsers(c *gin.Context, q, by string, page int) ([]row, int64, error) {
	where, args := "", []any{}
	if q != "" {
		args = append(args, q)
		switch by {
		case "id":
			where = " and u.id = lower(?1)"
		case "phone":
			where = " and goat_like(u.phone, ?1 || '%', 0)"
		case "name":
			where = ` and (goat_like(goat_get(u.raw_user_meta_data, 'full_name', 1), '%' || ?1 || '%', 1) or goat_like(goat_get(u.raw_user_meta_data, 'name', 1), '%' || ?1 || '%', 1) or goat_like(goat_get(u.raw_user_meta_data, 'display_name', 1), '%' || ?1 || '%', 1))`
		default:
			where = " and goat_like(u.email, '%' || ?1 || '%', 1)"
		}
	}
	switch c.Query("type") {
	case "verified":
		where += " and coalesce(u.email_confirmed_at, u.phone_confirmed_at) is not null"
	case "unverified":
		where += " and coalesce(u.email_confirmed_at, u.phone_confirmed_at) is null"
	case "anonymous":
		where += " and u.is_anonymous"
	}
	order := map[string]string{"created": "u.created_at desc", "signin": "u.last_sign_in_at desc nulls last"}[c.Query("sort")]
	r, err := s.liteList(c, "select "+liteUserColumns+where+" order by "+cmp.Or(order, "u.id")+fmt.Sprintf(" limit 51 offset %d", (page-1)*50), args...)
	if err != nil {
		return nil, 0, err
	}
	for _, u := range r {
		liteUserRow(u)
	}
	_, n, err := s.lite.Query(c, "select count(*) from auth.users u where u.deleted_at is null"+where, args...)
	if err != nil {
		return nil, 0, err
	}
	return r, n[0][0].(int64), nil
}

func (s *Studio) liteUser(c *gin.Context, id string) (row, error) {
	r, err := s.liteList(c, "select "+liteUserColumns+" and u.id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, errNotFound
	}
	return liteUserRow(r[0]), nil
}

func (s *Studio) liteBuckets(c *gin.Context, id string) ([]row, error) {
	r, err := s.liteList(c, `select id, name, public, file_size_limit as lim, allowed_mime_types as mime from storage.buckets where ?1 in ('', id) order by lower(name)`, id)
	for _, b := range r {
		var m []string
		json.Unmarshal([]byte(text(b["mime"])), &m)
		b["mime"] = m
	}
	return r, err
}

// ---- assistant

const liteAIPrompt = `

# This project runs on SQLite
- GoatBase runs in SQLite mode: SQL is SQLite's dialect, not PostgreSQL's. There are no schemas besides public, auth, storage and realtime, and no functions, extensions, roles, enums, arrays, sequences or procedural code. Edge Functions are not available.
- Column types: text, varchar, uuid, integer, bigint, real, numeric, boolean, json, jsonb, timestamptz, timestamp, date, time, bytea. "bigint generated by default as identity primary key", now() and gen_random_uuid() work. Use a check constraint instead of an enum.
- ALTER TABLE can only add, rename and drop columns and rename the table. Triggers use SQLite's syntax, may be on auth.users, and need no function.
- "enable row level security", "create policy", "drop policy", "grant" and "revoke" work as in PostgreSQL. A policy may use columns, literals, comparisons, and, or, not, in, like, is null, coalesce, lower, auth.uid(), auth.role(), auth.jwt() and exists or in subqueries on other tables. Alter policy does not exist: drop and create it.
- A table without row level security is closed for the API until it is granted.
- A script is one transaction; do not write begin or commit.`

var liteTools = []aiTool{
	{"list_tables", "Tables and views with their definition and whether RLS is on", schemasParam, func(s *Studio, ctx context.Context, a map[string]any) (any, error) {
		out := []row{}
		for _, schema := range strs(a["schemas"]) {
			for _, t := range s.liteTablesIn(schema) {
				def, err := s.liteDefinition(ctx, t.Name)
				if err != nil {
					return nil, err
				}
				_, name := liteName(t.Name)
				_, kind := liteKind(t)
				out = append(out, row{"schema": schema, "name": name, "kind": kind, "rls_enabled": t.RLS, "definition": def})
			}
		}
		return out, nil
	}},
	{"list_policies", "RLS policies", schemasParam, func(s *Studio, _ context.Context, a map[string]any) (any, error) {
		out := []row{}
		for _, p := range s.liteSchema().Policies() {
			if schema, name := liteName(p.Table); slices.Contains(strs(a["schemas"]), schema) {
				out = append(out, row{"schema": schema, "table": name, "name": p.Name, "permissive": p.Permissive, "roles": p.Roles, "cmd": p.Command, "using": p.Using, "with_check": p.Check})
			}
		}
		return out, nil
	}},
	{"load_knowledge", "Detailed instructions for a topic; examples in it are for PostgreSQL", `{"type":"object","properties":{"topic":{"type":"string","enum":["rls","storage","realtime"]}},"required":["topic"]}`, postgresTools[len(postgresTools)-2].run},
	postgresTools[len(postgresTools)-1], // execute_sql
}

// ---- samples in the SQL editor

var liteSamples = map[string][]sample{
	"templates": {
		{"Create table", "Basic table template. Change \"table_name\" to the name you prefer.", "create table table_name (\n  id bigint generated by default as identity primary key,\n  inserted_at timestamptz default now() not null,\n  data jsonb,\n  name text\n);\nalter table table_name enable row level security;"},
		{"Add view", "Template to add a view. Make sure to change the table and column names.", "create view countries_view as\nselect id, continent\nfrom countries;"},
		{"Add column", "Template to add a column.", "alter table table_name\nadd column new_column_name text;"},
		{"Open a table to the API", "Let everyone read a table that has no Row Level Security.", "grant select on table_name to anon, authenticated;"},
		{"Automatically update timestamps", "Update a column timestamp on every update.", "create trigger handle_updated_at after update on table_name\nbegin\n  update table_name set updated_at = now() where id = new.id;\nend;"},
		{"Show tables and indexes", "Get the statements that made the tables, indexes and triggers.", "select type, name, sql\nfrom sqlite_schema\nwhere sql is not null and name not like '%.%'\norder by tbl_name, type desc;"},
		{"Show the query plan", "See whether a query uses an index.", "explain query plan\nselect * from table_name where id = 1;"},
	},
	"examples": {
		sqlSamples["examples"][0],
		{"User management", "Sets up a public profiles table which you can access with your API.", "create table profiles (\n  id uuid primary key references auth.users (id) on delete cascade,\n  updated_at timestamptz,\n  username text unique check (length(username) >= 3),\n  full_name text,\n  avatar_url text\n);\nalter table profiles enable row level security;\ncreate policy \"Public profiles are viewable by everyone.\" on profiles for select using (true);\ncreate policy \"Users can insert their own profile.\" on profiles for insert to authenticated\n  with check (auth.uid() = id);\ncreate policy \"Users can update own profile.\" on profiles for update to authenticated\n  using (auth.uid() = id);\n\ncreate trigger on_auth_user_created after insert on auth.users\nbegin\n  insert into profiles (id, full_name, avatar_url)\n  values (new.id, new.raw_user_meta_data ->> 'full_name', new.raw_user_meta_data ->> 'avatar_url');\nend;"},
	},
}
