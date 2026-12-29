ALTER TABLE realtime.messages ADD COLUMN IF NOT EXISTS expires_at timestamp;
