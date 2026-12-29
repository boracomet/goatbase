UPDATE realtime.messages SET uuid = gen_random_uuid() WHERE uuid IS NULL;

ALTER TABLE realtime.messages
  ALTER COLUMN uuid SET DEFAULT gen_random_uuid(),
  ALTER COLUMN uuid SET NOT NULL;
