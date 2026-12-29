DROP TABLE IF EXISTS realtime.broadcasts CASCADE;
DROP TABLE IF EXISTS realtime.presences CASCADE;
DROP TABLE IF EXISTS realtime.channels CASCADE;
CREATE TABLE IF NOT EXISTS realtime.messages (id bigserial PRIMARY KEY, topic text NOT NULL, extension text NOT NULL, inserted_at timestamp(0) NOT NULL, updated_at timestamp(0) NOT NULL);
CREATE INDEX IF NOT EXISTS messages_topic_index ON realtime.messages (topic);

ALTER TABLE realtime.messages ENABLE row level security;

GRANT SELECT ON realtime.messages TO postgres, anon, authenticated, service_role;

GRANT UPDATE ON realtime.messages TO postgres, anon, authenticated, service_role;

GRANT INSERT ON realtime.messages TO postgres, anon, authenticated, service_role;

GRANT USAGE ON SEQUENCE realtime.messages_id_seq TO postgres, anon, authenticated, service_role;

ALTER table realtime.messages OWNER to supabase_realtime_admin;

DROP function IF EXISTS realtime.channel_name;

create or replace function realtime.topic() returns text as $$
select nullif(current_setting('realtime.topic', true), '')::text;
$$ language sql stable;

ALTER function realtime.topic() owner to supabase_realtime_admin;
