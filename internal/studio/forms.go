package studio

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
)

// Form is a side sheet or dialog that the browser loads, fills and posts back.
type Form struct {
	Title, Submit, Action, Width string
	Dialog                       bool
	Fields                       []Field
	Table                        *tableDraft // set for the table and column forms
	User                         row         // the user sheet
}

type Field struct {
	Name, Label, Type, Desc, Value, Placeholder, ShowIf string
	Options                                             []Option
	Values                                              []string
	On, Required, ReadOnly, Wide                        bool
	Rows                                                int
	Note, State                                         string // for a cell: its type, and whether it is set
	Nullable, Long                                      bool
}
type Option struct {
	Value, Label string
	On           bool
}

var separator = Field{Type: "separator"}

func options(v ...string) []Option {
	o := make([]Option, len(v))
	for i, x := range v {
		o[i] = Option{Value: x, Label: x}
	}
	return o
}

type result = gin.H
type form struct {
	open func(c *gin.Context) (*Form, error)
	save func(c *gin.Context) (result, error)
}
type action func(c *gin.Context) (result, error)

func (s *Studio) formRoutes(p *gin.RouterGroup) {
	forms := map[string]form{
		"function": {s.functionForm, s.saveFunction}, "trigger": {s.triggerForm, s.saveTrigger}, "type": {s.typeForm, s.saveType},
		"index": {s.indexForm, s.saveIndex}, "view-index": {open: s.viewIndex}, "view-migration": {open: s.viewMigration},
		"role": {s.roleForm, s.saveRole}, "policy": {s.policyForm, s.savePolicy}, "extension": {s.extensionForm, s.saveExtension},
		"row": {s.rowForm, s.saveRow}, "table": {s.tableForm, s.saveTable}, "column": {s.columnForm, s.saveColumn}, "duplicate-table": {s.duplicateForm, s.duplicateTable},
		"user": {s.userForm, s.createUser}, "invite": {s.inviteForm, s.inviteUser}, "view-user": {open: s.viewUser},
		"bucket": {s.bucketForm, s.saveBucket}, "cron": {s.cronForm, s.saveCron}, "queue": {s.queueForm, s.saveQueue}, "queue-send": {s.sendForm, s.sendMessage},
		"secret": {s.secretForm, s.saveSecret}, "webhook": {s.webhookForm, s.saveWebhook}, "wrapper": {s.wrapperForm, s.saveWrapper}, "wrapper-table": {s.wrapperTableForm, s.saveWrapperTable},
	}
	actions := map[string]action{
		"update-check": s.checkUpdate, "user": s.userAction, "bucket": s.bucketAction, "lint-rule": s.lintRule, "backend": s.backendAction, "reset-statements": s.resetStatements,
		"cron": s.cronAction, "queue": s.queueAction, "drop-secret": s.dropSecret, "drop-wrapper": s.dropWrapper,
		"install": s.installExtension, "drop-function-files": s.deleteFunction,
		"drop-relation": s.dropRelation, "drop-column": s.dropColumn,
		"drop-function": s.dropBy(`select format('drop %s %s', case prokind when 'p' then 'procedure' when 'a' then 'aggregate' else 'function' end, oid::regprocedure) as sql from pg_proc where oid=$1`, "Function deleted"),
		"drop-trigger":  s.dropBy(`select format('drop trigger %I on %s', tgname, tgrelid::regclass) as sql from pg_trigger where oid=$1 and not tgisinternal`, "Trigger deleted"),
		"drop-type":     s.dropBy(`select format('drop type %s', oid::regtype) as sql from pg_type where oid=$1 and typtype='e'`, "Type deleted"),
		"drop-index":    s.dropBy(`select format('drop index %s', indexrelid::regclass) as sql from pg_index where indexrelid=$1`, "Index deleted"),
		"drop-policy":   s.dropBy(`select format('drop policy %I on %s', polname, polrelid::regclass) as sql from pg_policy where oid=$1`, "Policy deleted"),
		"drop-role":     s.dropRole,
		"toggle-trigger": func(c *gin.Context) (result, error) {
			verb := "disable"
			if c.Query("enable") == "1" {
				verb = "enable"
			}
			return s.dropBy(`select format('alter table %s `+verb+` trigger %I', tgrelid::regclass, tgname) as sql from pg_trigger where oid=$1 and not tgisinternal`, "Trigger updated")(c)
		},
		"rls": func(c *gin.Context) (result, error) {
			verb := "disable"
			if c.Query("on") == "1" {
				verb = "enable"
			}
			return s.dropBy(`select format('alter table %s `+verb+` row level security', oid::regclass) as sql from pg_class where oid=$1 and relkind in ('r','p')`, "Row Level Security "+verb+"d")(c)
		},
		"rls-trigger":       func(c *gin.Context) (result, error) { return done("Trigger created"), s.exec(c, sqlRLSTrigger) },
		"publication-event": s.publicationEvent, "publication-table": s.publicationTable,
		"drop-extension": func(c *gin.Context) (result, error) {
			return done("Extension disabled"), s.exec(c, "drop extension "+ident(c.Query("name")))
		},
	}
	if s.lite != nil {
		s.liteForms(forms, actions)
	}
	p.GET("/_/form/:name", func(c *gin.Context) {
		f, ok := forms[c.Param("name")]
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"message": "No such form."})
			return
		}
		v, err := f.open(c)
		if err != nil {
			reply(c, nil, err)
			return
		}
		v.Action = c.Param("name")
		if q := c.Request.URL.RawQuery; q != "" {
			v.Action += "?" + q
		}
		s.fragment(c, "form", v)
	})
	p.POST("/_/form/:name", func(c *gin.Context) {
		f := forms[c.Param("name")]
		if f.save == nil {
			c.JSON(http.StatusNotFound, gin.H{"message": "No such form."})
			return
		}
		r, err := f.save(c)
		reply(c, r, err)
	})
	p.POST("/_/action/:name", func(c *gin.Context) {
		a := actions[c.Param("name")]
		if a == nil {
			c.JSON(http.StatusNotFound, gin.H{"message": "No such action."})
			return
		}
		r, err := a(c)
		reply(c, r, err)
	})
}

func done(msg string) result { return result{"message": msg} }

func reply(c *gin.Context, r result, err error) {
	if errors.Is(err, errNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"message": "It no longer exists. Reload the page."})
	} else if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": message(err)})
	} else {
		c.JSON(http.StatusOK, r)
	}
}

func text(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// dropBy runs the statement that PostgreSQL itself builds for an object id, so
// names are always quoted correctly.
func (s *Studio) dropBy(sql, msg string) action {
	return func(c *gin.Context) (result, error) {
		r, err := s.one(c, sql, oid(c.Query("oid")))
		if err != nil {
			return nil, err
		}
		return done(msg), s.exec(c, r["sql"].(string))
	}
}

func (s *Studio) dropRelation(c *gin.Context) (result, error) {
	t, err := s.relation(c, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	kind := map[any]string{"v": "view", "m": "materialized view", "f": "foreign table"}[t["kind"]]
	if kind == "" {
		kind = "table"
	}
	return done(strings.ToUpper(kind[:1]) + kind[1:] + " deleted"), s.exec(c, "drop "+kind+" "+ident(t["schema"].(string), t["name"].(string))+s.cascade(c))
}

func (s *Studio) cascade(c *gin.Context) string {
	if c.Query("cascade") == "1" && s.lite == nil {
		return " cascade"
	}
	return ""
}

func (s *Studio) dropColumn(c *gin.Context) (result, error) {
	r, err := s.one(c, `select format('alter table %s drop column %I', attrelid::regclass, attname) as sql from pg_attribute where attrelid=$1 and attnum=$2 and attnum>0 and not attisdropped`,
		oid(c.Query("oid")), oid(c.Query("num")))
	if err != nil {
		return nil, err
	}
	return done("Column deleted"), s.exec(c, r["sql"].(string)+s.cascade(c))
}

func (s *Studio) publicationEvent(c *gin.Context) (result, error) {
	p, err := s.one(c, `select pubname as name, pubinsert as insert, pubupdate as update, pubdelete as delete, pubtruncate as truncate from pg_publication where oid=$1`, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	var on []string
	for _, e := range []string{"insert", "update", "delete", "truncate"} {
		v := p[e] == true
		if e == c.Query("event") {
			v = c.Query("on") == "1"
		}
		if v {
			on = append(on, e)
		}
	}
	return done("Publication updated"), s.exec(c, "alter publication "+ident(p["name"].(string))+" set (publish = "+literal(strings.Join(on, ", "))+")")
}

func (s *Studio) publicationTable(c *gin.Context) (result, error) {
	verb := "drop"
	if c.Query("on") == "1" {
		verb = "add"
	}
	r, err := s.one(c, `select format('alter publication %I `+verb+` table %s', p.pubname, c.oid::regclass) as sql from pg_publication p, pg_class c where p.oid=$1 and c.oid=$2`,
		oid(c.Query("oid")), oid(c.Query("table")))
	if err != nil {
		return nil, err
	}
	return done("Publication updated"), s.exec(c, r["sql"].(string))
}

func (s *Studio) schemaOptions(ctx context.Context) ([]Option, error) {
	r, err := s.rows(ctx, `select nspname as v from pg_namespace where nspname !~ '^pg_' and nspname<>'information_schema' order by 1`)
	return column(r), err
}

func column(r []row) []Option {
	o := make([]Option, len(r))
	for i, x := range r {
		o[i] = Option{Value: text(x["v"]), Label: text(x["v"])}
		if l := text(x["l"]); l != "" {
			o[i].Label = l
		}
	}
	return o
}

// ---- functions

func (s *Studio) functionForm(c *gin.Context) (*Form, error) {
	schemas, err := s.schemaOptions(c)
	if err != nil {
		return nil, err
	}
	if id := oid(c.Query("oid")); id != 0 {
		r, err := s.one(c, `select p.proname as name, pg_get_functiondef(p.oid) as def from pg_proc p where p.oid=$1 and p.prokind in ('f','p')`, id)
		if err != nil {
			return nil, err
		}
		return &Form{Title: "Edit '" + r["name"].(string) + "' function", Submit: "Save function", Fields: []Field{
			{Name: "definition", Type: "code", Label: "Definition", Value: r["def"].(string), Rows: 26, Wide: true, Desc: "The statement runs as written."}}}, nil
	}
	langs, err := s.rows(c, `select lanname as v from pg_language where lanname not in ('internal','c') order by lanname<>'plpgsql', 1`)
	if err != nil {
		return nil, err
	}
	return &Form{Title: "Add a new function", Submit: "Create function", Width: "w-full lg:w-1/3 lg:min-w-[600px]", Fields: []Field{
		{Name: "schema", Label: "Schema", Type: "select", Options: schemas, Value: c.DefaultQuery("schema", "public")},
		{Name: "name", Label: "Name of function", Placeholder: "Name of function", Required: true, Desc: "Name will also be used for the function name in postgres"}, separator,
		{Name: "kind", Label: "Type", Type: "select", Value: "function", Options: []Option{{Value: "function", Label: "Function"}, {Value: "procedure", Label: "Stored procedure"}}},
		{Name: "returns", Label: "Return type", ShowIf: "kind=function", Value: "void", Desc: "Any type, for example trigger, integer, setof todos"}, separator,
		{Name: "args", Label: "Arguments", Type: "list", Placeholder: "Add a new argument", Desc: "Name and type, for example: a integer default 0"}, separator,
		{Name: "language", Label: "Language", Type: "select", Options: column(langs), Value: "plpgsql"},
		{Name: "body", Label: "Definition", Type: "code", Wide: true, Value: "BEGIN\n\nEND;"}, separator,
		{Name: "volatility", Label: "Behavior", Type: "select", Value: "volatile", Options: options("volatile", "stable", "immutable"), ShowIf: "kind=function"},
		{Name: "security", Label: "Type of security", Type: "select", Value: "invoker", Options: options("invoker", "definer"),
			Desc: "invoker runs with the rights of the caller, definer with those of the function's owner"}}}, nil
}

func (s *Studio) saveFunction(c *gin.Context) (result, error) {
	if oid(c.Query("oid")) != 0 {
		return done("Function updated"), s.exec(c, c.PostForm("definition"))
	}
	f := c.PostForm
	kind, vol, sec := "function", "volatile", "invoker"
	if f("kind") == "procedure" {
		kind = "procedure"
	}
	if v := f("volatility"); v == "stable" || v == "immutable" {
		vol = v
	}
	if f("security") == "definer" {
		sec = "definer"
	}
	var args []string
	for _, a := range c.PostFormArray("args") {
		if strings.TrimSpace(a) != "" {
			args = append(args, a)
		}
	}
	q := "create " + kind + " " + ident(f("schema"), f("name")) + "(" + strings.Join(args, ", ") + ")"
	if kind == "function" {
		q += " returns " + f("returns")
	}
	q += " language " + ident(f("language"))
	if kind == "function" {
		q += " " + vol
	}
	q += " security " + sec
	if sec == "definer" {
		q += " set search_path = ''"
	}
	return done("Function created"), s.exec(c, q+" as "+dollar(f("body")))
}

// dollar quotes a body with a tag that does not occur in it.
func dollar(b string) string {
	tag := "$$"
	for i := 0; strings.Contains(b, tag); i++ {
		tag = fmt.Sprintf("$f%d$", i)
	}
	return tag + b + tag
}

// ---- triggers

func (s *Studio) triggerForm(c *gin.Context) (*Form, error) {
	tables, err := s.rows(c, `select c.oid::text as v, n.nspname||'.'||c.relname as l from pg_class c join pg_namespace n on n.oid=c.relnamespace where c.relkind in ('r','p','v') and n.nspname=$1 order by 2`, c.DefaultQuery("schema", "public"))
	if err != nil {
		return nil, err
	}
	funcs, err := s.rows(c, `select p.oid::text as v, n.nspname||'.'||p.proname as l from pg_proc p join pg_namespace n on n.oid=p.pronamespace where p.prorettype='trigger'::regtype and n.nspname<>'pg_catalog' order by n.nspname<>'public', 2`)
	if err != nil {
		return nil, err
	}
	return &Form{Title: "Create a new database trigger", Submit: "Create trigger", Fields: []Field{
		{Name: "name", Label: "Name of trigger", Placeholder: "Name of trigger", Required: true, Desc: "Do not use spaces/whitespace"}, separator,
		{Name: "table", Label: "Table", Type: "select", Options: column(tables), Required: true, Desc: "Trigger will watch for changes on this table"},
		{Name: "events", Label: "Events", Type: "checks", Options: options("INSERT", "UPDATE", "DELETE"), Desc: "These are the events that are watched by the trigger"},
		{Name: "timing", Label: "Trigger type", Type: "select", Value: "AFTER", Options: []Option{{Value: "AFTER", Label: "After the event"}, {Value: "BEFORE", Label: "Before the event"}, {Value: "INSTEAD OF", Label: "Instead of the event (views)"}}, Desc: "Determines when your trigger fires"},
		{Name: "orientation", Label: "Orientation", Type: "select", Value: "ROW", Options: []Option{{Value: "ROW", Label: "Row"}, {Value: "STATEMENT", Label: "Statement"}}, Desc: "Whether the trigger fires for each processed row or once for each statement"}, separator,
		{Name: "function", Label: "Function to trigger", Type: "select", Options: column(funcs), Required: true, Desc: "Functions that return trigger"}}}, nil
}

func pick(v string, allowed ...string) (string, error) {
	if slices.Contains(allowed, v) {
		return v, nil
	}
	return "", fmt.Errorf("%q is not a valid choice", v)
}

func (s *Studio) saveTrigger(c *gin.Context) (result, error) {
	ev := c.PostFormArray("events")
	if len(ev) == 0 {
		return nil, errors.New("Select at least one event.")
	}
	for _, e := range ev {
		if _, err := pick(e, "INSERT", "UPDATE", "DELETE"); err != nil {
			return nil, err
		}
	}
	t, err := pick(c.PostForm("timing"), "AFTER", "BEFORE", "INSTEAD OF")
	if err != nil {
		return nil, err
	}
	o, err := pick(c.PostForm("orientation"), "ROW", "STATEMENT")
	if err != nil {
		return nil, err
	}
	r, err := s.one(c, `select $1::oid::regclass::text as t, n.nspname as s, p.proname as f from pg_proc p join pg_namespace n on n.oid=p.pronamespace where p.oid=$2`, oid(c.PostForm("table")), oid(c.PostForm("function")))
	if err != nil {
		return nil, err
	}
	return done("Trigger created"), s.exec(c, fmt.Sprintf("create trigger %s %s %s on %s for each %s execute function %s()",
		ident(c.PostForm("name")), t, strings.Join(ev, " or "), r["t"], o, ident(r["s"].(string), r["f"].(string))))
}

// ---- enumerated types

func (s *Studio) loadType(c *gin.Context) (row, error) {
	return s.one(c, `select n.nspname as schema, t.typname as name, coalesce(obj_description(t.oid,'pg_type'),'') as comment, array(select enumlabel::text from pg_enum where enumtypid=t.oid order by enumsortorder) as values
 from pg_type t join pg_namespace n on n.oid=t.typnamespace where t.oid=$1 and t.typtype='e'`, oid(c.Query("oid")))
}

func (s *Studio) typeForm(c *gin.Context) (*Form, error) {
	f := &Form{Title: "Create a new enumerated type", Submit: "Create type", Width: "w-full max-w-md", Fields: []Field{
		{Name: "name", Label: "Name", Required: true, Wide: true}, {Name: "comment", Label: "Description", Placeholder: "Optional", Wide: true},
		{Type: "note", Label: "After creation, values cannot be deleted or sorted. You will need to delete and recreate the enumerated type with the updated values instead."},
		{Name: "values", Label: "Values", Type: "list", Values: []string{""}, Wide: true}}}
	if c.Query("oid") == "" {
		return f, nil
	}
	t, err := s.loadType(c)
	if err != nil {
		return nil, err
	}
	f.Title, f.Submit = "Update type \""+t["name"].(string)+"\"", "Update type"
	f.Fields[0].Value, f.Fields[1].Value = t["name"].(string), t["comment"].(string)
	f.Fields[3] = Field{Name: "old", Label: "Existing values", Type: "list", Values: strs(t["values"]), Wide: true}
	f.Fields = append(f.Fields, Field{Name: "values", Label: "New values", Type: "list", Wide: true})
	return f, nil
}

func (s *Studio) saveType(c *gin.Context) (result, error) {
	name, comment := c.PostForm("name"), "null"
	if v := c.PostForm("comment"); v != "" {
		comment = literal(v)
	}
	var values []string
	for _, v := range c.PostFormArray("values") {
		if v != "" {
			values = append(values, literal(v))
		}
	}
	if c.Query("oid") == "" {
		if len(values) == 0 {
			return nil, errors.New("Add at least one value.")
		}
		n := ident(c.DefaultQuery("schema", "public"), name)
		return done("Type created"), s.exec(c, "create type "+n+" as enum ("+strings.Join(values, ", ")+"); comment on type "+n+" is "+comment)
	}
	t, err := s.loadType(c)
	if err != nil {
		return nil, err
	}
	schema, prev := t["schema"].(string), t["name"].(string)
	n, q := ident(schema, prev), ""
	old, kept := strs(t["values"]), c.PostFormArray("old")
	if len(old) != len(kept) {
		return nil, errors.New("Values of an existing type cannot be removed.")
	}
	for i, v := range old {
		if kept[i] != v {
			q += "alter type " + n + " rename value " + literal(v) + " to " + literal(kept[i]) + ";"
		}
	}
	for _, v := range values {
		q += "alter type " + n + " add value " + v + ";"
	}
	if name != prev {
		q += "alter type " + n + " rename to " + ident(name) + ";"
		n = ident(schema, name)
	}
	return done("Type updated"), s.exec(c, q+"comment on type "+n+" is "+comment)
}

// ---- indexes and migrations

func (s *Studio) indexForm(c *gin.Context) (*Form, error) {
	schema := c.DefaultQuery("schema", "public")
	r, err := s.rows(c, `select c.oid::text||'.'||a.attnum as v, c.relname||' → '||a.attname as l from pg_class c join pg_attribute a on a.attrelid=c.oid
 where c.relkind in ('r','p','m') and c.relnamespace=$1::text::regnamespace and a.attnum>0 and not a.attisdropped order by c.relname,a.attnum`, ident(schema))
	if err != nil {
		return nil, err
	}
	return &Form{Title: "Create new index", Submit: "Create index", Fields: []Field{
		{Name: "columns", Label: "Columns in \"" + schema + "\"", Type: "checks", Options: column(r), Desc: "Choose up to 32 columns of one table"}, separator,
		{Name: "method", Label: "Index type", Type: "select", Value: "btree", Options: options("btree", "hash", "gist", "spgist", "gin", "brin")}}}, nil
}

func (s *Studio) saveIndex(c *gin.Context) (result, error) {
	m, err := pick(c.PostForm("method"), "btree", "hash", "gist", "spgist", "gin", "brin")
	if err != nil {
		return nil, err
	}
	table, cols := "", []string{}
	for _, v := range c.PostFormArray("columns") {
		t, n, _ := strings.Cut(v, ".")
		if table != "" && t != table {
			return nil, errors.New("Choose columns of one table only.")
		}
		table = t
		r, err := s.one(c, `select quote_ident(attname) as n from pg_attribute where attrelid=$1 and attnum=$2`, oid(t), oid(n))
		if err != nil {
			return nil, err
		}
		cols = append(cols, r["n"].(string))
	}
	if table == "" {
		return nil, errors.New("Choose at least one column.")
	}
	r, err := s.one(c, `select $1::oid::regclass::text as t`, oid(table))
	if err != nil {
		return nil, err
	}
	return done("Index created"), s.exec(c, "create index on "+r["t"].(string)+" using "+m+" ("+strings.Join(cols, ", ")+")")
}

func (s *Studio) viewIndex(c *gin.Context) (*Form, error) {
	r, err := s.one(c, `select indexrelid::regclass::text as n, pg_get_indexdef(indexrelid) as def from pg_index where indexrelid=$1`, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	return &Form{Title: "Index: " + r["n"].(string), Fields: []Field{{Name: "def", Type: "code", Label: "Definition", Value: r["def"].(string), ReadOnly: true, Wide: true}}}, nil
}

func (s *Studio) viewMigration(c *gin.Context) (*Form, error) {
	r, err := s.one(c, `select version, coalesce(array_to_string(statements, E';\n\n'),'') as def from supabase_migrations.schema_migrations where version=$1`, c.Query("version"))
	if err != nil {
		return nil, err
	}
	return &Form{Title: "Migration " + r["version"].(string), Fields: []Field{{Name: "def", Type: "code", Label: "SQL", Value: r["def"].(string), ReadOnly: true, Wide: true, Rows: 28}}}, nil
}

// ---- roles

func (s *Studio) roleForm(c *gin.Context) (*Form, error) {
	r := row{}
	f := &Form{Title: "Create a new role", Submit: "Save", Width: "w-full max-w-2xl"}
	if id := oid(c.Query("oid")); id != 0 {
		var err error
		if r, err = s.one(c, `select rolname as name, rolcanlogin as login, rolcreaterole as createrole, rolcreatedb as createdb, rolbypassrls as bypassrls, rolreplication as replication from pg_roles where oid=$1`, id); err != nil {
			return nil, err
		}
		f.Title = "Edit role \"" + r["name"].(string) + "\""
	}
	f.Fields = []Field{{Name: "name", Label: "Name", Value: text(r["name"]), Required: true}, separator}
	for _, p := range rolePrivileges[:5] {
		f.Fields = append(f.Fields, Field{Name: p.key, Label: p.label, Type: "switch", On: r[p.key] == true})
	}
	return f, nil
}

func (s *Studio) saveRole(c *gin.Context) (result, error) {
	name := ident(c.PostForm("name"))
	opts := ""
	for _, p := range rolePrivileges[:5] {
		if c.PostForm(p.key) == "true" {
			opts += " " + p.on
		} else {
			opts += " " + p.off
		}
	}
	if c.Query("oid") == "" {
		return done("Role created"), s.exec(c, "create role "+name+" with"+opts)
	}
	old, err := s.customRole(c)
	if err != nil {
		return nil, err
	}
	q := ""
	if ident(old) != name {
		q = "alter role " + ident(old) + " rename to " + name + ";"
	}
	return done("Role updated"), s.exec(c, q+"alter role "+name+" with"+opts)
}

func (s *Studio) customRole(c *gin.Context) (string, error) {
	r, err := s.one(c, `select rolname as name from pg_roles where oid=$1`, oid(c.Query("oid")))
	if err != nil {
		return "", err
	}
	n := r["name"].(string)
	if systemRoles[n] || n == "postgres" || strings.HasPrefix(n, "pg_") {
		return "", errors.New("This role is managed by GoatBase and cannot be changed.")
	}
	return n, nil
}

func (s *Studio) dropRole(c *gin.Context) (result, error) {
	n, err := s.customRole(c)
	if err != nil {
		return nil, err
	}
	return done("Role deleted"), s.exec(c, "drop role "+ident(n))
}

// ---- policies

func (s *Studio) policyForm(c *gin.Context) (*Form, error) {
	r := row{"permissive": true, "command": "SELECT", "using": c.Query("start"), "check": c.Query("start")}
	f := &Form{Title: "Create a new Row Level Security policy", Submit: "Save policy", Width: "w-full lg:w-1/2 lg:min-w-[600px]"}
	table := oid(c.Query("table"))
	if id := oid(c.Query("oid")); id != 0 {
		var err error
		if r, err = s.policy(c, id); err != nil {
			return nil, err
		}
		f.Title, table = "Update policy", uint32(r["table"].(int64))
	}
	t, err := s.relation(c, table)
	if err != nil {
		return nil, err
	}
	var roles []row
	if s.lite != nil {
		roles = []row{{"v": "anon"}, {"v": "authenticated"}, {"v": "service_role"}}
	} else if roles, err = s.rows(c, `select rolname as v from pg_roles where rolname !~ '^pg_' order by rolname not in ('anon','authenticated','service_role'), 1`); err != nil {
		return nil, err
	}
	ro := append([]Option{{Value: "public", Label: "public (everyone)"}}, column(roles)...)
	cur := strs(r["roles"])
	for i := range ro {
		ro[i].On = slices.Contains(cur, ro[i].Value)
	}
	behavior := "permissive"
	if r["permissive"] == false {
		behavior = "restrictive"
	}
	edit := c.Query("oid") != ""
	f.Fields = []Field{
		{Name: "name", Label: "Policy Name", Placeholder: "Provide a name for your policy", Required: true, Value: text(r["name"])},
		{Name: "on", Label: "Table", Value: t["schema"].(string) + "." + t["name"].(string), ReadOnly: true},
		{Name: "behavior", Label: "Policy Behavior", Type: "select", Options: options("permissive", "restrictive"), Value: behavior},
		{Name: "command", Label: "Policy Command", Type: "select", Options: options("SELECT", "INSERT", "UPDATE", "DELETE", "ALL"), Value: r["command"].(string)},
		{Name: "roles", Label: "Target Roles", Type: "checks", Options: ro, Desc: "Defaults to all (public) roles if none selected"}, separator,
		{Name: "using", Label: "Using expression", Type: "code", Wide: true, Rows: 5, Value: r["using"].(string), Placeholder: "(select auth.uid()) = user_id", ShowIf: "command=SELECT|UPDATE|DELETE|ALL"},
		{Name: "check", Label: "With check expression", Type: "code", Wide: true, Rows: 5, Value: r["check"].(string), Placeholder: "(select auth.uid()) = user_id", ShowIf: "command=INSERT|UPDATE|ALL"}}
	if edit && s.lite == nil { // PostgreSQL cannot alter these two
		f.Fields[2] = Field{Name: "behavior", Label: "Policy Behavior", Value: behavior, ReadOnly: true}
		f.Fields[3] = Field{Name: "command", Label: "Policy Command", Value: r["command"].(string), ReadOnly: true}
	}
	return f, nil
}

// policy finds one policy by its id.
func (s *Studio) policy(c *gin.Context, id uint32) (row, error) {
	if s.lite == nil {
		return s.one(c, sqlPolicies+" where p.oid=$1", id)
	}
	p, err := s.liteFindPolicy(c)
	if err != nil {
		return nil, err
	}
	return litePolicy(*p), nil
}

func (s *Studio) savePolicy(c *gin.Context) (result, error) {
	cmd, err := pick(c.PostForm("command"), "SELECT", "INSERT", "UPDATE", "DELETE", "ALL")
	if err != nil {
		return nil, err
	}
	var to []string
	for _, r := range c.PostFormArray("roles") {
		if r == "public" {
			to = []string{"public"}
			break
		}
		to = append(to, ident(r))
	}
	if to == nil {
		to = []string{"public"}
	}
	q, name := " to "+strings.Join(to, ", "), ident(c.PostForm("name"))
	if v := strings.TrimSpace(c.PostForm("using")); v != "" && cmd != "INSERT" {
		q += " using (" + v + "\n)"
	}
	if v := strings.TrimSpace(c.PostForm("check")); v != "" && (cmd == "INSERT" || cmd == "UPDATE" || cmd == "ALL") {
		q += " with check (" + v + "\n)"
	}
	if c.Query("oid") == "" {
		t, err := s.relation(c, oid(c.Query("table")))
		if err != nil {
			return nil, err
		}
		b, err := pick(c.PostForm("behavior"), "permissive", "restrictive")
		if err != nil {
			return nil, err
		}
		return done("Policy created"), s.exec(c, "create policy "+name+" on "+ident(t["schema"].(string), t["name"].(string))+" as "+b+" for "+cmd+q)
	}
	if s.lite != nil {
		return s.liteAlterPolicy(c, name, cmd, q)
	}
	r, err := s.one(c, `select polname as name, polrelid::regclass::text as t from pg_policy where oid=$1`, oid(c.Query("oid")))
	if err != nil {
		return nil, err
	}
	on := " on " + r["t"].(string)
	sql := "alter policy " + ident(r["name"].(string)) + on + q
	if ident(r["name"].(string)) != name {
		sql += "; alter policy " + ident(r["name"].(string)) + on + " rename to " + name
	}
	return done("Policy updated"), s.exec(c, sql)
}

// ---- extensions

func (s *Studio) extensionForm(c *gin.Context) (*Form, error) {
	n := c.Query("name")
	r, err := s.one(c, `select v.schema, coalesce(v.requires::text[],'{}') as requires from pg_available_extension_versions v join pg_available_extensions e on e.name=v.name and e.default_version=v.version where v.name=$1`, n)
	if err != nil {
		return nil, err
	}
	f := &Form{Title: "Enable " + n, Submit: "Enable extension", Dialog: true}
	if fixed := text(r["schema"]); fixed != "" {
		f.Fields = append(f.Fields, Field{Name: "schema", Label: "Schema", Value: fixed, ReadOnly: true, Desc: "This extension uses a schema of its own."})
	} else {
		o, err := s.schemaOptions(c)
		if err != nil {
			return nil, err
		}
		f.Fields = append(f.Fields, Field{Name: "schema", Label: "Select a schema to enable the extension for", Type: "select", Options: o, Value: "extensions", Wide: true})
	}
	if q := strs(r["requires"]); len(q) > 0 {
		f.Fields = append(f.Fields, Field{Type: "note", Label: "Also enables: " + strings.Join(q, ", ")})
	}
	return f, nil
}

func (s *Studio) saveExtension(c *gin.Context) (result, error) {
	schema, n := ident(c.PostForm("schema")), ident(c.Query("name"))
	return done("Extension enabled"), s.exec(c, "create schema if not exists "+schema+"; create extension "+n+" with schema "+schema+" cascade")
}

const sqlRLSTrigger = `create or replace function public.rls_auto_enable() returns event_trigger language plpgsql security definer set search_path = pg_catalog as $$
declare cmd record;
begin
  for cmd in select * from pg_event_trigger_ddl_commands() where command_tag in ('CREATE TABLE','CREATE TABLE AS','SELECT INTO') and object_type in ('table','partitioned table') loop
    if cmd.schema_name = 'public' then
      execute format('alter table if exists %s enable row level security', cmd.object_identity);
    end if;
  end loop;
end $$;
revoke execute on function public.rls_auto_enable() from public, anon, authenticated;
drop event trigger if exists ensure_rls;
create event trigger ensure_rls on ddl_command_end when tag in ('CREATE TABLE','CREATE TABLE AS','SELECT INTO') execute function public.rls_auto_enable()`
