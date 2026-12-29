package meta

import "strings"

// The routes answer with the keys in the order of upstream's response schemas.
var (
	columnKeys = []string{"table_id", "schema", "table", "id", "ordinal_position", "name", "default_value",
		"data_type", "format", "is_identity", "identity_generation", "is_generated", "is_nullable",
		"is_updatable", "is_unique", "enums", "check", "comment"}
	primaryKeyKeys   = []string{"schema", "table_name", "name", "table_id"}
	relationshipKeys = []string{"id", "constraint_name", "source_schema", "source_table_name", "source_column_name",
		"target_table_schema", "target_table_name", "target_column_name"}
	privilegeKeys = []string{"grantor", "grantee", "privilege_type", "is_grantable"}
)

func pickAll(list []any, keys []string) {
	for i, v := range list {
		if o, ok := v.(*object); ok {
			list[i] = o.pick(keys)
		}
	}
}

var (
	tables            = resource{"table", withColumns("tables")}
	views             = resource{"view", withColumns("views")}
	materializedViews = resource{"materialized view", withColumns("materialized_views")}
	foreignTables     = resource{"foreign table", withColumns("foreign_tables")}
)

func withColumns(kind string) func(*request, args) ([]*object, error) {
	return func(q *request, a args) ([]*object, error) { return q.relations(kind, a, true) }
}

// relations lists tables, views and so on, with their columns if asked.
func (q *request) relations(kind string, a args, columns bool) ([]*object, error) {
	ca := args{Schema: a.Schema, Table: a.IDs, Ident: a.Ident}
	switch kind {
	case "materialized_views":
		ca.Limit, ca.Offset = a.Limit, a.Offset
	case "foreign_tables":
		a.IDs = "" // upstream filters only the columns by id
	}
	sql := "with " + kind + " as (" + render(kind, a) + ")"
	if columns {
		sql += ", columns as (" + render("columns", ca) + `)
select *, coalesce((
  select array_agg(row_to_json(columns)) filter (where columns.table_id = ` + kind + `.id) from columns
), '{}') as columns from ` + kind
	} else {
		sql += " select * from " + kind
	}
	rows, err := q.exec(sql)
	for _, r := range rows {
		pickAll(r.list("columns"), columnKeys)
		pickAll(r.list("primary_keys"), primaryKeyKeys)
		pickAll(r.list("relationships"), relationshipKeys)
	}
	return rows, err
}

func (q *request) listRelations(kind, schemas string, columns bool) (any, error) {
	if v, ok := q.params.get("include_columns").(bool); ok {
		columns = v
	}
	return q.relations(kind, q.page(args{Schema: schemas}), columns)
}

func listTables(q *request) (any, error) { return q.listRelations("tables", q.schemas(), true) }
func listViews(q *request) (any, error)  { return q.listRelations("views", q.schemas(), true) }
func listForeignTables(q *request) (any, error) {
	return q.listRelations("foreign_tables", "", true)
}
func listMaterializedViews(q *request) (any, error) {
	f := schemaFilter(q.split("included_schemas"), q.split("excluded_schemas"), true)
	return q.listRelations("materialized_views", f, false)
}

var tableCreate = &schema{typ: "object", required: []string{"name"}, props: []prop{
	{"name", str}, {"schema", str}, {"comment", str},
}}

var tableUpdate = &schema{typ: "object", props: []prop{
	{"name", str}, {"schema", str}, {"rls_enabled", boolean}, {"rls_forced", boolean},
	{"replica_identity", enum("DEFAULT", "INDEX", "FULL", "NOTHING")}, {"replica_identity_index", str},
	{"primary_keys", arrayOf(&schema{typ: "object", required: []string{"name"}, props: []prop{{"name", str}}})},
	{"comment", str},
}}

func dotted(schema, name any) string { return ident(schema) + "." + ident(name) }

func tableName(o *object) string { return dotted(o.get("schema"), o.get("name")) }

func (q *request) tableNamed(schema, name string) (any, error) {
	return result(q.one(tables, args{Schema: in(schema), Ident: in(schema + "." + name)},
		"Cannot find a table named "+name+" in schema "+schema))
}

func createTable(q *request) (any, error) {
	b := q.args("name")
	name, schema := b.str("name"), or(b.get("schema"), "public").(string)
	table := dotted(schema, name)
	sql := "BEGIN; CREATE TABLE " + table + " (); " + clause(b.get("comment"), func() string {
		return "COMMENT ON TABLE " + table + " IS " + literal(b.get("comment")) + ";"
	}) + " COMMIT;"
	if _, err := q.exec(sql); err != nil {
		return nil, err
	}
	if schema == "" || name == "" {
		return nil, failure("Invalid parameters on table retrieve")
	}
	return q.tableNamed(schema, name)
}

func updateTable(q *request) (any, error) {
	b, id := q.args("name"), q.id()
	old, err := q.byID(tables, id)
	if err != nil {
		return nil, err
	}
	alter := "ALTER TABLE " + tableName(old)
	sql := []string{"BEGIN;",
		flag(b.get("rls_enabled"), alter+" ENABLE ROW LEVEL SECURITY;", alter+" DISABLE ROW LEVEL SECURITY;"),
		flag(b.get("rls_forced"), alter+" FORCE ROW LEVEL SECURITY;", alter+" NO FORCE ROW LEVEL SECURITY;"),
	}
	if ri := b.get("replica_identity"); ri == "INDEX" {
		sql = append(sql, alter+" REPLICA IDENTITY USING INDEX "+text(b.get("replica_identity_index"))+";")
	} else if !isUndefined(ri) {
		sql = append(sql, alter+" REPLICA IDENTITY "+text(ri)+";")
	}
	if !isUndefined(b.get("primary_keys")) {
		if len(old.list("primary_keys")) > 0 {
			sql = append(sql, `DO $$
DECLARE
  r record;
BEGIN
  SELECT conname
    INTO r
    FROM pg_constraint
    WHERE contype = 'p' AND conrelid = `+literal(id)+`;
  EXECUTE `+literal(alter+" DROP CONSTRAINT ")+` || quote_ident(r.conname);
END
$$;`)
		}
		var names []string
		for _, k := range b.list("primary_keys") {
			names = append(names, ident(k.(*object).get("name")))
		}
		if names != nil {
			sql = append(sql, alter+" ADD PRIMARY KEY ("+strings.Join(names, ",")+");")
		}
	}
	if c := b.get("comment"); !isUndefined(c) {
		sql = append(sql, "COMMENT ON TABLE "+tableName(old)+" IS "+literal(c)+";")
	}
	schema := b.get("schema")
	if !isUndefined(schema) {
		sql = append(sql, alter+" SET SCHEMA "+ident(schema)+";")
	}
	// The new name comes last, the other statements use the old one.
	if n := b.get("name"); !isUndefined(n) && n != old.get("name") {
		sql = append(sql, "ALTER TABLE "+dotted(or(schema, old.get("schema")), old.get("name"))+" RENAME TO "+ident(n)+";")
	}
	return q.change(strings.Join(append(sql, "COMMIT;"), "\n"), tables, id)
}

func dropTable(q *request, old *object) string {
	return "DROP TABLE " + tableName(old) + " " + dropMode(q.cascade()) + ";"
}
