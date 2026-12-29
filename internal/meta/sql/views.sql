SELECT
  c.oid :: int8 AS id,
  n.nspname AS schema,
  c.relname AS name,
  -- See definition of information_schema.views
  (pg_relation_is_updatable(c.oid, false) & 20) = 20 AS is_updatable,
  obj_description(c.oid) AS comment
FROM
  pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE
  {{if .Schema}}n.nspname {{.Schema}} AND{{end}}
  {{if .IDs}}c.oid {{.IDs}} AND{{end}}
  {{if .Ident}}(n.nspname || '.' || c.relname) {{.Ident}} AND{{end}}
  c.relkind = 'v'
{{if .Limit}}limit {{.Limit}}{{end}}
{{if .Offset}}offset {{.Offset}}{{end}}
