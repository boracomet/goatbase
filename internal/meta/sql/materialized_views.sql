select
  c.oid::int8 as id,
  n.nspname as schema,
  c.relname as name,
  c.relispopulated as is_populated,
  obj_description(c.oid) as comment
from
  pg_class c
  join pg_namespace n on n.oid = c.relnamespace
where
  {{if .Schema}}n.nspname {{.Schema}} AND{{end}}
  {{if .IDs}}c.oid {{.IDs}} AND{{end}}
  {{if .Ident}}(n.nspname || '.' || c.relname) {{.Ident}} AND{{end}}
  c.relkind = 'm'
{{if .Limit}}limit {{.Limit}}{{end}}
{{if .Offset}}offset {{.Offset}}{{end}}
