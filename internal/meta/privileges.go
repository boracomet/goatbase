package meta

import (
	"regexp"
	"slices"
	"strings"
)

func loadPrivileges(q *request, file string, a args) ([]*object, error) {
	rows, err := q.exec(render(file, a))
	for _, r := range rows {
		pickAll(r.list("privileges"), privilegeKeys)
	}
	return rows, err
}

func listPrivileges(file string) func(*request) (any, error) {
	return func(q *request) (any, error) {
		return loadPrivileges(q, file, q.page(args{Schema: q.schemas()}))
	}
}

var (
	tablePrivilege  = enum("ALL", "SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER", "MAINTAIN")
	columnPrivilege = enum("ALL", "SELECT", "INSERT", "UPDATE", "REFERENCES")
	columnRef       = &schema{typ: "string", pattern: regexp.MustCompile(`^(\d+)\.(\d+)$`)}

	tableRevoke = &schema{typ: "object", required: []string{"relation_id", "grantee", "privilege_type"}, props: []prop{
		{"relation_id", integer}, {"grantee", str}, {"privilege_type", tablePrivilege},
	}}
	columnRevoke = &schema{typ: "object", required: []string{"column_id", "grantee", "privilege_type"}, props: []prop{
		{"column_id", columnRef}, {"grantee", str}, {"privilege_type", columnPrivilege},
	}}
	tableGrant  = &schema{typ: "object", required: tableRevoke.required, props: slices.Concat(tableRevoke.props, grantable)}
	columnGrant = &schema{typ: "object", required: columnRevoke.required, props: slices.Concat(columnRevoke.props, grantable)}
	grantable   = []prop{{"is_grantable", boolean}}
)

// grantee is an argument of format() for %s: keywords as they are, names quoted.
func grantee(o *object) string {
	name := o.str("grantee")
	switch l := strings.ToLower(name); l {
	case "public", "current_role", "current_user", "session_user":
		return literal(l)
	}
	return "quote_ident(" + literal(name) + ")"
}

func grantOption(verb string, o *object) string {
	switch {
	case verb == "revoke":
		return ""
	case o.bool("is_grantable"):
		return " with grant option"
	}
	return " "
}

// changes returns the objects of the body and their ids without repeats.
func (q *request) changes(id string) (list []*object, ids []any) {
	items, _ := q.body.([]any)
	for _, v := range items {
		o := v.(*object)
		list = append(list, o)
		if !slices.Contains(ids, o.get(id)) {
			ids = append(ids, o.get(id))
		}
	}
	return list, ids
}

func changeTablePrivileges(verb, to string) func(*request) (any, error) {
	return func(q *request) (any, error) {
		list, ids := q.changes("relation_id")
		sql := "do $$\nbegin\n"
		for _, o := range list {
			sql += "execute format(" + literal(verb+" "+o.str("privilege_type")+" on table %s "+to+" %s"+grantOption(verb, o)) +
				", " + number(o.num("relation_id")) + "::regclass, " + grantee(o) + ");\n"
		}
		if _, err := q.exec(sql + "end $$;"); err != nil {
			return nil, err
		}
		return loadPrivileges(q, "table_privileges", args{IDs: in(ids...)})
	}
}

func changeColumnPrivileges(verb, to string) func(*request) (any, error) {
	return func(q *request) (any, error) {
		list, ids := q.changes("column_id")
		sql := "do $$\ndeclare\n  col record;\nbegin\n"
		for _, o := range list {
			table, column, _ := strings.Cut(o.str("column_id"), ".")
			sql += `
select *
from pg_attribute a
where a.attrelid = ` + literal(table) + `
  and a.attnum = ` + literal(column) + `
into col;
execute format(
  ` + literal(verb+" "+o.str("privilege_type")+" (%I) on %s "+to+" %s"+grantOption(verb, o)) + `,
  col.attname,
  col.attrelid::regclass,
  ` + grantee(o) + `
);`
		}
		if _, err := q.exec(sql + "\nend $$;"); err != nil {
			return nil, err
		}
		return loadPrivileges(q, "column_privileges", args{IDs: in(ids...)})
	}
}
