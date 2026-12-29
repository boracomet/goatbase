CREATE TABLE realtime.broadcasts (id bigserial PRIMARY KEY, channel_id bigint NOT NULL CONSTRAINT broadcasts_channel_id_fkey REFERENCES realtime.channels (id) ON DELETE CASCADE, "check" boolean DEFAULT false NOT NULL, inserted_at timestamp(0) NOT NULL, updated_at timestamp(0) NOT NULL);
CREATE UNIQUE INDEX broadcasts_channel_id_index ON realtime.broadcasts (channel_id);

ALTER TABLE realtime.broadcasts ENABLE row level security;

GRANT SELECT ON realtime.broadcasts TO postgres, anon, authenticated, service_role;

GRANT UPDATE ON realtime.broadcasts TO postgres, anon, authenticated, service_role;
