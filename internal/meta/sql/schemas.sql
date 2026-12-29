-- Adapted from information_schema.schemata
select
  n.oid::int8 as id,
  n.nspname as name,
  u.rolname as owner
from
  pg_namespace n,
  pg_roles u
where
  n.nspowner = u.oid
  {{if .IDs}}and n.oid {{.IDs}}{{end}}
  {{if .Name}}and n.nspname {{.Name}}{{end}}
  {{if not .SystemSchemas}}and not pg_catalog.starts_with(n.nspname, 'pg_'){{end}}
  and (
    pg_has_role(n.nspowner, 'USAGE')
    or has_schema_privilege(n.oid, 'CREATE, USAGE')
  )
  and not pg_catalog.starts_with(n.nspname, 'pg_temp_')
  and not pg_catalog.starts_with(n.nspname, 'pg_toast_temp_')
{{if .Limit}}limit {{.Limit}}{{end}}
{{if .Offset}}offset {{.Offset}}{{end}}
