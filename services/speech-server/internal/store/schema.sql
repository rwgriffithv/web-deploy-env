CREATE TABLE IF NOT EXISTS schema_meta (
  id SMALLINT PRIMARY KEY CHECK (id = 1),
  seeded_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS settings_version (
  id SMALLINT PRIMARY KEY CHECK (id = 1),
  version BIGINT NOT NULL DEFAULT 0,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS phrase_profiles (
  id TEXT PRIMARY KEY CHECK (id = lower(id)),
  label TEXT NOT NULL,
  is_enabled BOOLEAN NOT NULL,
  phrases_json JSONB NOT NULL CHECK (jsonb_typeof(phrases_json) = 'array'),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS capability_claims (
  jti TEXT PRIMARY KEY,
  subject TEXT NOT NULL,
  session_key TEXT NOT NULL,
  owner TEXT NOT NULL,
  claim_token TEXT NOT NULL,
  lease_expires_at TIMESTAMPTZ NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS capability_claims_session_key_idx ON capability_claims (session_key);
CREATE INDEX IF NOT EXISTS capability_claims_subject_idx ON capability_claims (subject, lease_expires_at);
CREATE INDEX IF NOT EXISTS capability_claims_lease_idx ON capability_claims (lease_expires_at);

CREATE TABLE IF NOT EXISTS session_cap_global (
  id SMALLINT PRIMARY KEY CHECK (id = 1)
);

CREATE TABLE IF NOT EXISTS session_cap_subjects (
  subject TEXT PRIMARY KEY
);

CREATE TABLE IF NOT EXISTS rate_limit_buckets (
  scope TEXT NOT NULL,
  key TEXT NOT NULL,
  window_start TIMESTAMPTZ NOT NULL,
  window_end TIMESTAMPTZ NOT NULL,
  count INTEGER NOT NULL CHECK (count >= 0),
  PRIMARY KEY (scope, key)
);

CREATE INDEX IF NOT EXISTS rate_limit_buckets_window_end_idx ON rate_limit_buckets (window_end);
