GRANT INSERT, DELETE ON realtime.channels TO postgres, anon, authenticated, service_role;

GRANT INSERT ON realtime.broadcasts TO postgres, anon, authenticated, service_role;

GRANT USAGE ON SEQUENCE realtime.broadcasts_id_seq TO postgres, anon, authenticated, service_role;
