create or replace function realtime.filters_hash(filters realtime.user_defined_filter[])
    returns bytea
    language sql
    immutable
    strict
    parallel safe
as $$
  select pg_catalog.int8send(pg_catalog.hash_array_extended(filters, 0))
      || pg_catalog.int8send(pg_catalog.hash_array_extended(filters, 1))
$$;

ALTER FUNCTION realtime.filters_hash(realtime.user_defined_filter[]) OWNER TO supabase_realtime_admin;

grant execute on function realtime.filters_hash(realtime.user_defined_filter[])
to postgres, anon, authenticated, service_role, supabase_realtime_admin;

DROP INDEX IF EXISTS
  realtime.subscription_subscription_id_entity_filters_action_filter_selected_columns_key;

CREATE UNIQUE INDEX IF NOT EXISTS
  subscription_subscription_id_entity_filters_hash_key
ON realtime.subscription
  (subscription_id, entity, realtime.filters_hash(filters), action_filter, coalesce(selected_columns, '{}'));
