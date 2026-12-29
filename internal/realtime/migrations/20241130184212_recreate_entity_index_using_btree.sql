drop index if exists "realtime"."ix_realtime_subscription_entity";

do $$
begin
  create index concurrently if not exists ix_realtime_subscription_entity on realtime.subscription using btree (entity);
exception
  when others then
    create index if not exists ix_realtime_subscription_entity on realtime.subscription using btree (entity);
end$$;
