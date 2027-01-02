#!/usr/bin/env bash
#
# scripts/reconcile-refs.sh <compose-command...>
#
# Read-only cross-service restore reference reconciliation. Discovers every
# auth-subject reference column (auth_sub or *_auth_sub) in the active
# database services (app and selected optional services) and compares its
# non-empty values with auth.users.sub. Auth is always active/core. It never
# mutates data and exits 1 when any drift is reported.
#
# Modes:
#   compose  (default)  Pass the pinned Compose command as positional args.
#   kubectl             Set RECONCILE_PSQL_MODE=kubectl, RECONCILE_NAMESPACE,
#                       and RECONCILE_PG_POD (no positional args).
#
# Active optional services:
#   RECONCILE_SELECTED_OPTIONAL  Space-separated selected optional service IDs
#                                (default empty = core-only: app + auth).
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
CATALOG="${RECONCILE_CATALOG:-${SUBMODULE_DIR}/deploy/service-catalog.json}"

# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/catalog.sh"

usage() {
    cat <<'USAGE'
Usage: reconcile-refs.sh [--] <compose-command> [args...]
       RECONCILE_PSQL_MODE=kubectl reconcile-refs.sh

Report-only cross-service auth-subject reference reconciliation. Discovers
auth-subject reference columns in the active app/auth/selected-optional
databases and compares non-empty values with auth.users.sub. Never mutates
data; exits 1 when drift or an incomplete audit is reported.

Environment:
  RECONCILE_PSQL_MODE=compose|kubectl   Backend (default compose)
  RECONCILE_SELECTED_OPTIONAL           Space-separated selected optional IDs
  RECONCILE_CATALOG                     Service catalog path override
  POSTGRES_USER=postgres                Database user
  RECONCILE_KUBECTL_BIN=kubectl         Kubectl binary (kubectl mode)
  RECONCILE_NAMESPACE                  Namespace (required in kubectl mode)
  RECONCILE_PG_POD                     PostgreSQL pod name (required in kubectl mode)
  RECONCILE_POSTGRES_USER              Database user override (kubectl mode)

Options:
  -h, --help                           Show this help and exit
USAGE
}

PSQL_MODE="${RECONCILE_PSQL_MODE:-compose}"
POSTGRES_USER="${POSTGRES_USER:-postgres}"
compose_cmd=()
collect_compose=false

while [[ $# -gt 0 ]]; do
    if [[ "$collect_compose" == true ]]; then
        compose_cmd+=("$1")
        shift
        continue
    fi
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        --)
            collect_compose=true
            shift
            ;;
        -*)
            printf 'Unknown option: %s\n' "$1" >&2
            exit 2
            ;;
        *)
            if [[ "$PSQL_MODE" == "kubectl" ]]; then
                printf 'Unknown argument: %s\n' "$1" >&2
                exit 2
            fi
            collect_compose=true
            compose_cmd+=("$1")
            shift
            ;;
    esac
done

case "$PSQL_MODE" in
    compose)
        if (( ${#compose_cmd[@]} == 0 )); then
            printf 'usage: reconcile-refs.sh <compose-command> [args...]\n' >&2
            exit 2
        fi
        ;;
    kubectl)
        [[ -n "${RECONCILE_NAMESPACE:-}" ]] ||
            { printf 'reconcile-refs: RECONCILE_NAMESPACE is required in kubectl mode\n' >&2; exit 2; }
        [[ -n "${RECONCILE_PG_POD:-}" ]] ||
            { printf 'reconcile-refs: RECONCILE_PG_POD is required in kubectl mode\n' >&2; exit 2; }
        ;;
    *)
        printf 'reconcile-refs: unsupported RECONCILE_PSQL_MODE: %s\n' "$PSQL_MODE" >&2
        exit 2
        ;;
esac

# Derive the active audited database set from catalog metadata and the
# invocation selection. Auth is the reference set (core, always active).
# shellcheck disable=SC2086 # space-separated optional IDs are split deliberately
read -r -a SELECTED_OPTIONAL <<<"${RECONCILE_SELECTED_OPTIONAL:-}"
catalog_require "$CATALOG" ||
    { printf 'reconcile-refs: invalid service catalog %s\n' "$CATALOG" >&2; exit 2; }
catalog_validate_selection "$CATALOG" "${SELECTED_OPTIONAL[@]}" ||
    { printf 'reconcile-refs: invalid selected optional services: %s\n' "${RECONCILE_SELECTED_OPTIONAL:-}" >&2; exit 2; }
mapfile -t AUDITED_DB_SERVICES < <(catalog_active_db_services "$CATALOG" "${SELECTED_OPTIONAL[@]}") ||
    { printf 'reconcile-refs: cannot derive active database services from catalog\n' >&2; exit 2; }
AUDITED_SERVICES=()
for svc in "${AUDITED_DB_SERVICES[@]}"; do
    [[ -n "$svc" && "$svc" != "auth" ]] || continue
    AUDITED_SERVICES+=("$svc")
done

work="$(mktemp -d "${TMPDIR:-/tmp}/reconcile-refs.XXXXXX")"
trap 'rm -rf "$work"' EXIT

psql_query() {
    local db="$1" sql="$2"
    if [[ "$PSQL_MODE" == "kubectl" ]]; then
        local kubectl_bin="${RECONCILE_KUBECTL_BIN:-kubectl}"
        local namespace="$RECONCILE_NAMESPACE"
        local pod="$RECONCILE_PG_POD"
        local pg_user="${RECONCILE_POSTGRES_USER:-$POSTGRES_USER}"
        "$kubectl_bin" -n "$namespace" exec -i "$pod" -c database -- \
            psql -At -v ON_ERROR_STOP=1 -U "$pg_user" -d "$db" -c "$sql" 2>/dev/null || return 1
        return 0
    fi
    "${compose_cmd[@]}" exec -T postgres psql -At -v ON_ERROR_STOP=1 \
        -U "$POSTGRES_USER" -d "$db" -c "$sql" 2>/dev/null || return 1
}

# Auth subjects are the reference set. If auth DB/users is absent, report that
# the check could not establish the reference set (still read-only).
if ! psql_query auth "SELECT sub FROM users" >"${work}/auth_subs" 2>/dev/null; then
    printf 'reconcile-refs: auth.users not available; cannot verify cross-service references.\n' >&2
    exit 1
fi
LC_ALL=C sort -u "${work}/auth_subs" -o "${work}/auth_subs"

drift=0
check_db_columns() {
    local db="$1"
    local columns
    if ! columns="$(psql_query "$db" "SELECT table_schema || '.' || table_name || '|' || column_name FROM information_schema.columns WHERE table_schema NOT IN ('pg_catalog','information_schema') AND (column_name = 'auth_sub' OR column_name LIKE '%\\_auth\\_sub' ESCAPE '\\') ORDER BY table_schema, table_name, column_name")"; then
        printf 'reconcile-refs: failed to discover auth reference columns in database %s.\n' "$db" >&2
        return 1
    fi
    [[ -n "$columns" ]] || return 0
    local entry schema_table table column refs missing count
    while IFS= read -r entry; do
        [[ -n "$entry" ]] || continue
        schema_table="${entry%%|*}"
        column="${entry#*|}"
        local schema="${schema_table%%.*}"
        table="${schema_table#*.}"
        refs="${work}/refs-${db}"
        local qschema="${schema//\"/\"\"}" qtable="${table//\"/\"\"}" qcolumn="${column//\"/\"\"}"
        if ! psql_query "$db" "SELECT DISTINCT \"${qcolumn}\" FROM \"${qschema}\".\"${qtable}\" WHERE \"${qcolumn}\" IS NOT NULL AND \"${qcolumn}\" <> ''" >"$refs"; then
            printf 'reconcile-refs: failed to query %s.%s.%s.%s.\n' "$db" "$schema" "$table" "$column" >&2
            return 1
        fi
        LC_ALL=C sort -u "$refs" -o "$refs"
        missing="$(LC_ALL=C comm -23 "$refs" "${work}/auth_subs" | grep -v '^$' || true)"
        if [[ -n "$missing" ]]; then
            count="$(printf '%s\n' "$missing" | wc -l | tr -d ' ')"
            printf 'DRIFT: %s.%s.%s.%s has %s unreferenced auth subject(s)\n' \
                "$db" "$schema" "$table" "$column" "$count"
            drift=1
        fi
    done <<<"$columns"
}

for svc in "${AUDITED_SERVICES[@]}"; do
    check_db_columns "$svc" ||
        { printf 'reconcile-refs: reference audit incomplete (%s).\n' "$svc" >&2; exit 1; }
done

if (( drift == 0 )); then
    printf 'reconcile-refs: clean (no unreferenced auth subjects found in: auth %s)\n' "${AUDITED_SERVICES[*]}"
    exit 0
fi
printf 'reconcile-refs: drift reported; operator sign-off required before exposing traffic\n' >&2
exit 1
