package studio

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
)

// tableDraft is what the table and column sheets edit.
type tableDraft struct {
	Oid           int64
	Schema, Name  string
	Comment       string
	RLS, Realtime bool
	Single        bool // one column of an existing table
	Lite          bool // without the options that SQLite does not have
	Columns       []draftColumn
	Blank         draftColumn
	Types, Refs   []Option
}
type draftColumn struct {
	I int
	editorColumn
	Array     bool
	BaseType  string
	Ref       string
	OnDelete  string
	OldRef    string
	OldUnique bool
}

var baseTypes = []string{"int2", "int4", "int8", "float4", "float8", "numeric", "json", "jsonb", "text", "varchar", "uuid", "date", "time", "timetz", "timestamp", "timestamptz", "bool", "bytea"}

func draft(i int, k editorColumn) draftColumn {
	d := draftColumn{I: i, editorColumn: k, OldUnique: k.Unique}
	d.BaseType, d.Array = strings.TrimSuffix(k.Type, "[]"), strings.HasSuffix(k.Type, "[]")
	if f := strings.TrimSuffix(k.Format, "[]"); slices.Contains(baseTypes, f) && !strings.Contains(k.Type, "(") {
		d.BaseType = f
	}
	if k.RefOid != 0 {
		d.Ref = fmt.Sprintf("%d.%s", k.RefOid, k.RefColumn)
		d.OldRef = d.Ref
	}
	return d
}

func (s *Studio) draftOptions(c *gin.Context, d *tableDraft) error {
	d.Blank = draftColumn{I: -1, BaseType: "", editorColumn: editorColumn{Nullable: true}}
	if s.lite != nil {
		s.liteOptions(d)
		return nil
	}
	d.Types = options(baseTypes...)
	enums, err := s.rows(c, `select format_type(t.oid,null) as v from pg_type t join pg_namespace n on n.oid=t.typnamespace where t.typtype='e' and `+userSchemas+` order by 1`)
	if err != nil {
		return err
	}
	d.Types = append(d.Types, column(enums)...)
	for i := range d.Columns {
		b := d.Columns[i].BaseType
		if b != "" && !slices.ContainsFunc(d.Types, func(o Option) bool { return o.Value == b }) {
			d.Types = append(d.Types, Option{Value: b, Label: b})
		}
	}
	refs, err := s.rows(c, `select distinct c.oid::text||'.'||a.attname as v, n.nspname||'.'||c.relname||'.'||a.attname as l from pg_constraint k join pg_class c on c.oid=k.conrelid
 join pg_namespace n on n.oid=c.relnamespace join pg_attribute a on a.attrelid=c.oid and a.attnum=k.conkey[1]
 where k.contype in ('p','u') and cardinality(k.conkey)=1 and (n.nspname='auth' and c.relname='users' or `+userSchemas+`) order by 2`)
	d.Refs = append([]Option{{Label: "No foreign key"}}, column(refs)...)
	return err
}

func (s *Studio) tableForm(c *gin.Context) (*Form, error) {
	d := &tableDraft{Schema: c.DefaultQuery("schema", "public"), RLS: true}
	f := &Form{Title: "Create a new table under " + d.Schema, Submit: "Save", Width: "w-full max-w-4xl", Table: d}
	if id := oid(c.Query("oid")); id != 0 {
		t, err := s.loadTable(c, id)
		if err != nil {
			return nil, err
		}
		r := row{"comment": "", "rt": true}
		if s.lite == nil {
			r, err = s.one(c, `select coalesce(obj_description($1::oid,'pg_class'),'') as comment, exists(select 1 from pg_publication_rel r join pg_publication p on p.oid=r.prpubid where r.prrelid=$1 and p.pubname='supabase_realtime') as rt`, id)
		}
		if err != nil {
			return nil, err
		}
		d.Oid, d.Schema, d.Name, d.RLS, d.Comment, d.Realtime = t.Oid, t.Schema, t.Name, t.RLS, r["comment"].(string), r["rt"].(bool)
		for i, k := range t.Columns {
			d.Columns = append(d.Columns, draft(i, k))
		}
		f.Title = "Update table " + t.Name
	} else {
		d.Columns = []draftColumn{
			{I: 0, BaseType: "int8", editorColumn: editorColumn{Name: "id", PK: true, Identity: "d"}},
			{I: 1, BaseType: "timestamptz", editorColumn: editorColumn{Name: "created_at", Default: "now()"}}}
	}
	return f, s.draftOptions(c, d)
}

func (s *Studio) columnForm(c *gin.Context) (*Form, error) {
	t, err := s.loadTable(c, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	d := &tableDraft{Oid: t.Oid, Schema: t.Schema, Name: t.Name, Single: true}
	f := &Form{Title: "Add new column to " + t.Name, Submit: "Save", Width: "w-full max-w-4xl", Table: d}
	if n := oid(c.Query("num")); n != 0 {
		for _, k := range t.Columns {
			if k.Num == int(n) {
				d.Columns = []draftColumn{draft(0, k)}
				f.Title = "Update column " + k.Name + " from " + t.Name
			}
		}
		if d.Columns == nil {
			return nil, errNotFound
		}
	} else {
		d.Columns = []draftColumn{{editorColumn: editorColumn{Nullable: true}}}
	}
	return f, s.draftOptions(c, d)
}

// readColumns takes the posted columns; "cols" holds their numbers in order.
func readColumns(c *gin.Context) ([]draftColumn, error) {
	var out []draftColumn
	for _, i := range c.PostFormArray("cols") {
		f := func(k string) string { return c.PostForm("c" + i + "." + k) }
		on := func(k string) bool { return f(k) != "" }
		k := draftColumn{BaseType: f("type"), Array: on("array"), Ref: f("ref"), OnDelete: f("ondelete"),
			editorColumn: editorColumn{Num: int(oid(f("num"))), Name: f("name"), Default: strings.TrimSpace(f("default")), Nullable: on("null"), PK: on("pk"), Unique: on("unique"), Comment: f("comment")}}
		if on("identity") {
			k.Identity = "d"
		}
		if strings.TrimSpace(k.Name) == "" {
			return nil, errors.New("Every column needs a name.")
		}
		if !typeName.MatchString(k.BaseType) {
			return nil, fmt.Errorf("Choose a type for column %q.", k.Name)
		}
		k.Type = k.BaseType
		if k.Array {
			k.Type += "[]"
		}
		out = append(out, k)
	}
	return out, nil
}

var (
	typeName = regexp.MustCompile(`^("[^"]+"|[A-Za-z_][\w ]*)(\."[^"]+"|\.[A-Za-z_]\w*)?(\(\d+(,\s*\d+)?\))?( with(out)? time zone)?$`)
	// An expression stays as it is; anything else is a plain value to quote.
	expression = regexp.MustCompile(`(?is)^(\(.*\)|[\w".]+\(.*\)|-?\d+(\.\d+)?|true|false|null|current_\w+|.*::[\w ."\[\]]+)$`)
)

func defaultSQL(v string) string {
	if expression.MatchString(v) {
		return v
	}
	return literal(v)
}

func (k *draftColumn) define() string {
	q := ident(k.Name) + " " + k.Type
	if k.Identity != "" {
		q += " generated by default as identity"
	} else if k.Default != "" {
		q += " default " + defaultSQL(k.Default)
	}
	if !k.Nullable && !k.PK {
		q += " not null"
	}
	if k.Unique && !k.PK {
		q += " unique"
	}
	return q
}

func (s *Studio) foreignKey(c *gin.Context, table string, k *draftColumn) (string, error) {
	id, col, ok := strings.Cut(k.Ref, ".")
	if !ok {
		return "", errors.New("Choose the column that the foreign key points to.")
	}
	r, err := s.one(c, `select $1::oid::regclass::text as t`, oid(id))
	if err != nil {
		return "", err
	}
	act := ""
	if k.OnDelete != "" {
		a, err := pick(k.OnDelete, "cascade", "set null", "set default", "restrict")
		if err != nil {
			return "", err
		}
		act = " on delete " + a
	}
	return "alter table " + table + " add foreign key (" + ident(k.Name) + ") references " + r["t"].(string) + " (" + ident(col) + ")" + act + ";", nil
}

func primaryKey(cols []draftColumn) string {
	var pk []string
	for _, k := range cols {
		if k.PK {
			pk = append(pk, ident(k.Name))
		}
	}
	return strings.Join(pk, ", ")
}

func (s *Studio) saveTable(c *gin.Context) (result, error) {
	cols, err := readColumns(c)
	if err != nil {
		return nil, err
	}
	name, comment := c.PostForm("name"), "null"
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("The table needs a name.")
	}
	if v := c.PostForm("comment"); v != "" {
		comment = literal(v)
	}
	rls, rt := c.PostForm("rls") != "", c.PostForm("realtime") != ""
	var q string
	var t *editorTable
	schema := c.DefaultQuery("schema", "public")
	if id := oid(c.Query("oid")); id == 0 {
		var defs []string
		for i := range cols {
			defs = append(defs, "  "+cols[i].define())
		}
		if pk := primaryKey(cols); pk != "" {
			defs = append(defs, "  primary key ("+pk+")")
		}
		n := ident(schema, name)
		q = "create table " + n + " (\n" + strings.Join(defs, ",\n") + "\n);"
		for i := range cols {
			if cols[i].Ref != "" {
				fk, err := s.foreignKey(c, n, &cols[i])
				if err != nil {
					return nil, err
				}
				q += fk
			}
			if cols[i].Comment != "" {
				q += "comment on column " + n + "." + ident(cols[i].Name) + " is " + literal(cols[i].Comment) + ";"
			}
		}
		if rls {
			q += "alter table " + n + " enable row level security;"
		}
		if rt {
			q += "alter publication supabase_realtime add table " + n + ";"
		}
		q += "comment on table " + n + " is " + comment
		if err := s.exec(c, q); err != nil {
			return nil, err
		}
		r, err := s.one(c, `select $1::text::regclass::oid::int8 as oid`, n)
		if err != nil {
			return nil, err
		}
		return result{"message": "Table " + name + " created", "redirect": fmt.Sprintf("%s/editor/%d", base, r["oid"])}, nil
	} else if t, err = s.loadTable(c, id); err != nil {
		return nil, err
	}
	alter, err := s.alterColumns(c, t, cols, true)
	if err != nil {
		return nil, err
	}
	q, n := alter, t.Ref()
	if rls != t.RLS {
		q += "alter table " + n + map[bool]string{true: " enable", false: " disable"}[rls] + " row level security;"
	}
	r, err := s.one(c, `select exists(select 1 from pg_publication_rel r join pg_publication p on p.oid=r.prpubid where r.prrelid=$1 and p.pubname='supabase_realtime') as rt`, t.Oid)
	if err != nil {
		return nil, err
	}
	if rt != r["rt"].(bool) {
		q += "alter publication supabase_realtime " + map[bool]string{true: "add", false: "drop"}[rt] + " table " + n + ";"
	}
	q += "comment on table " + n + " is " + comment + ";"
	if name != t.Name {
		q += "alter table " + n + " rename to " + ident(name)
	}
	return done("Table updated"), s.exec(c, q)
}

func (s *Studio) saveColumn(c *gin.Context) (result, error) {
	t, err := s.loadTable(c, oid(c.Query("oid")))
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
	q, err := s.alterColumns(c, t, cols, false)
	if err != nil {
		return nil, err
	}
	if q == "" {
		return done("Nothing was changed"), nil
	}
	return done("Column saved"), s.exec(c, q)
}

// alterColumns compares the posted columns with the table. With all set, a
// column that is missing from the form is dropped.
func (s *Studio) alterColumns(c *gin.Context, t *editorTable, cols []draftColumn, all bool) (string, error) {
	n, q := t.Ref(), ""
	alter := func(format string, a ...any) { q += "alter table " + n + " " + fmt.Sprintf(format, a...) + ";" }
	old := map[int]draftColumn{}
	var was []draftColumn
	for i, k := range t.Columns {
		old[k.Num] = draft(i, k)
		was = append(was, old[k.Num])
	}
	now := slices.Clone(cols)
	if !all {
		now = slices.Clone(was)
		if i := slices.IndexFunc(now, func(k draftColumn) bool { return k.Num == cols[0].Num }); i >= 0 {
			now[i] = cols[0]
		} else {
			now = append(now, cols[0])
		}
	}
	pkChanged := keyNums(was) != keyNums(now)
	if pkChanged && primaryKey(was) != "" {
		r, err := s.one(c, `select conname as n from pg_constraint where conrelid=$1 and contype='p'`, t.Oid)
		if err != nil {
			return "", err
		}
		alter("drop constraint %s", ident(r["n"].(string)))
	}
	if all {
		for _, o := range was {
			if !slices.ContainsFunc(cols, func(k draftColumn) bool { return k.Num == o.Num }) {
				alter("drop column %s", ident(o.Name))
			}
		}
	}
	for i := range cols {
		k := &cols[i]
		o, exists := old[k.Num]
		if !exists {
			alter("add column %s", k.define())
		} else {
			on := ident(o.Name)
			if k.Type != o.BaseType+map[bool]string{true: "[]"}[o.Array] {
				alter("alter column %s type %s using %s::%s", on, k.Type, on, k.Type)
			}
			if o.Generated == "" {
				if (k.Identity != "") != (o.Identity != "") {
					if k.Identity != "" {
						if o.Default != "" {
							alter("alter column %s drop default", on)
							o.Default, k.Default = "", ""
						}
						alter("alter column %s set not null, alter column %s add generated by default as identity", on, on)
						k.Nullable, o.Nullable = false, false
					} else {
						alter("alter column %s drop identity", on)
					}
				}
				if k.Default != o.Default && k.Identity == "" {
					if k.Default == "" {
						alter("alter column %s drop default", on)
					} else {
						alter("alter column %s set default %s", on, defaultSQL(k.Default))
					}
				}
			}
			if k.Nullable != o.Nullable && !k.PK {
				alter("alter column %s %s not null", on, map[bool]string{true: "drop", false: "set"}[k.Nullable])
			}
			if k.Unique != o.OldUnique {
				if k.Unique {
					alter("add unique (%s)", on)
				} else if err := s.dropConstraint(c, t, o.Num, "u", alter); err != nil {
					return "", err
				}
			}
			if o.OldRef != "" && k.Ref != o.OldRef {
				if err := s.dropConstraint(c, t, o.Num, "f", alter); err != nil {
					return "", err
				}
			}
			if k.Name != o.Name {
				alter("rename column %s to %s", on, ident(k.Name))
			}
		}
		if k.Ref != "" && k.Ref != o.OldRef {
			fk, err := s.foreignKey(c, n, k)
			if err != nil {
				return "", err
			}
			q += fk
		}
		if k.Comment != o.Comment {
			v := "null"
			if k.Comment != "" {
				v = literal(k.Comment)
			}
			q += "comment on column " + n + "." + ident(k.Name) + " is " + v + ";"
		}
	}
	if pk := primaryKey(now); pkChanged && pk != "" {
		alter("add primary key (%s)", pk)
	}
	return q, nil
}

func keyNums(cols []draftColumn) string {
	var n []int
	for _, k := range cols {
		if k.PK {
			if n = append(n, k.Num); k.Num == 0 {
				return "new" // a new column joins the key
			}
		}
	}
	slices.Sort(n)
	return fmt.Sprint(n)
}

func (s *Studio) dropConstraint(c *gin.Context, t *editorTable, num int, kind string, alter func(string, ...any)) error {
	r, err := s.rows(c, `select conname as n from pg_constraint where conrelid=$1 and contype::text=$2 and conkey=array[$3::int2]`, t.Oid, kind, num)
	for _, x := range r {
		alter("drop constraint %s", ident(x["n"].(string)))
	}
	return err
}

func (s *Studio) duplicateForm(c *gin.Context) (*Form, error) {
	t, err := s.loadTable(c, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	return &Form{Title: "Duplicate table " + t.Name, Submit: "Duplicate table", Dialog: true, Fields: []Field{
		{Name: "name", Label: "Name", Value: t.Name + "_duplicate", Required: true},
		{Name: "data", Label: "Duplicate table entries", Type: "switch", Desc: "This will copy all the data in the table into the new table"}}}, nil
}

func (s *Studio) duplicateTable(c *gin.Context) (result, error) {
	t, err := s.loadTable(c, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	n := ident(t.Schema, c.PostForm("name"))
	q := "create table " + n + " (like " + t.Ref() + " including all);"
	if t.RLS {
		q += "alter table " + n + " enable row level security;"
	}
	if c.PostForm("data") != "" {
		var cols []string
		for _, k := range t.Columns {
			if k.Generated == "" {
				cols = append(cols, ident(k.Name))
			}
		}
		l := strings.Join(cols, ", ")
		q += "insert into " + n + " (" + l + ") overriding system value select " + l + " from " + t.Ref() + ";"
		for _, k := range t.Columns {
			if k.Identity != "" {
				q += fmt.Sprintf("select setval(pg_get_serial_sequence(%s, %s), coalesce((select max(%s) from %s), 0) + 1, false);", literal(n), literal(k.Name), ident(k.Name), n)
			}
		}
	}
	return done("Table duplicated"), s.exec(c, q)
}
