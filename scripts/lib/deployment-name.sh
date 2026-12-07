#!/usr/bin/env bash
#
# scripts/lib/deployment-name.sh
#
# Shared deployment-name derivation for web-deploy-env scripts and parent
# projects. Source this file; it defines functions only and has no side effects.
#
#   deployment_name <directory-basename> <domain>
#
# The name is <directory-slug>-<domain-slug>-<hash8>. The hash covers the raw
# directory name and domain so distinct inputs that normalize to the same slug
# still produce different deployment names.

deployment_slug() {
    printf '%s' "$1" | tr '[:upper:]' '[:lower:]' \
        | sed -E 's/[^a-z0-9]+/-/g; s/^-+//; s/-+$//'
}

deployment_hash() {
    if ! command -v sha256sum >/dev/null 2>&1; then
        printf 'deployment-name: sha256sum is required\n' >&2
        return 1
    fi
    printf '%s\n%s' "$1" "$2" | sha256sum | cut -c1-8
}

deployment_name() {
    local directory="$1" domain="$2" directory_slug domain_slug hash
    directory_slug="$(deployment_slug "$directory")"
    domain_slug="$(deployment_slug "$domain")"
    hash="$(deployment_hash "$directory" "$domain")" || return 1
    printf '%s-%s-%s' "${directory_slug:-app}" "$domain_slug" "$hash"
}
