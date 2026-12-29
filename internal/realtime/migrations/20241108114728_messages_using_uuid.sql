ALTER TABLE realtime.messages DROP COLUMN id, DROP COLUMN uuid, ADD COLUMN id uuid DEFAULT gen_random_uuid() NOT NULL;

ALTER TABLE realtime.messages ADD PRIMARY KEY (id, inserted_at);

DROP SEQUENCE IF EXISTS realtime.messages_id_seq;
