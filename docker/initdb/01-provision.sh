#!/usr/bin/env bash
#
# Current-shape PostgreSQL role/database provisioning. This is the single
# owner of logical database and login-role names. It is idempotent and only
# creates/ensures roles and empty logical databases; it never inspects,
# migrates, or upgrades application schemas.
#
# Required env:
#   AUTH_DB_PASSWORD, MEDIA_DB_PASSWORD, MESSAGE_DB_PASSWORD,
#   SPEECH_DB_PASSWORD, APP_DB_PASSWORD
# Optional connection env (standard libpq): PGHOST, PGPORT, PGUSER,
#   PGPASSWORD, PGDATABASE. The login role resolves from PGUSER, then
#   POSTGRES_USER (the Compose postgres container), then postgres. Passing the
#   username explicitly keeps init scripts working when the image runs under
#   an arbitrary --user UID that has no passwd entry.
set -euo pipefail

psql_cmd() {
    psql -q -v ON_ERROR_STOP=1 --no-psqlrc --no-password \
        --username "${PGUSER:-${POSTGRES_USER:-postgres}}" "$@"
}

require_password() {
    local name="$1"
    [[ -n "${!name:-}" ]] || {
        printf 'initdb: required environment variable %s is empty\n' "$name" >&2
        exit 1
    }
}

ensure_role() {
    local role="$1" password="$2"
    psql_cmd --dbname postgres \
        --set=role="$role" \
        --set=password="$password" <<'SQL'
SELECT format(
  'DO $do$ BEGIN
     IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %L) THEN
       CREATE ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT;
     END IF;
   END $do$;
   ALTER ROLE %I WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT PASSWORD %L;
   REVOKE ALL ON DATABASE postgres FROM %I;',
  :'role', :'role', :'role', :'password', :'role'
) \gexec
SQL
}

ensure_database() {
    local db="$1" role="$2"
    psql_cmd --dbname postgres \
        --set=db="$db" \
        --set=role="$role" <<'SQL'
SELECT format('CREATE DATABASE %I OWNER %I', :'db', :'role')
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = :'db')
\gexec
SELECT format('ALTER DATABASE %I OWNER TO %I', :'db', :'role')
\gexec
SELECT format('REVOKE ALL ON DATABASE %I FROM PUBLIC', :'db')
\gexec
SELECT format('GRANT CONNECT, TEMPORARY ON DATABASE %I TO %I', :'db', :'role')
\gexec
SQL
}

for spec in \
    "auth_app:auth:AUTH_DB_PASSWORD" \
    "media_app:media:MEDIA_DB_PASSWORD" \
    "message_app:message:MESSAGE_DB_PASSWORD" \
    "speech_app:speech:SPEECH_DB_PASSWORD" \
    "app_app:app:APP_DB_PASSWORD"; do
    IFS=: read -r role db password_env <<<"$spec"
    require_password "$password_env"
    ensure_role "$role" "${!password_env}"
    ensure_database "$db" "$role"
done

printf 'initdb: provisioned roles and logical databases\n'
