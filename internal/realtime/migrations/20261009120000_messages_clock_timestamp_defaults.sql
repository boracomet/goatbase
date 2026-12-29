ALTER TABLE realtime.messages ALTER COLUMN inserted_at SET DEFAULT timezone('utc', clock_timestamp());

ALTER TABLE realtime.messages ALTER COLUMN updated_at SET DEFAULT timezone('utc', clock_timestamp());
