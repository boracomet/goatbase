package meta

import "strings"

var functions = resource{"function", from("functions")}

// functionSQL creates or replaces a function from the properties of o.
func functionSQL(create string, o *object, args []any) string {
	list := make([]string, len(args))
	for i, a := range args {
		list[i] = text(a)
	}
	security := "SECURITY INVOKER"
	if truthy(or(o.get("security_definer"), false)) {
		security = "SECURITY DEFINER"
	}
	sql := create + " FUNCTION " + dotted(or(o.get("schema"), "public"), o.get("name")) + "(" + strings.Join(list, ", ") + ")" +
		"\nRETURNS " + text(or(o.get("return_type"), "void")) +
		"\nAS " + literal(o.get("definition")) +
		"\nLANGUAGE " + text(or(o.get("language"), "sql")) +
		"\n" + text(or(o.get("behavior"), "VOLATILE")) +
		"\nCALLED ON NULL INPUT\n" + security
	if c, ok := o.get("config_params").(*object); ok {
		for _, i := range c.order() {
			sql += "\nSET " + c.keys[i]
			if l, ok := c.vals[i].([]any); ok && len(l) > 0 && l[0] == "FROM CURRENT" {
				sql += " FROM CURRENT"
			} else {
				sql += " TO " + text(c.vals[i])
			}
		}
	}
	return sql + ";"
}

func createFunction(q *request) (any, error) {
	b := q.args("name")
	args1, ok := or(b.get("args"), []any{}).([]any)
	if !ok {
		panic(thrown("args?.join is not a function"))
	}
	if _, err := q.exec(functionSQL("CREATE", b, args1)); err != nil {
		return nil, err
	}
	schema, names := or(b.get("schema"), "public"), make([]string, len(args1))
	for i, a := range args1 {
		names[i] = text(a)
	}
	return result(q.one(functions, args{Schema: in(schema), Name: in(b.get("name")), Args: literal(args1)},
		`Cannot find function "`+text(schema)+`"."`+text(b.get("name"))+`"(`+strings.Join(names, ", ")+`)`))
}

func updateFunction(q *request) (any, error) {
	b, id := q.args("name"), q.id()
	old, err := q.byID(functions, id)
	if err != nil {
		return nil, err
	}
	fn, idArgs := tableName(old), old.str("identity_argument_types")
	sql := "DO LANGUAGE plpgsql $$\nBEGIN\n"
	if def, ok := b.get("definition").(string); ok {
		o := old.pick(old.keys)
		o.set("definition", def)
		var list []any
		for _, a := range strings.Split(old.str("argument_types"), ", ") {
			list = append(list, a)
		}
		sql += functionSQL("CREATE OR REPLACE", o, list) + `
IF (
  SELECT id
  FROM (` + render("functions", args{Schema: in(old.get("schema")), Name: in(old.get("name"))}) + `) AS f
  WHERE f.schema = ` + literal(old.get("schema")) + `
  AND f.name = ` + literal(old.get("name")) + `
  AND f.identity_argument_types = ` + literal(idArgs) + `
) != ` + number(id) + ` THEN
  RAISE EXCEPTION 'Cannot find function "` + old.str("schema") + `"."` + old.str("name") + `"(` + idArgs + `)';
END IF;
`
	}
	name := b.get("name")
	if truthy(name) && name != old.get("name") {
		sql += "ALTER FUNCTION " + fn + "(" + idArgs + ") RENAME TO " + ident(name) + ";\n"
	} else {
		name = old.get("name")
	}
	if s := b.get("schema"); truthy(s) && s != old.get("schema") {
		sql += "ALTER FUNCTION " + dotted(old.get("schema"), name) + "(" + idArgs + ") SET SCHEMA " + ident(s) + ";\n"
	}
	return q.change(sql+"END;\n$$;", functions, id)
}

func dropFunction(_ *request, old *object) string {
	return "DROP FUNCTION " + tableName(old) + " (" + old.str("identity_argument_types") + ") RESTRICT;"
}
