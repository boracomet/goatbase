CREATE TABLE realtime.presences (id bigserial PRIMARY KEY, channel_id bigint NOT NULL CONSTRAINT presences_channel_id_fkey REFERENCES realtime.channels (id) ON DELETE CASCADE, "check" boolean DEFAULT false NOT NULL, inserted_at timestamp(0) NOT NULL, updated_at timestamp(0) NOT NULL);
CREATE UNIQUE INDEX presences_channel_id_index ON realtime.presences (channel_id);

ALTER TABLE realtime.presences ENABLE row level security;

GRANT SELECT ON realtime.presences TO postgres, anon, authenticated, service_role;

GRANT UPDATE ON realtime.presences TO postgres, anon, authenticated, service_role;

GRANT INSERT ON realtime.presences TO postgres, anon, authenticated, service_role;

GRANT USAGE ON SEQUENCE realtime.presences_id_seq TO postgres, anon, authenticated, service_role;
