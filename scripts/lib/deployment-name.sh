#!/usr/bin/env bash
#
# scripts/lib/deployment-name.sh
#
# Single owner for shared deployment identity, origin derivation, the
# Kubernetes-safe projection, and the NUL-delimited collision digest. Source
# this file; it defines functions only and has no side effects.
#
#   deployment_project_basename <project-dir>
#       Resolve the physical directory and print its basename.
#   deployment_domain_require [domain]
#       Shared non-empty identity guard for effective DOMAIN. No other custom
#       DOMAIN/PUBLIC_ORIGIN syntax validation is performed.
#   deployment_public_origin <domain>
#       Print https://<domain> (Cloudflare Tunnel is HTTPS-only).
#   deployment_name <directory-basename> <domain>
#       <directory-slug>-<domain-slug>-<hash8>.
#   deployment_identity_digest <directory-basename> <domain>
#       Full SHA-256 over NUL-delimited raw basename and raw domain.
#   deployment_k8s_resource_name <deployment-name>
#       DNS-1123 label projection <=63 chars preserving -<hash8>; identity is
#       unchanged and the input is returned verbatim when already valid.

deployment_slug() {
    printf '%s' "$1" | tr '[:upper:]' '[:lower:]' \
        | sed -E 's/[^a-z0-9]+/-/g; s/^-+//; s/-+$//'
}

deployment_project_basename() {
    local dir="${1:?deployment_project_basename: directory required}"
    local physical
    physical="$(cd -- "$dir" && pwd -P)" || return 1
    basename -- "$physical"
}

deployment_domain_require() {
    local domain="${1:-${DOMAIN:-}}"
    if [[ -z "$domain" ]]; then
        printf 'deployment-name: effective DOMAIN must be non-empty; set DOMAIN in .env (or export it for this invocation).\n' >&2
        return 1
    fi
}

deployment_public_origin() {
    local domain="${1:-${DOMAIN:-}}"
    deployment_domain_require "$domain" || return 1
    printf 'https://%s' "$domain"
}

deployment_hash() {
    if ! command -v sha256sum >/dev/null 2>&1; then
        printf 'deployment-name: sha256sum is required\n' >&2
        return 1
    fi
    printf '%s\n%s' "$1" "$2" | sha256sum | cut -c1-8
}

deployment_identity_digest() {
    local directory="${1:?deployment_identity_digest: basename required}"
    local domain="${2:?deployment_identity_digest: domain required}"
    if ! command -v sha256sum >/dev/null 2>&1; then
        printf 'deployment-name: sha256sum is required\n' >&2
        return 1
    fi
    printf '%s\0%s' "$directory" "$domain" | sha256sum | cut -d' ' -f1
}

deployment_name() {
    local directory="$1" domain="$2" directory_slug domain_slug hash
    directory_slug="$(deployment_slug "$directory")"
    domain_slug="$(deployment_slug "$domain")"
    hash="$(deployment_hash "$directory" "$domain")" || return 1
    printf '%s-%s-%s' "${directory_slug:-app}" "$domain_slug" "$hash"
}

deployment_k8s_resource_name() {
    local name="${1:?deployment_k8s_resource_name: deployment name required}"
    local dns_label='^[a-z0-9]([-a-z0-9]*[a-z0-9])?$'
    if (( ${#name} >= 1 && ${#name} <= 63 )) && [[ "$name" =~ $dns_label ]]; then
        printf '%s' "$name"
        return 0
    fi
    local suffix="${name: -9}"
    local prefix=""
    if [[ "$suffix" =~ ^-[0-9a-f]{8}$ ]]; then
        prefix="${name:0:${#name}-9}"
    else
        # Names without the shared -hash8 suffix are projected deterministically.
        if ! command -v sha256sum >/dev/null 2>&1; then
            printf 'deployment-name: sha256sum is required\n' >&2
            return 1
        fi
        prefix="$name"
        suffix="-$(printf '%s' "$name" | sha256sum | cut -c1-8)"
    fi
    prefix="$(deployment_slug "$prefix")"
    local budget=$((63 - ${#suffix}))
    if (( ${#prefix} > budget )); then
        prefix="${prefix:0:budget}"
    fi
    prefix="${prefix%-}"
    local result="${prefix}${suffix}"
    if (( ${#result} < 1 || ${#result} > 63 )) || [[ ! "$result" =~ $dns_label ]]; then
        printf 'deployment-name: unable to project Kubernetes resource name from %q\n' "$name" >&2
        return 1
    fi
    printf '%s' "$result"
}
