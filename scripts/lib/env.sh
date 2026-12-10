#!/usr/bin/env bash
#
# scripts/lib/env.sh
#
# Shell-environment-aware .env loader. Source this file; it defines functions
# only and has no side effects.
#
#   load_env [file]      Export KEY=value pairs that the shell has not set.
#   env_value <file> <key>
#                        Print the value of KEY's last assignment, or fail when
#                        that assignment is unset or empty. (A later empty
#                        assignment clears an earlier value, matching load_env's
#                        "empty is unset" rule.)
#   env_has_key <file> <key>
#                        Return success when KEY has any assignment, including
#                        an empty one.
#
# Values already present in the shell (exported or not) win; .env only fills
# variables that are unset. This matches the precedence in env-standards.md §6
# and Docker Compose's interpolation behavior.

# Parse one line into ENV_KEY/ENV_VALUE. Returns 1 for blank lines, comments,
# and lines without a simple KEY=value shape. A fully quoted value ends at its
# closing quote, so an inner " #" is data and a trailing comment is ignored.
parse_env_line() {
    local line="$1" rest
    ENV_KEY=""
    ENV_VALUE=""
    line="${line%$'\r'}"
    # Skip blank lines and full-line comments.
    [[ "$line" =~ ^[[:space:]]*$ ]] && return 1
    [[ "$line" =~ ^[[:space:]]*# ]] && return 1
    # Trim leading whitespace and an optional `export`.
    line="${line#"${line%%[![:space:]]*}"}"
    [[ "$line" == export[[:space:]]* ]] && line="${line#export}"
    line="${line#"${line%%[![:space:]]*}"}"
    # Only KEY=value lines are accepted; a bare word is not a variable.
    [[ "$line" == *=* ]] || return 1
    ENV_KEY="${line%%=*}"
    # Only accept simple shell identifiers.
    [[ "$ENV_KEY" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || return 1
    ENV_VALUE="${line#*=}"
    ENV_VALUE="${ENV_VALUE#"${ENV_VALUE%%[![:space:]]*}"}"
    if [[ "$ENV_VALUE" == \"* ]]; then
        rest="${ENV_VALUE:1}"
        ENV_VALUE="${rest%%\"*}"
    elif [[ "$ENV_VALUE" == \'* ]]; then
        rest="${ENV_VALUE:1}"
        ENV_VALUE="${rest%%\'*}"
    else
        # Unquoted values may carry a comment: `KEY=value # note` or
        # `KEY= # note`. A leading `#` is a comment, so the value is empty.
        if [[ "$ENV_VALUE" == \#* ]]; then
            ENV_VALUE=""
        else
            ENV_VALUE="${ENV_VALUE%%[[:space:]]#*}"
            ENV_VALUE="${ENV_VALUE%"${ENV_VALUE##*[![:space:]]}"}"
        fi
    fi
    return 0
}

load_env() {
    local file="${1:-.env}" line loaded=" "
    [[ -f "$file" ]] || return 0
    while IFS= read -r line || [[ -n "$line" ]]; do
        parse_env_line "$line" || continue
        # The shell wins over .env (empty is unset). A value this function
        # loaded from the file is not a shell value, so a later assignment in
        # the same file replaces it, matching Compose and the Node parser.
        case "$loaded" in
            *" $ENV_KEY "*) ;;
            *) [[ -n "${!ENV_KEY:-}" ]] && continue ;;
        esac
        if [[ -z "$ENV_VALUE" ]]; then
            unset "$ENV_KEY"
        else
            export "$ENV_KEY=$ENV_VALUE"
        fi
        case "$loaded" in
            *" $ENV_KEY "*) ;;
            *) loaded+="$ENV_KEY " ;;
        esac
    done < "$file"
}

env_value() {
    local file="${1:?}" key="${2:?}" line value=""
    [[ -f "$file" ]] || return 1
    while IFS= read -r line || [[ -n "$line" ]]; do
        parse_env_line "$line" || continue
        [[ "$ENV_KEY" == "$key" ]] || continue
        value="$ENV_VALUE"
    done < "$file"
    value="${value#"${value%%[![:space:]]*}"}"
    value="${value%"${value##*[![:space:]]}"}"
    [[ -n "$value" ]] || return 1
    printf '%s' "$value"
}

env_has_key() {
    local file="${1:?}" key="${2:?}" line
    [[ -f "$file" ]] || return 1
    while IFS= read -r line || [[ -n "$line" ]]; do
        parse_env_line "$line" || continue
        [[ "$ENV_KEY" == "$key" ]] && return 0
    done < "$file"
    return 1
}
