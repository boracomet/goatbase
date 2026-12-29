create or replace function realtime.channel_name() returns text as $$
select nullif(current_setting('realtime.channel_name', true), '')::text;
$$ language sql stable;
