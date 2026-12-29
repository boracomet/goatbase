package meta

import "strings"

var roles = resource{"role", func(q *request, a args) ([]*object, error) {
	rows, err := q.exec(render("roles", a))
	for _, r := range rows {
		r.set("config", configObject(r.get("config")))
	}
	return rows, err
}}

func configObject(v any) any {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	o := &object{}
	for _, e := range list {
		p := strings.Split(text(e), "=")
		o.set(p[0], p[1])
	}
	return o
}

func listRoles(q *request) (any, error) {
	return roles.load(q, q.page(args{DefaultRoles: q.params.get("include_default_roles") == "true"}))
}

var roleProps = []prop{
	{"name", str}, {"password", str}, {"inherit_role", boolean}, {"can_login", boolean}, {"is_superuser", boolean},
	{"can_create_db", boolean}, {"can_create_role", boolean}, {"is_replication_role", boolean},
	{"can_bypass_rls", boolean}, {"connection_limit", integer},
}

var roleCreate = &schema{typ: "object", required: []string{"name"}, props: append(roleProps[:len(roleProps):len(roleProps)],
	prop{"member_of", arrayOf(str)}, prop{"members", arrayOf(str)}, prop{"admins", arrayOf(str)},
	prop{"valid_until", str}, prop{"config", &schema{typ: "object", values: str}},
)}

var roleUpdate = &schema{typ: "object", props: append(roleProps[:len(roleProps):len(roleProps)],
	prop{"valid_until", str},
	prop{"config", arrayOf(&schema{typ: "object", required: []string{"op", "path"}, props: []prop{
		{"op", enum("remove", "add", "replace")}, {"path", str}, {"value", str},
	}})},
)}

// configValue quotes each part of a list such as a search_path on its own.
func configValue(v any) string {
	if !truthy(v) {
		return literal(nil)
	}
	parts := strings.Split(v.(string), ",")
	for i, p := range parts {
		parts[i] = literal(strings.TrimSpace(p))
	}
	return strings.Join(parts, ",")
}

func roleOptions(b *object) string {
	var out []string
	for _, o := range [][2]string{
		{"is_superuser", "SUPERUSER"}, {"can_create_db", "CREATEDB"}, {"can_create_role", "CREATEROLE"},
		{"inherit_role", "INHERIT"}, {"can_login", "LOGIN"}, {"is_replication_role", "REPLICATION"},
		{"can_bypass_rls", "BYPASSRLS"},
	} {
		out = append(out, flag(b.get(o[0]), o[1], "NO"+o[1]))
	}
	if v := b.get("connection_limit"); !isUndefined(v) {
		out = append(out, "CONNECTION LIMIT "+text(v))
	}
	if v := b.get("password"); !isUndefined(v) {
		out = append(out, "PASSWORD "+literal(v))
	}
	if v := b.get("valid_until"); !isUndefined(v) {
		out = append(out, "VALID UNTIL "+literal(v))
	}
	return strings.Join(out, " ")
}

func idents(list []any) string {
	out := make([]string, len(list))
	for i, v := range list {
		out[i] = ident(v)
	}
	return strings.Join(out, ",")
}

func createRole(q *request) (any, error) {
	b := q.args("name")
	name := ident(b.get("name"))
	defaults := &object{}
	for _, k := range []string{"is_superuser", "can_create_db", "can_create_role", "inherit_role", "can_login", "is_replication_role", "can_bypass_rls"} {
		defaults.set(k, or(b.get(k), k == "inherit_role"))
	}
	defaults.set("connection_limit", or(b.get("connection_limit"), -1.0))
	defaults.set("password", b.get("password"))
	defaults.set("valid_until", b.get("valid_until"))
	sql := "BEGIN;\nCREATE ROLE " + name + " WITH " + roleOptions(defaults)
	for _, m := range [][2]string{{"member_of", "IN ROLE"}, {"members", "ROLE"}, {"admins", "ADMIN"}} {
		if v := b.get(m[0]); !isUndefined(v) {
			sql += "\n" + m[1] + " " + idents(v.([]any))
		}
	}
	sql += ";\n"
	if c, ok := b.get("config").(*object); ok {
		for _, i := range c.order() {
			if c.keys[i] != "" && truthy(c.vals[i]) {
				sql += "ALTER ROLE " + name + " SET " + ident(c.keys[i]) + " = " + configValue(c.vals[i]) + ";\n"
			}
		}
	}
	if _, err := q.exec(sql + "COMMIT;"); err != nil {
		return nil, err
	}
	if b.str("name") == "" {
		return nil, failure("Invalid parameters on role retrieve")
	}
	return result(q.one(roles, args{Name: in(b.get("name"))}, "Cannot find a role named "+b.str("name")))
}

func updateRole(q *request) (any, error) {
	b, id := q.args("name"), q.id()
	old, err := q.byID(roles, id)
	if err != nil {
		return nil, err
	}
	name := ident(old.get("name"))
	sql := "BEGIN;\nALTER ROLE " + name + " " + roleOptions(b) + ";\n"
	for _, v := range b.list("config") {
		c := v.(*object)
		if c.str("path") == "" {
			panic(thrown("Invalid config value " + text(c.get("value"))))
		}
		key := ident(c.get("path"))
		if c.get("op") == "remove" {
			sql += "ALTER ROLE " + name + " RESET " + key + ";\n"
		} else {
			sql += "ALTER ROLE " + name + " SET " + key + " = " + configValue(c.get("value")) + ";\n"
		}
	}
	if n := b.get("name"); !isUndefined(n) {
		sql += "ALTER ROLE " + name + " RENAME TO " + ident(n) + ";\n"
	}
	return q.change(sql+"COMMIT;", roles, id)
}

func dropRole(_ *request, old *object) string { return "DROP ROLE " + ident(old.get("name")) + ";" }

var schemaRes = resource{"schema", from("schemas")}

func listSchemas(q *request) (any, error) {
	system := q.params.get("include_system_schemas") == true
	return schemaRes.load(q, q.page(args{Name: schemaFilter(nil, nil, system), SystemSchemas: system}))
}

var (
	schemaCreate = &schema{typ: "object", required: []string{"name"}, props: []prop{{"name", str}, {"owner", str}}}
	schemaUpdate = &schema{typ: "object", props: []prop{{"name", str}, {"owner", str}}}
)

func createSchema(q *request) (any, error) {
	b := q.args("name")
	_, err := q.exec("CREATE SCHEMA " + ident(b.get("name")) + " AUTHORIZATION " + ident(or(b.get("owner"), "postgres")) + ";")
	if err != nil {
		return nil, err
	}
	return result(q.one(schemaRes, args{Name: in(b.get("name"))}, "Cannot find a schema named "+b.str("name")))
}

func updateSchema(q *request) (any, error) {
	b, id := q.args("name"), q.id()
	old, err := q.byID(schemaRes, id)
	if err != nil {
		return nil, err
	}
	alter, sql := "ALTER SCHEMA "+ident(old.get("name")), "BEGIN; "
	if o := b.get("owner"); !isUndefined(o) {
		sql += alter + " OWNER TO " + ident(o) + "; "
	}
	if n := b.get("name"); !isUndefined(n) {
		sql += alter + " RENAME TO " + ident(n) + "; "
	}
	return q.change(sql+"COMMIT;", schemaRes, id)
}

func dropSchema(q *request, old *object) string {
	return "DROP SCHEMA " + ident(old.get("name")) + " " + dropMode(q.cascade()) + ";"
}
