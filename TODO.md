# TODO (web-deploy-env source of truth)

> Prune completed items before committing this file.

## Deferred — asymmetric signed access tokens + JWKS

- **Status:** deferred; requires explicit operator direction before design or
  implementation. Do not add asymmetric signing or JWKS opportunistically.
- **Scope:** replace or supplement the current HMAC access-token signing with
  asymmetric keys (Ed25519/RSA) and a JWKS endpoint so resource services can
  verify access tokens locally without holding the signing secret. Includes key
  management and rotation, `kid` selection, JWKS publication and caching, token
  claim compatibility, revocation-delay policy (short TTL vs introspection),
  verifier libraries, and rollout. It must be thoroughly planned before
  implementation.
- **Why deferred:** HMAC + introspection is sufficient for the first-party
  backend services and gives immediate revocation. Asymmetric verification is a
  scale/decoupling change, not a prerequisite for the session model.
- **Capability tokens:** if capability-token verification moves to an edge or
  CDN verifier that cannot call the auth service per request, include that path
  in the same JWKS planning. Do not share the HMAC secret with verifiers; a
  verifier that can verify could also mint.

## Deferred — media serve default + backup

- **Status:** deferred; requires explicit operator prompting before design or
  implementation.
- **Scope:** a larger "default + backup" media-serving feature so stored
  background/asset references resolve to a currently configured variant (or a
  safe original/backup) at read time instead of pinning a derivative filename
  that an operator can remove from `MEDIA_VARIANTS`. Related audit finding:
  Audit 6 L7.
