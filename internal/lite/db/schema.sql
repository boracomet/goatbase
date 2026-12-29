CREATE TABLE IF NOT EXISTS "gobibase.tables" (
  name TEXT PRIMARY KEY NOT NULL,
  rls INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS "gobibase.policies" (
  "table" TEXT NOT NULL,
  name TEXT NOT NULL,
  permissive INTEGER NOT NULL,
  command TEXT NOT NULL,
  roles TEXT NOT NULL,
  "using" TEXT,
  "check" TEXT,
  PRIMARY KEY ("table", name)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS "gobibase.grants" (
  "table" TEXT NOT NULL,
  role TEXT NOT NULL,
  privilege TEXT NOT NULL,
  granted INTEGER NOT NULL,
  PRIMARY KEY ("table", role, privilege)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS "auth.users" (
  id uuid PRIMARY KEY NOT NULL,
  aud TEXT, role TEXT, email TEXT,
  encrypted_password TEXT,
  email_confirmed_at timestamptz, invited_at timestamptz,
  phone TEXT, phone_confirmed_at timestamptz,
  confirmation_sent_at timestamptz, recovery_sent_at timestamptz,
  email_change TEXT NOT NULL DEFAULT '', email_change_sent_at timestamptz,
  email_change_confirm_status INTEGER NOT NULL DEFAULT 0,
  reauthentication_sent_at timestamptz, last_sign_in_at timestamptz,
  raw_app_meta_data jsonb NOT NULL DEFAULT '{}',
  raw_user_meta_data jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL,
  banned_until timestamptz, deleted_at timestamptz,
  is_anonymous boolean NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS "auth.users_email" ON "auth.users" (email) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS "auth.users_phone" ON "auth.users" (phone) WHERE deleted_at IS NULL;
CREATE TABLE IF NOT EXISTS "auth.identities" (
  id uuid PRIMARY KEY NOT NULL,
  provider_id TEXT NOT NULL,
  user_id uuid NOT NULL REFERENCES "auth.users" (id) ON DELETE CASCADE,
  identity_data jsonb NOT NULL, provider TEXT NOT NULL,
  last_sign_in_at timestamptz, created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL,
  UNIQUE (provider_id, provider)
);
CREATE INDEX IF NOT EXISTS "auth.identities_user" ON "auth.identities" (user_id);
CREATE TABLE IF NOT EXISTS "auth.sessions" (
  id uuid PRIMARY KEY NOT NULL,
  user_id uuid NOT NULL REFERENCES "auth.users" (id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL, refreshed_at timestamptz,
  user_agent TEXT, ip TEXT, amr jsonb NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS "auth.sessions_user" ON "auth.sessions" (user_id);
CREATE TABLE IF NOT EXISTS "auth.refresh_tokens" (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  hash TEXT NOT NULL UNIQUE,
  session_id uuid NOT NULL REFERENCES "auth.sessions" (id) ON DELETE CASCADE,
  parent INTEGER,
  revoked boolean NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS "auth.refresh_tokens_session" ON "auth.refresh_tokens" (session_id);
CREATE TABLE IF NOT EXISTS "auth.one_time_tokens" (
  user_id uuid NOT NULL REFERENCES "auth.users" (id) ON DELETE CASCADE,
  kind TEXT NOT NULL, hash TEXT NOT NULL, created_at timestamptz NOT NULL,
  PRIMARY KEY (user_id, kind)
);
CREATE INDEX IF NOT EXISTS "auth.one_time_tokens_hash" ON "auth.one_time_tokens" (hash);
CREATE TABLE IF NOT EXISTS "auth.flow_state" (
  user_id uuid NOT NULL REFERENCES "auth.users" (id) ON DELETE CASCADE,
  method TEXT NOT NULL, challenge TEXT NOT NULL, challenge_method TEXT NOT NULL,
  code_hash TEXT UNIQUE, issued_at timestamptz,
  PRIMARY KEY (user_id, method)
);

CREATE TABLE IF NOT EXISTS "storage.buckets" (
  id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL UNIQUE,
  owner uuid, owner_id TEXT,
  created_at timestamptz NOT NULL DEFAULT (now()), updated_at timestamptz NOT NULL DEFAULT (now()),
  public boolean NOT NULL DEFAULT 0,
  file_size_limit bigint, allowed_mime_types jsonb,
  type TEXT NOT NULL DEFAULT 'STANDARD'
);
CREATE TABLE IF NOT EXISTS "storage.objects" (
  id uuid PRIMARY KEY NOT NULL DEFAULT (gen_random_uuid()),
  bucket_id TEXT NOT NULL REFERENCES "storage.buckets" (id),
  name TEXT NOT NULL,
  owner uuid, owner_id TEXT,
  created_at timestamptz NOT NULL DEFAULT (now()), updated_at timestamptz NOT NULL DEFAULT (now()),
  last_accessed_at timestamptz NOT NULL DEFAULT (now()),
  metadata jsonb, version TEXT, user_metadata jsonb,
  UNIQUE (bucket_id, name)
);
CREATE INDEX IF NOT EXISTS "storage.objects_lower" ON "storage.objects" (bucket_id, lower(name));
-- Only holds policies: private channels are checked against them.
CREATE TABLE IF NOT EXISTS "realtime.messages" (
  id uuid, topic TEXT, extension TEXT, event TEXT, payload jsonb, private boolean,
  inserted_at timestamptz, updated_at timestamptz
);
INSERT OR IGNORE INTO "gobibase.tables" (name, rls) VALUES
  ('storage.buckets', 1), ('storage.objects', 1), ('realtime.messages', 1);
