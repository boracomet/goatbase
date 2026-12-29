CREATE INDEX IF NOT EXISTS messages_replay_index ON realtime.messages
  (topic, inserted_at DESC, (COALESCE(expires_at, 'infinity'::timestamp)))
  WHERE extension = 'broadcast' AND private = true;

DROP INDEX IF EXISTS realtime.messages_inserted_at_topic_index;
