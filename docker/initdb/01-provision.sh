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

roles_file="${INITDB_ROLES_FILE:-/etc/web-deploy/initdb.roles}"
command -v grep >/dev/null 2>&1 || true
[[ -f "$roles_file" ]] || {
    printf 'initdb: roles file not found: %s\n' "$roles_file" >&2
    exit 1
}
line_no=0
declare -A seen_roles=() seen_dbs=() seen_passwords=()
role_count=0
while IFS= read -r line || [[ -n "$line" ]]; do
    line_no=$((line_no + 1))
    line="${line%$'\r'}"
    [[ -n "$line" ]] || {
        printf 'initdb: roles file %s line %d is empty (comments/blank lines are not allowed)\n' "$roles_file" "$line_no" >&2
        exit 1
    }
    if [[ ! "$line" =~ ^([A-Za-z_][A-Za-z0-9_]*):([A-Za-z_][A-Za-z0-9_]*):([A-Za-z_][A-Za-z0-9_]*)$ ]]; then
        printf 'initdb: malformed roles file line %d in %s (expected role:database:passwordEnv)\n' "$line_no" "$roles_file" >&2
        exit 1
    fi
    role="${BASH_REMATCH[1]}"
    db="${BASH_REMATCH[2]}"
    password_env="${BASH_REMATCH[3]}"
    [[ -z "${seen_roles[$role]:-}" ]] || {
        printf 'initdb: duplicate role %s in %s\n' "$role" "$roles_file" >&2
        exit 1
    }
    [[ -z "${seen_dbs[$db]:-}" ]] || {
        printf 'initdb: duplicate database %s in %s\n' "$db" "$roles_file" >&2
        exit 1
    }
    [[ -z "${seen_passwords[$password_env]:-}" ]] || {
        printf 'initdb: duplicate password env %s in %s\n' "$password_env" "$roles_file" >&2
        exit 1
    }
    seen_roles["$role"]=1
    seen_dbs["$db"]=1
    seen_passwords["$password_env"]=1
    role_count=$((role_count + 1))
    require_password "$password_env"
    ensure_role "$role" "${!password_env}"
    ensure_database "$db" "$role"
done <"$roles_file"
(( role_count > 0 )) || {
    printf 'initdb: roles file %s contains no active roles\n' "$roles_file" >&2
    exit 1
}

printf 'initdb: provisioned %d active role(s) and logical database(s)\n' "$role_count"
