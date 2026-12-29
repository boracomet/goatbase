package meta

import (
	"regexp"
	"strconv"
	"strings"
)

var columnSet = resource{"column", func(q *request, a args) ([]*object, error) {
	rows, err := q.exec(render("columns", a))
	for i := range rows {
		rows[i] = rows[i].pick(columnKeys)
	}
	return rows, err
}}

func listColumns(q *request) (any, error) {
	return columnSet.load(q, q.page(args{Schema: q.schemas()}))
}

var columnID = regexp.MustCompile(`^(\d+)\.(\d+)$`)

func (q *request) column(id string) (*object, error) {
	m := columnID.FindStringSubmatch(id)
	if m == nil {
		q.status = 404
		return nil, failure("Not found")
	}
	table, _ := strconv.ParseFloat(m[1], 64)
	at, _ := strconv.ParseFloat(m[2], 64)
	return q.one(columnSet, args{IDs: in(number(table) + "." + number(at))}, "Cannot find a column with ID "+id)
}

// getColumn takes the id of a column, or that of a table: then it answers,
// like upstream, with the first column only.
func getColumn(q *request) (any, error) {
	id := q.PathValue("column")
	if !digits.MatchString(id) {
		return result(q.column(id))
	}
	a := args{Schema: q.schemas()}
	if n, _ := strconv.ParseFloat(id, 64); n != 0 {
		a.Table = in(number(n))
	}
	rows, err := columnSet.load(q, q.page(a))
	if err != nil {
		q.status = 500
		return nil, err
	}
	if len(rows) == 0 {
		return undefined{}, nil
	}
	return rows[0], nil
}

var (
	valueFormat = enum("expression", "literal")
	generation  = enum("BY DEFAULT", "ALWAYS")

	columnCreate = &schema{typ: "object", required: []string{"table_id", "name", "type"}, props: []prop{
		{"table_id", integer}, {"name", str}, {"type", str}, {"default_value", unknown},
		{"default_value_format", valueFormat}, {"is_identity", boolean}, {"identity_generation", generation},
		{"is_nullable", boolean}, {"is_primary_key", boolean}, {"is_unique", boolean}, {"comment", str}, {"check", str},
	}}
	columnUpdate = &schema{typ: "object", props: []prop{
		{"name", str}, {"type", str}, {"drop_default", boolean}, {"default_value", unknown},
		{"default_value_format", valueFormat}, {"is_identity", boolean}, {"identity_generation", generation},
		{"is_nullable", boolean}, {"is_unique", boolean}, {"comment", str},
		{"check", &schema{anyOf: []*schema{null, str}}},
	}}
)

func typeIdent(v any) string {
	t := text(v)
	if s, ok := strings.CutSuffix(t, "[]"); ok {
		return ident(s) + "[]"
	}
	if strings.Contains(t, ".") {
		return t
	}
	return ident(t)
}

func defaultValue(b *object) string {
	if b.get("default_value_format") == "expression" {
		return text(b.get("default_value"))
	}
	return literal(b.get("default_value"))
}

func createColumn(q *request) (any, error) {
	b := q.args("table_id")
	table, err := q.byID(tables, b.num("table_id"))
	if err != nil {
		return nil, err
	}
	def := ""
	hasDefault := !isUndefined(b.get("default_value"))
	switch {
	case b.bool("is_identity") && hasDefault:
		return nil, failure("Columns cannot both be identity and have a default value")
	case b.bool("is_identity"):
		def = "GENERATED " + or(b.get("identity_generation"), "BY DEFAULT").(string) + " AS IDENTITY"
	case hasDefault:
		def = "DEFAULT " + defaultValue(b)
	}
	on, name := tableName(table), b.str("name")
	sql := "\nBEGIN;\n  ALTER TABLE " + on + " ADD COLUMN " + ident(name) + " " + typeIdent(b.get("type")) +
		"\n    " + def +
		"\n    " + flag(b.get("is_nullable"), "NULL", "NOT NULL") +
		"\n    " + flag(or(b.get("is_primary_key"), false), "PRIMARY KEY", "") +
		"\n    " + flag(or(b.get("is_unique"), false), "UNIQUE", "") +
		"\n    " + clause(b.get("check"), func() string { return "CHECK (" + b.str("check") + ")" }) + ";\n  " +
		clause(b.get("comment"), func() string {
			return "COMMENT ON COLUMN " + on + "." + ident(name) + " IS " + literal(b.get("comment"))
		}) + ";\nCOMMIT;"
	if _, err := q.exec(sql); err != nil {
		return nil, err
	}
	if name == "" {
		return nil, failure("Invalid parameters on column retrieve")
	}
	schema := table.str("schema")
	return result(q.one(columnSet, args{Schema: in(schema), Column: in(table.str("name") + "." + name)},
		"Cannot find a column named "+name+" in table "+schema+"."+table.str("name")))
}

func updateColumn(q *request) (any, error) {
	id := q.PathValue("column")
	b := q.args("name")
	old, err := q.column(id)
	if err != nil {
		return nil, err
	}
	on := dotted(old.get("schema"), old.get("table"))
	name := ident(old.get("name"))
	alter := "ALTER TABLE " + on + " ALTER COLUMN " + name
	sql := []string{"BEGIN;", flag(b.get("is_nullable"), alter+" DROP NOT NULL;", alter+" SET NOT NULL;")}

	// USING allows conversions that are not implicit, such as int4 to text.
	if t := b.get("type"); !isUndefined(t) {
		sql = append(sql, alter+" SET DATA TYPE "+typeIdent(t)+" USING "+name+"::"+typeIdent(t)+";")
	}
	if b.bool("drop_default") {
		sql = append(sql, alter+" DROP DEFAULT;")
	} else if !isUndefined(b.get("default_value")) {
		sql = append(sql, alter+" SET DEFAULT "+defaultValue(b)+";")
	}
	how := or(b.get("identity_generation"), "BY DEFAULT").(string)
	switch identity := b.get("is_identity"); {
	case identity == false:
		sql = append(sql, alter+" DROP IDENTITY IF EXISTS;")
	case old.bool("is_identity"):
		sql = append(sql, alter+" SET GENERATED "+how+";")
	case identity == true:
		sql = append(sql, alter+" ADD GENERATED "+how+" AS IDENTITY;")
	}
	where := `
      AND cardinality(conkey) = 1
      AND conrelid = ` + literal(old.get("table_id")) + `
      AND conkey[1] = ` + literal(old.get("ordinal_position"))
	if unique := b.get("is_unique"); old.bool("is_unique") && unique == false {
		sql = append(sql, `DO $$
DECLARE
  r record;
BEGIN
  FOR r IN
    SELECT conname FROM pg_constraint WHERE
      contype = 'u'`+where+`
  LOOP
    EXECUTE `+literal("ALTER TABLE "+on+" DROP CONSTRAINT ")+` || quote_ident(r.conname);
  END LOOP;
END
$$;`)
	} else if !old.bool("is_unique") && unique == true {
		sql = append(sql, "ALTER TABLE "+on+" ADD UNIQUE ("+name+");")
	}
	if c := b.get("comment"); !isUndefined(c) {
		sql = append(sql, "COMMENT ON COLUMN "+on+"."+name+" IS "+literal(c)+";")
	}
	if c := b.get("check"); !isUndefined(c) {
		sql = append(sql, checkSQL(old, on, where, c))
	}
	// The new name comes last, the other statements use the old one.
	if n := b.get("name"); !isUndefined(n) && n != old.get("name") {
		sql = append(sql, "ALTER TABLE "+on+" RENAME COLUMN "+name+" TO "+ident(n)+";")
	}
	if _, err := q.exec(strings.Join(append(sql, "COMMIT;"), "\n")); err != nil {
		return nil, err
	}
	return result(q.column(id))
}

// checkSQL replaces the check constraint of one column.
func checkSQL(old *object, on, where string, check any) string {
	add := ""
	if check != nil {
		constraint := old.str("table") + "_" + old.str("name") + "_check"
		add = `
  ALTER TABLE ` + on + ` ADD CONSTRAINT ` + ident(constraint) + ` CHECK (` + text(check) + `);

  SELECT conkey into v_conkey FROM pg_constraint WHERE conname = ` + literal(constraint) + `;

  ASSERT v_conkey IS NOT NULL, 'error creating column constraint: check condition must refer to this column';
  ASSERT cardinality(v_conkey) = 1, 'error creating column constraint: check condition cannot refer to multiple columns';
  ASSERT v_conkey[1] = ` + literal(old.get("ordinal_position")) + `, 'error creating column constraint: check condition cannot refer to other columns';
`
	}
	return `DO $$
DECLARE
  v_conname name;
  v_conkey int2[];
BEGIN
  SELECT conname into v_conname FROM pg_constraint WHERE
    contype = 'c'` + where + `
    ORDER BY oid asc
    LIMIT 1;

  IF v_conname IS NOT NULL THEN
    EXECUTE format('ALTER TABLE ` + on + ` DROP CONSTRAINT %s', v_conname);
  END IF;
` + add + `
END
$$;`
}

func deleteColumn(q *request) (any, error) {
	old, err := q.column(q.PathValue("column"))
	if err != nil {
		return nil, err
	}
	_, err = q.exec("ALTER TABLE " + dotted(old.get("schema"), old.get("table")) + " DROP COLUMN " +
		ident(old.get("name")) + " " + dropMode(q.cascade()) + ";")
	return result(old, err)
}
