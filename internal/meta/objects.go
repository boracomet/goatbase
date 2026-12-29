package meta

import "strings"

var (
	indexes      = resource{"index", from("indexes")}
	policies     = resource{"policy", from("policies")}
	publications = resource{"publication", from("publications")}
	triggers     = resource{"trigger", from("triggers")}
	extensions   = resource{"extension", from("extensions")}
)

func listAll(file string) func(*request) (any, error) {
	return func(q *request) (any, error) { return from(file)(q, q.page(args{})) }
}

func listInSchemas(file string) func(*request) (any, error) {
	return func(q *request) (any, error) { return from(file)(q, q.page(args{Schema: q.schemas()})) }
}

func listTypes(q *request) (any, error) {
	return from("types")(q, q.page(args{Schema: q.schemas(), ArrayTypes: q.params.get("include_array_types") == "true"}))
}

func getVersion(q *request) (any, error) {
	return result(q.one(resource{load: from("version")}, args{}, ""))
}

// Extensions.

func (q *request) extension(name any) (any, error) {
	return result(q.one(extensions, args{Name: in(name)}, "Cannot find an extension named "+text(name)))
}

func getExtension(q *request) (any, error) { return q.extension(q.PathValue("name")) }

func createExtension(q *request) (any, error) {
	b := q.args("name")
	sql := "CREATE EXTENSION " + ident(b.get("name"))
	if s := b.get("schema"); !isUndefined(s) {
		sql += " SCHEMA " + ident(s)
	}
	if v := b.get("version"); !isUndefined(v) {
		sql += " VERSION " + literal(v)
	}
	if truthy(b.get("cascade")) {
		sql += " CASCADE"
	}
	if _, err := q.exec(sql + ";"); err != nil {
		return nil, err
	}
	return q.extension(b.get("name"))
}

func updateExtension(q *request) (any, error) {
	switch q.body.(type) {
	case undefined:
		panic(thrown("Cannot read properties of undefined (reading 'update')"))
	case nil:
		panic(thrown("Cannot read properties of null (reading 'update')"))
	}
	b, name := q.args("update"), q.PathValue("name")
	alter, sql := "ALTER EXTENSION "+ident(name), "BEGIN; "
	if truthy(b.get("update")) {
		sql += alter + " UPDATE "
		if v := b.get("version"); !isUndefined(v) {
			sql += "TO " + literal(v)
		}
		sql += "; "
	}
	if s := b.get("schema"); !isUndefined(s) {
		sql += alter + " SET SCHEMA " + ident(s) + "; "
	}
	if _, err := q.exec(sql + "COMMIT;"); err != nil {
		return nil, err
	}
	return q.extension(name)
}

func deleteExtension(q *request) (any, error) {
	name := q.PathValue("name")
	old, err := q.extension(name)
	if err != nil {
		return nil, err
	}
	if _, err := q.exec("DROP EXTENSION " + ident(name) + " " + dropMode(q.cascade()) + ";"); err != nil {
		return nil, err
	}
	return old, nil
}

// Policies.

func createPolicy(q *request) (any, error) {
	b := q.args("name")
	name, table, schema := b.get("name"), b.get("table"), or(b.get("schema"), "public")
	if !truthy(name) || !truthy(table) {
		return nil, failure("Missing required name or table parameter")
	}
	sql := "CREATE POLICY " + ident(name) + " ON " + dotted(schema, table) +
		"\n  AS " + text(or(b.get("action"), "PERMISSIVE")) +
		"\n  FOR " + text(or(b.get("command"), "ALL")) +
		"\n  TO " + roleList(or(b.get("roles"), []any{"public"}))
	if d := b.get("definition"); !isUndefined(d) {
		sql += "\n  USING (" + text(d) + ")"
	}
	if c := b.get("check"); !isUndefined(c) {
		sql += "\n  WITH CHECK (" + text(c) + ")"
	}
	if _, err := q.exec(sql + ";"); err != nil {
		return nil, err
	}
	return result(q.one(policies, args{Schema: in(schema), Ident: in(text(table) + "." + text(name))},
		"Cannot find a policy named "+text(name)+" for table "+text(schema)+"."+text(table)))
}

func roleList(v any) string {
	l, ok := v.([]any)
	if !ok {
		panic(thrown("roles.map is not a function"))
	}
	return idents(l)
}

func updatePolicy(q *request) (any, error) {
	b, id := q.args("name"), q.id()
	old, err := q.byID(policies, id)
	if err != nil {
		return nil, err
	}
	alter, sql := "ALTER POLICY "+ident(old.get("name"))+" ON "+dotted(old.get("schema"), old.get("table")), "BEGIN; "
	if d := b.get("definition"); !isUndefined(d) {
		sql += alter + " USING (" + text(d) + "); "
	}
	if c := b.get("check"); !isUndefined(c) {
		sql += alter + " WITH CHECK (" + text(c) + "); "
	}
	if r := b.get("roles"); !isUndefined(r) {
		sql += alter + " TO " + roleList(r) + "; "
	}
	if n := b.get("name"); !isUndefined(n) {
		sql += alter + " RENAME TO " + ident(n) + "; "
	}
	return q.change(sql+"COMMIT;", policies, id)
}

func dropPolicy(_ *request, old *object) string {
	return "DROP POLICY " + ident(old.get("name")) + " ON " + dotted(old.get("schema"), old.get("table")) + ";"
}

// Triggers.

func createTrigger(q *request) (any, error) {
	b := q.args("name")
	schema := or(b.get("schema"), "public")
	on := dotted(schema, b.get("table"))
	fn := dotted(or(b.get("function_schema"), "public"), b.get("function_name"))
	events, ok := b.get("events").([]any)
	if !ok {
		if isUndefined(b.get("events")) {
			panic(thrown("Cannot read properties of undefined (reading 'join')"))
		}
		panic(thrown("events.join is not a function"))
	}
	list := make([]string, len(events))
	for i, e := range events {
		list[i] = text(e)
	}
	sql := "CREATE TRIGGER " + ident(b.get("name")) + " " + text(b.get("activation")) + " " + strings.Join(list, " OR ") + " ON " + on
	if o := b.get("orientation"); truthy(o) {
		sql += " FOR EACH " + text(o)
	}
	if c := b.get("condition"); truthy(c) {
		sql += " WHEN (" + text(c) + ")"
	}
	sql += " EXECUTE FUNCTION " + fn + "(" + literal(append([]any{}, b.list("function_args")...)) + ");"
	if _, err := q.exec(sql); err != nil {
		return nil, err
	}
	return result(q.one(triggers, args{Schema: in(schema), Name: in(b.get("name")), TableName: in(b.get("table"))},
		"Cannot find a trigger with name "+text(b.get("name"))+` on table "`+text(schema)+`"."`+text(b.get("table"))+`"`))
}

func updateTrigger(q *request) (any, error) {
	b, id := q.args("name"), q.id()
	old, err := q.byID(triggers, id)
	if err != nil {
		return nil, err
	}
	name, on := ident(old.get("name")), dotted(old.get("schema"), old.get("table"))
	sql := "BEGIN; "
	switch b.get("enabled_mode") {
	case "ORIGIN":
		sql += "ALTER TABLE " + on + " ENABLE TRIGGER " + name + ";"
	case "DISABLED":
		sql += "ALTER TABLE " + on + " DISABLE TRIGGER " + name + ";"
	case "REPLICA", "ALWAYS":
		sql += "ALTER TABLE " + on + " ENABLE " + b.str("enabled_mode") + " TRIGGER " + name + ";"
	}
	if n := b.get("name"); truthy(n) && n != old.get("name") {
		sql += "ALTER TRIGGER " + name + " ON " + on + " RENAME TO " + ident(n) + ";"
	}
	return q.change(sql+" COMMIT;", triggers, id)
}

func dropTrigger(q *request, old *object) string {
	sql := "DROP TRIGGER " + ident(old.get("name")) + " ON " + dotted(old.get("schema"), old.get("table"))
	if q.cascade() {
		sql += " CASCADE"
	}
	return sql + ";"
}

// Publications.

var publicationCreate = &schema{typ: "object", required: []string{"name"}, props: []prop{
	{"name", str}, {"publish_insert", boolean}, {"publish_update", boolean}, {"publish_delete", boolean},
	{"publish_truncate", boolean}, {"tables", &schema{anyOf: []*schema{arrayOf(str), null}}},
}}

// tableIdents quotes names that may start with a schema.
func tableIdents(v any) string {
	list, ok := v.([]any)
	if !ok {
		panic(thrown("tables.map is not a function"))
	}
	out := make([]string, len(list))
	for i, t := range list {
		schema, table, ok := strings.Cut(text(t), ".")
		if ok {
			out[i] = dotted(schema, table)
		} else {
			out[i] = ident(t)
		}
	}
	return strings.Join(out, ",")
}

func createPublication(q *request) (any, error) {
	b := q.args("name")
	sql := "CREATE PUBLICATION " + ident(b.get("name"))
	if t, ok := b.get("tables").([]any); !ok {
		sql += " FOR ALL TABLES"
	} else if len(t) > 0 {
		sql += " FOR TABLE " + tableIdents(t)
	}
	var ops []string
	for _, op := range []string{"insert", "update", "delete", "truncate"} {
		if b.bool("publish_" + op) {
			ops = append(ops, op)
		}
	}
	if _, err := q.exec(sql + "\n  WITH (publish = '" + strings.Join(ops, ",") + "');"); err != nil {
		return nil, err
	}
	return result(q.one(publications, args{Name: in(b.get("name"))}, "Cannot find a publication named "+b.str("name")))
}

func updatePublication(q *request) (any, error) {
	b := q.args("name")
	orNull := func(v any) string {
		if isUndefined(v) || v == nil {
			return "null"
		}
		return text(v)
	}
	quoted := func(v any) string {
		if isUndefined(v) {
			return "null"
		}
		return literal(v)
	}
	tables := b.get("tables")
	if tables == nil {
		tables = "all tables"
	} else if !isUndefined(tables) {
		tables = tableIdents(tables)
	}
	var sql strings.Builder
	err := sqls.ExecuteTemplate(&sql, "publication_update.sql", map[string]string{
		"ID": literal(q.id()), "Name": quoted(b.get("name")), "Owner": quoted(b.get("owner")),
		"Insert": orNull(b.get("publish_insert")), "Update": orNull(b.get("publish_update")),
		"Delete": orNull(b.get("publish_delete")), "Truncate": orNull(b.get("publish_truncate")),
		"Tables": quoted(tables), "Publications": render("publications", args{}),
	})
	if err != nil {
		return nil, err
	}
	rows, err := q.exec(sql.String())
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return undefined{}, nil
	}
	return rows[0], nil
}

func dropPublication(_ *request, old *object) string {
	return "DROP PUBLICATION IF EXISTS " + ident(old.get("name")) + ";"
}
