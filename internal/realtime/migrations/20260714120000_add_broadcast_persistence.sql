ALTER TABLE realtime.messages ADD COLUMN IF NOT EXISTS skip_broadcast boolean NOT NULL DEFAULT false;
