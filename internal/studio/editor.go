package studio

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	litedb "goatbase/internal/lite/db"
)

const maxCell = 10240 // longer values are cut in the grid

type editorTable struct {
	Oid                    int64
	Schema, Name, Kind     string
	RLS, Editable          bool
	Policies               int
	Columns                []editorColumn
	Rows                   []editorRow
	Total                  int64
	Estimated              bool
	Page, Pages, Limit     int
	Sort, SortDir          string
	Filters                []tableFilter
	Role, Sub              string
	View, Definition, Grid string
	Realtime               bool
	URL                    url.Values
}
type editorColumn struct {
	Num                  int
	Name, Type, Format   string
	Nullable, PK, Unique bool
	Default, Comment     string
	Identity, Generated  string
	Enum                 []string
	RefOid               int64
	RefColumn, RefTable  string
	Width                int
	lite                 *litedb.Column // converts values in SQLite mode
}
type editorRow struct {
	Key   string // primary key as JSON, empty without one
	Cells []editorCell
}
type editorCell struct {
	Text      string
	Null, Cut bool
}
type tableFilter struct{ Column, Op, Value, Raw string }

func (t *editorTable) Ref() string { return ident(t.Schema, t.Name) }

// With builds the page's address with one setting changed.
func (t *editorTable) With(kv ...string) string {
	v := url.Values{}
	for k, x := range t.URL {
		v[k] = slices.Clone(x)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		if v.Del(kv[i]); kv[i+1] != "" {
			v.Set(kv[i], kv[i+1])
		}
	}
	return "?" + v.Encode()
}

func (t *editorTable) Without(raw string) string {
	v := url.Values{}
	for k, x := range t.URL {
		v[k] = slices.Clone(x)
	}
	v["filter"] = slices.DeleteFunc(v["filter"], func(s string) bool { return s == raw })
	return "?" + v.Encode()
}

func (s *Studio) editorRoutes(p *gin.RouterGroup) {
	p.GET("/editor", func(c *gin.Context) { s.editorPage(c, nil) })
	p.GET("/editor/:oid", func(c *gin.Context) {
		t, err := s.loadTable(c, oid(c.Param("oid")))
		if err == nil {
			err = s.loadRows(c, t)
		}
		if errors.Is(err, errNotFound) {
			c.Status(http.StatusNotFound)
			s.render(c, "notfound", &Page{Title: "Page not found", Rail: "Table Editor"})
			return
		}
		if t == nil {
			s.fail(c, &Page{Title: "Table Editor", Rail: "Table Editor"}, err)
			return
		}
		s.editorPage(c, t, err)
	})
	p.POST("/_/rows/:oid", func(c *gin.Context) {
		r, err := s.changeRows(c)
		reply(c, r, err)
	})
	p.POST("/_/import/:oid", func(c *gin.Context) {
		r, err := s.importCSV(c)
		reply(c, r, err)
	})
	p.GET("/_/export/:oid", s.exportCSV)
}

func (s *Studio) editorPage(c *gin.Context, t *editorTable, errs ...error) {
	p := &Page{Title: "Table Editor", Rail: "Table Editor", Section: "Table Editor", Side: true}
	if err := s.schemas(c, p); err != nil {
		s.fail(c, p, err)
		return
	}
	if t != nil {
		p.Title, p.Schema = t.Name, t.Schema
	}
	list, err := s.editorTables(c, p.Schema)
	if err != nil {
		s.fail(c, p, err)
		return
	}
	d := row{"tables": list, "t": t}
	if len(errs) > 0 && errs[0] != nil {
		d["error"] = message(errs[0])
	}
	p.Data = d
	s.render(c, "editor", p)
}

func (s *Studio) editorTables(c *gin.Context, schema string) ([]row, error) {
	if s.lite != nil {
		return s.liteTableList(schema), nil
	}
	return s.rows(c, sqlEditorTables, schema, s.cfg.Schemas)
}

func (s *Studio) loadTable(c *gin.Context, id uint32) (*editorTable, error) {
	if s.lite != nil {
		return s.liteTable(c, id)
	}
	r, err := s.one(c, sqlRelation, id)
	if err != nil {
		return nil, err
	}
	t := &editorTable{Oid: r["oid"].(int64), Schema: r["schema"].(string), Name: r["name"].(string), Kind: r["kind"].(string), RLS: r["rls"].(bool), URL: c.Request.URL.Query()}
	cols, err := s.rows(c, sqlColumns, id)
	if err != nil {
		return nil, err
	}
	extra, err := s.rows(c, `select k.contype::text as type, k.conkey::int4[] as cols, k.confrelid::int8 as ref, coalesce(k.confrelid::regclass::text,'') as reftable,
 (select attname from pg_attribute where attrelid=k.confrelid and attnum=k.confkey[1]) as refcol from pg_constraint k where k.conrelid=$1 and k.contype in ('p','u','f')`, id)
	if err != nil {
		return nil, err
	}
	enums, err := s.rows(c, `select a.attnum::int as num, array_agg(e.enumlabel::text order by e.enumsortorder) as v from pg_attribute a join pg_enum e on e.enumtypid=a.atttypid where a.attrelid=$1 group by 1`, id)
	if err != nil {
		return nil, err
	}
	for _, x := range cols {
		k := editorColumn{Num: int(x["num"].(int32)), Name: x["name"].(string), Type: x["type"].(string), Format: strings.TrimPrefix(x["format"].(string), "_"),
			Nullable: x["nullable"].(bool), Default: text(x["def"]), Comment: text(x["comment"]), Identity: text(x["identity"]), Generated: text(x["generated"])}
		if strings.HasSuffix(k.Type, "[]") {
			k.Format += "[]"
		}
		for _, e := range extra {
			on := e["cols"].([]any)
			if !slices.ContainsFunc(on, func(v any) bool { return int(v.(int32)) == k.Num }) {
				continue
			}
			switch e["type"] {
			case "p":
				k.PK = true
			case "u":
				k.Unique = k.Unique || len(on) == 1
			case "f":
				if len(on) == 1 {
					k.RefOid, k.RefTable, k.RefColumn = e["ref"].(int64), e["reftable"].(string), text(e["refcol"])
				}
			}
		}
		for _, e := range enums {
			if int(e["num"].(int32)) == k.Num {
				k.Enum = strs(e["v"])
			}
		}
		t.Columns = append(t.Columns, k)
	}
	t.Editable = (t.Kind == "r" || t.Kind == "p")
	t.widths()
	return t, nil
}

func (t *editorTable) widths() {
	t.Grid = "65px"
	for i := range t.Columns {
		k := &t.Columns[i]
		switch f := k.Format; {
		case strings.HasPrefix(f, "timestamp"):
			k.Width = 189
		case strings.HasPrefix(f, "int"), strings.HasPrefix(f, "float"), f == "numeric", f == "bool", f == "date":
			k.Width = 120
		default:
			k.Width = 250
		}
		t.Grid += fmt.Sprintf(" %dpx", k.Width)
	}
	t.Grid += " 100px"
}

func (t *editorTable) col(name string) (*editorColumn, error) {
	for i := range t.Columns {
		if t.Columns[i].Name == name {
			return &t.Columns[i], nil
		}
	}
	return nil, fmt.Errorf("the table has no column %q", name)
}

var filterOps = map[string]string{"eq": "=", "neq": "<>", "gt": ">", "gte": ">=", "lt": "<", "lte": "<=", "like": "like", "ilike": "ilike", "in": "in", "is": "is"}

// where turns the filters into a condition; every value becomes a literal.
func (t *editorTable) where() (string, error) {
	var w []string
	for _, f := range t.Filters {
		k, err := t.col(f.Column)
		if err != nil {
			return "", err
		}
		n := ident(k.Name)
		switch f.Op {
		case "like", "ilike":
			if k.lite != nil {
				v := strings.ReplaceAll(f.Value, "'", "''")
				w = append(w, fmt.Sprintf("goat_like(%s, '%s', %d)", n, v, strings.Count(f.Op, "ilike")))
				break
			}
			w = append(w, n+"::text "+f.Op+" "+literal(f.Value))
		case "is":
			v, err := pick(strings.ToLower(f.Value), "null", "not null", "true", "false")
			if err != nil {
				return "", err
			}
			w = append(w, n+" is "+v)
		case "in":
			var in []string
			for _, v := range strings.Split(f.Value, ",") {
				v = strings.TrimSpace(v)
				if v, err = k.value(&v); err != nil {
					return "", err
				}
				in = append(in, v)
			}
			w = append(w, n+" in ("+strings.Join(in, ", ")+")")
		default:
			op, ok := filterOps[f.Op]
			if !ok {
				return "", fmt.Errorf("%q is not a filter operator", f.Op)
			}
			v, err := k.value(&f.Value)
			if err != nil {
				return "", err
			}
			w = append(w, n+" "+op+" "+v)
		}
	}
	if w == nil {
		return "", nil
	}
	return " where " + strings.Join(w, " and "), nil
}

func (s *Studio) loadRows(c *gin.Context, t *editorTable) error {
	t.Limit, t.Page, t.View, t.Role, t.Sub = 100, 1, c.Query("view"), c.DefaultQuery("role", "postgres"), c.Query("sub")
	if n, _ := strconv.Atoi(c.Query("limit")); n == 500 || n == 1000 {
		t.Limit = n
	}
	if n, _ := strconv.Atoi(c.Query("page")); n > 1 {
		t.Page = n
	}
	t.Pages = t.Page
	for _, f := range c.QueryArray("filter") {
		if v := strings.SplitN(f, ":", 3); len(v) == 3 {
			t.Filters = append(t.Filters, tableFilter{v[0], v[1], v[2], f})
		}
	}
	if s.lite != nil {
		return s.liteRows(c, t)
	}
	n, err := s.one(c, `select (select count(*)::int from pg_policy where polrelid=$1) as policies, (select reltuples::int8 from pg_class where oid=$1) as est,
 exists(select 1 from pg_publication_rel r join pg_publication p on p.oid=r.prpubid where r.prrelid=$1 and p.pubname='supabase_realtime') as realtime`, t.Oid)
	if err != nil {
		return err
	}
	t.Policies, t.Realtime = int(n["policies"].(int32)), n["realtime"].(bool)
	if t.View == "definition" {
		t.Definition, err = s.definition(c, t)
		return err
	}
	where, err := t.where()
	if err != nil {
		return err
	}
	var sel []string
	for _, k := range t.Columns {
		sel = append(sel, fmt.Sprintf("left(%s::text, %d)", ident(k.Name), maxCell+1))
	}
	order, err := t.order(c.Query("sort"))
	if err != nil {
		return err
	}
	if len(sel) == 0 {
		return nil
	}
	db, err := s.session(c, t.Role, t.Sub)
	if err != nil {
		return err
	}
	defer db.Close(context.Background())
	if est := n["est"].(int64); where == "" && est > 50000 {
		t.Total, t.Estimated = est, true
	} else if err := db.QueryRow(c, "select count(*) from "+t.Ref()+where).Scan(&t.Total); err != nil {
		return err
	}
	if t.Pages = int((t.Total + int64(t.Limit) - 1) / int64(t.Limit)); t.Pages < 1 {
		t.Pages = 1
	}
	r, err := db.Query(c, fmt.Sprintf("select %s from %s%s%s limit %d offset %d", strings.Join(sel, ", "), t.Ref(), where, order, t.Limit, (t.Page-1)*t.Limit))
	if err != nil {
		return err
	}
	defer r.Close()
	for r.Next() {
		vals := make([]*string, len(sel))
		dst := make([]any, len(sel))
		for i := range vals {
			dst[i] = &vals[i]
		}
		if err := r.Scan(dst...); err != nil {
			return err
		}
		t.add(vals)
	}
	return r.Err()
}

// order sorts by the chosen column, then by the primary key.
func (t *editorTable) order(sort string) (string, error) {
	var by []string
	if t.Sort, t.SortDir, _ = strings.Cut(sort, ":"); t.Sort != "" {
		if _, err := t.col(t.Sort); err != nil {
			return "", err
		}
		if t.SortDir != "desc" {
			t.SortDir = "asc"
		}
		by = append(by, ident(t.Sort)+" "+t.SortDir)
	}
	for _, k := range t.Columns {
		if k.PK {
			by = append(by, ident(k.Name))
		}
	}
	if by == nil {
		return "", nil
	}
	return " order by " + strings.Join(by, ", "), nil
}

// add takes a row as text, each value up to one character over maxCell.
func (t *editorTable) add(vals []*string) {
	x, key := editorRow{Cells: make([]editorCell, len(vals))}, map[string]string{}
	for i, v := range vals {
		k := &t.Columns[i]
		if v == nil {
			x.Cells[i].Null = true
			continue
		}
		if x.Cells[i].Text = *v; len([]rune(*v)) > maxCell {
			x.Cells[i].Cut, x.Cells[i].Text = true, string([]rune(*v)[:maxCell])+"..."
		}
		if k.PK {
			key[k.Name] = *v
		}
		if strings.HasPrefix(k.Format, "json") && !x.Cells[i].Cut {
			var b bytes.Buffer // shown the way the original does, without spaces
			if json.Compact(&b, []byte(*v)) == nil {
				x.Cells[i].Text = b.String()
			}
		}
		if k.Format == "bool" {
			x.Cells[i].Text = strings.ToUpper(*v)
		}
	}
	if len(key) > 0 {
		b, _ := json.Marshal(key)
		x.Key = string(b)
	}
	t.Rows = append(t.Rows, x)
}

// session opens a connection of its own that acts as a role, so that nothing
// it sets can leak into the pool.
func (s *Studio) session(ctx context.Context, role, sub string) (*pgx.Conn, error) {
	role, err := pick(role, "postgres", "anon", "authenticated", "service_role")
	if err != nil {
		return nil, err
	}
	conf := s.db.Config().ConnConfig.Copy()
	conf.DefaultQueryExecMode = pgx.QueryExecModeExec
	db, err := pgx.ConnectConfig(ctx, conf)
	if err != nil || role == "postgres" {
		return db, err
	}
	claims := map[string]any{"role": role, "iss": "supabase", "exp": time.Now().Add(time.Hour).Unix()}
	if role == "authenticated" && sub != "" {
		claims["sub"], claims["aud"] = sub, "authenticated"
	}
	j, _ := json.Marshal(claims)
	if _, err = db.Exec(ctx, `select set_config('request.jwt.claims',$1,false), set_config('request.jwt.claim.sub',$2,false), set_config('request.jwt.claim.role',$3,false), set_config('role',$3,false)`, string(j), sub, role); err != nil {
		db.Close(context.Background())
		return nil, err
	}
	return db, nil
}

func (s *Studio) definition(c *gin.Context, t *editorTable) (string, error) {
	if t.Kind == "v" || t.Kind == "m" {
		r, err := s.one(c, `select pg_get_viewdef($1::oid,true) as d`, t.Oid)
		if err != nil {
			return "", err
		}
		kind := "view "
		if t.Kind == "m" {
			kind = "materialized view "
		}
		return "create " + kind + t.Ref() + " as\n" + r["d"].(string), nil
	}
	var l []string
	for _, k := range t.Columns {
		d := "  " + ident(k.Name) + " " + k.Type
		switch {
		case k.Generated == "s":
			d += " generated always as (" + k.Default + ") stored"
		case k.Identity == "a":
			d += " generated always as identity"
		case k.Identity == "d":
			d += " generated by default as identity"
		case k.Default != "":
			d += " default " + k.Default
		}
		if !k.Nullable {
			d += " not null"
		}
		l = append(l, d)
	}
	cons, err := s.rows(c, `select conname as n, pg_get_constraintdef(oid) as d from pg_constraint where conrelid=$1 and contype<>'n' order by contype<>'p', 1`, t.Oid)
	if err != nil {
		return "", err
	}
	for _, x := range cons {
		l = append(l, "  constraint "+ident(x["n"].(string))+" "+x["d"].(string))
	}
	out := "create table " + t.Ref() + " (\n" + strings.Join(l, ",\n") + "\n);\n"
	more, err := s.rows(c, `select pg_get_indexdef(indexrelid) as d from pg_index i where indrelid=$1 and not exists(select 1 from pg_constraint where conindid=i.indexrelid)
 union all select pg_get_triggerdef(oid) from pg_trigger where tgrelid=$1 and not tgisinternal`, t.Oid)
	for _, x := range more {
		out += "\n" + x["d"].(string) + ";\n"
	}
	return out, err
}

func (t *editorTable) match(key map[string]string) (string, error) {
	var w []string
	for _, k := range t.Columns {
		if k.PK {
			v, ok := key[k.Name]
			if !ok {
				return "", errors.New("The row has no primary key value.")
			}
			q, err := k.value(&v)
			if err != nil {
				return "", err
			}
			w = append(w, ident(k.Name)+" = "+q)
		}
	}
	if w == nil {
		return "", errors.New("Add a primary key to this table to change its rows here.")
	}
	return "(" + strings.Join(w, " and ") + ")", nil
}

func (s *Studio) changeRows(c *gin.Context) (result, error) {
	t, err := s.loadTable(c, oid(c.Param("oid")))
	if err != nil {
		return nil, err
	}
	var in struct {
		Op   string
		Keys []map[string]string
		Set  map[string]*string
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		return nil, err
	}
	if in.Op == "truncate" {
		if s.lite != nil {
			return done("All rows were deleted"), s.exec(c, "delete from "+t.Ref())
		}
		return done("All rows were deleted"), s.exec(c, "truncate "+t.Ref())
	}
	var w []string
	for _, k := range in.Keys {
		m, err := t.match(k)
		if err != nil {
			return nil, err
		}
		w = append(w, m)
	}
	if len(w) == 0 {
		return nil, errors.New("No rows were selected.")
	}
	where := " where " + strings.Join(w, " or ")
	switch in.Op {
	case "delete":
		return done(fmt.Sprintf("Deleted %d row(s)", len(w))), s.exec(c, "delete from "+t.Ref()+where)
	case "update":
		q, err := t.assign(in.Set)
		if err != nil {
			return nil, err
		}
		return done("Row updated"), s.exec(c, "update "+t.Ref()+" set "+q+where)
	}
	return nil, errors.New("unknown operation")
}

func (t *editorTable) assign(set map[string]*string) (string, error) {
	var q []string
	for n, v := range set {
		k, err := t.col(n)
		if err != nil {
			return "", err
		}
		x, err := k.value(v)
		if err != nil {
			return "", err
		}
		q = append(q, ident(n)+" = "+x)
	}
	if q == nil {
		return "", errors.New("Nothing was changed.")
	}
	return strings.Join(q, ", "), nil
}

func (k *editorColumn) value(v *string) (string, error) {
	switch {
	case v == nil:
		return "null", nil
	case k.lite != nil:
		return liteValue(k.lite, *v)
	}
	return literal(*v) + "::" + k.Type, nil
}

// ---- insert and edit a row in a side sheet

func (s *Studio) rowForm(c *gin.Context) (*Form, error) {
	t, err := s.loadTable(c, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	cur, edit := map[string]*string{}, c.Query("key") != ""
	f := &Form{Title: "Add new row to " + t.Name, Submit: "Save", Width: "w-full max-w-2xl"}
	if edit {
		var key map[string]string
		if err := json.Unmarshal([]byte(c.Query("key")), &key); err != nil {
			return nil, err
		}
		w, err := t.match(key)
		if err != nil {
			return nil, err
		}
		vals, err := s.rowValues(c, t, w)
		if err != nil {
			return nil, err
		}
		for i, k := range t.Columns {
			cur[k.Name] = vals[i]
		}
		if c.Query("copy") == "" {
			f.Title = "Update row from " + t.Name
		}
	}
	for _, k := range t.Columns {
		if k.Generated != "" {
			continue
		}
		x := Field{Name: "v:" + k.Name, Label: k.Name, Type: "cell", Desc: k.Comment, Note: k.Format, Placeholder: "NULL", Nullable: k.Nullable, ReadOnly: k.Identity == "a"}
		if k.Identity != "" {
			x.Placeholder = "Automatically generated as identity"
		} else if k.Default != "" {
			x.Placeholder = "Default: " + k.Default
		}
		if len(k.Enum) > 0 {
			x.Options = options(k.Enum...)
		} else if k.Format == "bool" {
			x.Options = options("true", "false")
		}
		x.Long = slices.Contains([]string{"text", "varchar", "json", "jsonb", "bytea", "xml"}, k.Format) || strings.HasSuffix(k.Format, "[]")
		if v := cur[k.Name]; v != nil && !(c.Query("copy") != "" && k.PK) {
			x.Value = *v
			if c.Query("copy") != "" {
				x.State = "value"
			}
		}
		f.Fields = append(f.Fields, x)
	}
	return f, nil
}

// rowValues reads one row as text.
func (s *Studio) rowValues(c *gin.Context, t *editorTable, w string) ([]*string, error) {
	if s.lite != nil {
		return s.liteRow(c, t, w)
	}
	var sel []string
	for _, k := range t.Columns {
		sel = append(sel, ident(k.Name)+"::text")
	}
	r, err := s.db.Query(c, "select "+strings.Join(sel, ", ")+" from "+t.Ref()+" where "+w)
	if err != nil {
		return nil, err
	}
	v, err := pgx.CollectExactlyOneRow(r, func(r pgx.CollectableRow) ([]*string, error) {
		v := make([]*string, len(sel))
		d := make([]any, len(sel))
		for i := range v {
			d[i] = &v[i]
		}
		return v, r.Scan(d...)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	return v, err
}

func (s *Studio) saveRow(c *gin.Context) (result, error) {
	t, err := s.loadTable(c, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	if err := c.Request.ParseForm(); err != nil {
		return nil, err
	}
	set := map[string]*string{}
	for _, k := range t.Columns {
		switch c.PostForm("s:" + k.Name) {
		case "value":
			v := c.PostForm("v:" + k.Name)
			set[k.Name] = &v
		case "null":
			set[k.Name] = nil
		}
	}
	if c.Query("key") != "" && c.Query("copy") == "" {
		var key map[string]string
		if err := json.Unmarshal([]byte(c.Query("key")), &key); err != nil {
			return nil, err
		}
		w, err := t.match(key)
		if err != nil {
			return nil, err
		}
		q, err := t.assign(set)
		if err != nil {
			return nil, err
		}
		return done("Row updated"), s.exec(c, "update "+t.Ref()+" set "+q+" where "+w)
	}
	if len(set) == 0 {
		return done("Row added"), s.exec(c, "insert into "+t.Ref()+" default values")
	}
	var n, v []string
	for name, x := range set {
		k, _ := t.col(name)
		q, err := k.value(x)
		if err != nil {
			return nil, err
		}
		n, v = append(n, ident(name)), append(v, q)
	}
	return done("Row added"), s.exec(c, "insert into "+t.Ref()+" ("+strings.Join(n, ", ")+") values ("+strings.Join(v, ", ")+")")
}

// ---- CSV

func (s *Studio) importCSV(c *gin.Context) (result, error) {
	t, err := s.loadTable(c, oid(c.Param("oid")))
	if err != nil {
		return nil, err
	}
	f, err := c.FormFile("file")
	if err != nil {
		return nil, errors.New("Choose a CSV file.")
	}
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	head, err := csv.NewReader(r).Read()
	if err != nil {
		return nil, fmt.Errorf("The first line must hold the column names: %w", err)
	}
	for i, h := range head {
		h = strings.TrimPrefix(h, "\ufeff")
		if _, err := t.col(h); err != nil {
			return nil, err
		}
		head[i] = ident(h)
	}
	if s.lite != nil {
		return s.liteImport(c, t, head, r)
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	conn, err := s.db.Acquire(c)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	tag, err := conn.Conn().PgConn().CopyFrom(c, r, "copy "+t.Ref()+" ("+strings.Join(head, ", ")+") from stdin with (format csv, header)")
	if err != nil {
		return nil, err
	}
	return done(fmt.Sprintf("Imported %d rows", tag.RowsAffected())), nil
}

func (s *Studio) exportCSV(c *gin.Context) {
	t, err := s.loadTable(c, oid(c.Param("oid")))
	if err != nil {
		reply(c, nil, err)
		return
	}
	if s.lite != nil {
		s.liteExport(c, t)
		return
	}
	conn, err := s.db.Acquire(c)
	if err != nil {
		reply(c, nil, err)
		return
	}
	defer conn.Release()
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(t.Name+"_rows.csv"))
	if _, err := conn.Conn().PgConn().CopyTo(c, c.Writer, "copy (select * from "+t.Ref()+") to stdout with (format csv, header)"); err != nil {
		if !c.Writer.Written() {
			c.Writer.Header().Del("Content-Disposition")
			reply(c, nil, err)
			return
		}
		panic(http.ErrAbortHandler) // a cut-off download must not look complete
	}
}

// sqlEditorTables lists the relations of a schema; "open" says why anyone with
// the public key can read or change one of them.
const sqlEditorTables = `select c.oid::int8 as oid, c.relname as name, c.relkind::text as kind,
 case c.relkind when 'v' then 'view' when 'm' then 'materialized view' when 'f' then 'foreign table' else 'table' end as kindname,
 case when n.nspname <> all($2::text[]) or not (has_table_privilege('anon',c.oid,'select,insert,update,delete') or has_table_privilege('authenticated',c.oid,'select,insert,update,delete')) then ''
  when c.relkind in ('r','p') and not c.relrowsecurity then 'This table can be accessed by anyone via the Data API as RLS is disabled'
  when c.relkind='v' and not lower(coalesce(c.reloptions::text,'{}'))::text[] && array['security_invoker=1','security_invoker=true','security_invoker=yes','security_invoker=on'] then 'This view can be accessed via the Data API and bypasses RLS'
  when c.relkind='m' then 'This materialized view can be accessed via the Data API'
  when c.relkind='f' then 'This foreign table can be accessed via the Data API' else '' end as open
 from pg_class c join pg_namespace n on n.oid=c.relnamespace where n.nspname=$1 and c.relkind in ('r','p','v','m','f') order by c.relname`
