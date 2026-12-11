# TODO (web-deploy-env source of truth)

> Prune completed items before committing this file.

## Auth-server redesign — asymmetric signing + JWKS

- **Status:** planning; owned by the parent project's
  `docs/tmp/PLAN-auth-redesign.md` (temporary path; promote to committed
  architecture docs when approved). Implementation is gated on the full
  architecture session. Do not add asymmetric signing or JWKS piecemeal before
  that plan is approved.
- **Scope:** replace the current HMAC access-token signing with asymmetric keys
  (Ed25519/RSA) and a JWKS endpoint so resource services and edge verifiers can
  validate access and capability tokens locally without holding the signing
  secret. Includes key management and rotation, `kid` selection, JWKS
  publication and caching, token claim compatibility, revocation-delay policy
  (short TTL vs introspection/revocation list), verifier libraries, and rollout.
- **Why now:** the operator directed a full auth-server redesign with JWKS as a
  first-class requirement. It resolves the HMAC-secret-sharing problem and
  makes capability-token verification practical for the storage/edge proxy.
- **Guardrail:** never share the HMAC secret with verifiers; a verifier that can
  verify could also mint. The redesign removes HMAC for access/capability tokens
  rather than distributing it.

## Deferred — media serve default + backup

- **Status:** deferred; requires explicit operator prompting before design or
  implementation.
- **Scope:** a larger "default + backup" media-serving feature so stored
  background/asset references resolve to a currently configured variant (or a
  safe original/backup) at read time instead of pinning a derivative filename
  that an operator can remove from `MEDIA_VARIANTS`. Related audit finding:
  Audit 6 L7.

## Deferred — Node 26 runtime upgrade

- **Status:** deferred; next infrastructure plan.
- **Scope:** upgrade `Dockerfile.ts-base` from `node:22.22.3` to Node 26 LTS,
  update the CI `node-version` and devcontainer base, rebuild
  `web-deploy-ts-base`, and keep `@types/node` 26.
- **Why:** the app runs Node 22 (Maintenance LTS, EOL 2027-04-30) while
  `@types/node` is 26, so Node 26-only APIs would typecheck but fail at
  runtime. Node 26 is Active LTS (EOL 2029-04-30).
- **Guardrail:** change the base image in this submodule, bump the parent
  pointer, and run the full matrix; do not edit the submodule from the parent.
