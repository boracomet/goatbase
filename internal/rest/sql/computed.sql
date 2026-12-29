with
all_relations as (
  select reltype
  from pg_class
  where relkind in ('v','r','m','f','p')
),
computed_rels as (
  select
    (parse_ident(p.pronamespace::regnamespace::text))[1] as schema,
    p.proname::text                  as name,
    arg_schema.nspname::text         as rel_table_schema,
    arg_name.typname::text           as rel_table_name,
    ret_schema.nspname::text         as rel_ftable_schema,
    ret_name.typname::text           as rel_ftable_name,
    not p.proretset or p.prorows = 1 as single_row
  from pg_proc p
    join pg_type      arg_name   on arg_name.oid = p.proargtypes[0]
    join pg_namespace arg_schema on arg_schema.oid = arg_name.typnamespace
    join pg_type      ret_name   on ret_name.oid = p.prorettype
    join pg_namespace ret_schema on ret_schema.oid = ret_name.typnamespace
  where
    p.pronargs = 1
    and p.proargtypes[0] in (select reltype from all_relations)
    and p.prorettype in (select reltype from all_relations)
)
select
  *,
  row(rel_table_schema, rel_table_name) = row(rel_ftable_schema, rel_ftable_name) as is_self
from computed_rels
