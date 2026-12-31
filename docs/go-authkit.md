# go-authkit

`go-authkit` is the shared Go backend library for services that integrate with
[`auth-server`](auth-server.md). It owns the JWT, JWKS, capability, identity,
HTTP credential, purpose-contract, and capability-verification primitives so
every backend verifies credentials the same way, plus the process-local
fixed-window rate limiter shared by deployment services.

It is a general library, not an internal helper of `auth-server`: `auth-server`,
`media-server`, `speech-server`, `message-server`, and any other Go backend in
a deployment that consumes `auth-server` can import it. The library is
backend-only. It does not
issue credentials, store private keys, manage sessions, or make application
authorization decisions; callers decide which roles, scopes, or operations a
verified identity may use.

## Quick start

The module requires the Go version pinned in `services/go-authkit/go.mod` and has no third-party dependencies. Add it to the
consumer's `go.mod` and point the replace at the checked-out `go-authkit`
directory:

```go
require github.com/rwgriffithv/web-deploy-env/services/go-authkit v0.0.0

// Relative to the consumer's go.mod. The services in this repository are
// siblings of go-authkit; another backend points into its web-deploy-env
// submodule instead.
replace github.com/rwgriffithv/web-deploy-env/services/go-authkit => ../go-authkit
```

Docker builds must copy `services/go-authkit/` alongside the service, as
[`docker/Dockerfile.go-service`](../docker/Dockerfile.go-service),
[`services/media-server/Dockerfile`](../services/media-server/Dockerfile), and
[`services/speech-server/Dockerfile`](../services/speech-server/Dockerfile) do.

Create one verifier per service process and reuse it. The shared `verifier`
owns issuer discovery, JWKS caching, purpose allowlisting, local or
introspection verification, identity pairing, and schema validation:

```go
package authverify

import (
	"context"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/verifier"
)

func New(authServiceURL, jwksURL string, contract authContract) (*verifier.Verifier, error) {
	return verifier.New(verifier.Options{
		Contract:       contract, // service-owned contract.Contract
		Audience:       contract.Audience,
		AuthServiceURL: authServiceURL,
		JWKSURL:        jwksURL,
		ClockSkew:      30 * time.Second,
	})
}

func check(ctx context.Context, v *verifier.Verifier, raw string) error {
	claims, err := v.Verify(ctx, raw, "media_read", "media_upload")
	if err != nil {
		return err // errors.Is(err, verifier.ErrUnavailable) selects the 503 class
	}
	_ = claims // service grant layer applies purpose and principal-kind policy
	return nil
}
```

Callers own request header parsing with [`httpauth`](#httpauth), and service
`internal/authcap` packages wrap the shared verifier with grant extraction and
error envelopes. Constructing a verifier performs no network I/O; issuer and
JWKS discovery happen lazily on the first capability check. A verifier per
request defeats caching and must not be created.

Run the library suite from the `go-authkit` directory:

```bash
cd web-deploy-env/services/go-authkit
GOWORK=off go test ./...
```

## Packages

| Package | Purpose |
| --- | --- |
| [`jwt`](../services/go-authkit/jwt/) | EdDSA JWS signing and verification; token claim checks. |
| [`jwks`](../services/go-authkit/jwks/) | JWKS fetch, validation, caching, failure cooldown, and key lookup. |
| [`capability`](../services/go-authkit/capability/) | Capability claim schema, claim validation, and principal identity encoding. |
| [`contract`](../services/go-authkit/contract/) | Versioned purpose contracts published by resource services. |
| [`client`](../services/go-authkit/client/) | Bounded auth HTTP client for config discovery and capability introspection. |
| [`httpauth`](../services/go-authkit/httpauth/) | Canonical HTTP `Authorization` parsing and constant-time secret comparison. |
| [`verifier`](../services/go-authkit/verifier/) | Shared capability verification pipeline and error classification. |
| [`ratelimit`](../services/go-authkit/ratelimit/) | Process-local bounded fixed-window bucket mechanics for service rate limits. |

Treat the exported identifiers as the supported surface. Unexported internals
may change with the repository's Go services.

### `jwt`

`jwt` implements the EdDSA-only JWS profile used by auth tokens. It has no key
storage: callers provide a `Signer` or `KeySource`.

- `Sign(signer, header, claims)` sets `alg=EdDSA` and the active `kid`; the
  default `typ` is `JWT`.
- `Verify(source, raw, options)` rejects unsafe headers (`jku`, `x5u`, `jwk`,
  `crit`, `enc`), requires Ed25519/EdDSA and a valid `kid`, rejects
  non-canonical base64url segments (padding, non-zero trailing bits, embedded
  newlines), and requires `token_use`, `jti`, `sub`, `iat`, `nbf`, and `exp`
  with consistent timestamps. Optional `Issuer`, `Audience`, `Purpose`,
  `TokenUse`, and `Typ` values are checked when set; issuer matching ignores a
  trailing slash. `Leeway` applies to time claims, and `MaxTokenBytes`
  defaults to 8192.
- `ErrInvalid` covers malformed or unacceptable tokens. `ErrUnknownKID` wraps it
  and signals that the verifier should refresh its key set once.
- `NewID()` returns a random RFC 4122 v4 UUID for `jti` and `sid` values.

The token wire profile is owned by
[Access tokens and JWKS](auth-server.md#access-tokens-and-jwks); capability
claims are described in [Capability tokens](auth-server.md#capability-tokens).

### `jwks`

`jwks` fetches, validates, and caches public Ed25519 JWKS documents. `Cache`
implements `jwt.KeySource`.

- `NewCache(url, opts...)` creates a cache for one JWKS URL.
- `Ensure(ctx)` loads the key set when it is empty or past its cache lifetime.
  During a failure cooldown it returns `ErrUnavailable` without an HTTP fetch;
  expired keys are discarded and never served.
- `Refresh(ctx, force)` reloads the key set. A non-forced refresh is a no-op
  while the cache is fresh. A refresh inside the failure cooldown returns
  `ErrUnavailable` without fetching. A forced refresh while the cache is fresh
  and inside the successful-refresh cooldown returns `ErrRefreshCooldown`.
- `PublicKey(kid)` returns a loaded key, or `nil, false` before the first fetch
  or for an unknown `kid`. It is a raw lookup and does not check freshness;
  callers must complete `Ensure` or a successful `Refresh` before trusting a
  returned key. The shared verifier follows that rule and never accepts expired
  keys.
- `FetchedAt()` reports when the key set was last successfully fetched or
  revalidated; `ExpiresAt()` reports when it stops being fresh. Both are zero
  before the first successful fetch.
- `Parse(raw)` validates a JWKS document; `Thumbprint(public)` computes the
  RFC 7638 `kid` for an Ed25519 public key.

| Option | Default | Behavior |
| --- | --- | --- |
| `WithHTTPClient(client)` | 5-second-timeout client | Replaces the HTTP client; `nil` is ignored. |
| `WithMaxAge(maxAge)` | 5 minutes | Fallback cache lifetime when the response has no usable `Cache-Control` max-age. Values are capped at 5 minutes; non-positive values are ignored. |
| `WithCooldown(cooldown)` | 30 seconds | Fixed interval for both forced refreshes after a successful fetch and retries after a failed fetch. Non-positive values are ignored. |
| `WithClock(now)` | `time.Now` | Clock used for cache lifetime, cooldown, and timestamp comparisons; mainly for deterministic tests. `nil` is ignored. |

The cache state machine separates successful attempts from failures:

- Only completed upstream failures (transport, non-200 status, oversized body,
  parse) set the failure timestamp. A completed success (`200` or `304`) clears
  it. Attempt timestamps are recorded on completion, so a slow fetch starts its
  cooldown when the result is known. A caller-context cancellation does not
  poison the failure cooldown and can be retried by the next caller.
- `Ensure` returns nil while the cached key set is fresh, so a failed forced
  refresh does not block tokens whose cached key is still valid. When the set
  is empty or stale, `Ensure` refetches (including `no-store`/`max-age=0`
  responses), unless the failure cooldown is active.
- During the failure cooldown, stale and forced refreshes fail closed with
  `ErrUnavailable` and no HTTP request. A forced refresh while the cache is
  fresh and inside the successful-refresh cooldown returns `ErrRefreshCooldown`
  without fetching.
- Refreshes are serialized; waiters recheck state after acquiring the lock.

`WithMaxAge` and `WithCooldown` stay configurable for consumers that need
tighter bounds. A response `Cache-Control: max-age` takes precedence over the
configured fallback and is itself capped at 5 minutes; `no-store` expires the
cache immediately. Conditional requests use the response `ETag`, and a `304 Not
Modified` extends the lifetime without replacing the keys.

The cache fetches only from its configured URL, never from token-supplied URLs,
keeps only public keys, rejects unsupported key types, and requires each `kid`
to be the key's RFC 7638 thumbprint. Fetches are bounded to 1 MiB and use a
5-second timeout when the caller's context has no deadline. The cache is safe
for concurrent use.

Errors:

- `ErrUnavailable` wraps fetch, status, size, parse, and cooldown failures.
- `ErrRefreshCooldown` reports a forced refresh attempted while the cache is
  fresh inside the successful-refresh cooldown.

### `capability`

`capability` defines the flat claim-schema subset shared by auth and resource
services. It validates data; it does not issue tokens or make authorization
decisions.

- `ParseSchema(raw)` decodes one strict JSON schema; `ValidateSchema(schema)`
  checks an already-decoded schema.
- `ValidateClaims(schema, claims)` enforces required, declared, and reserved
  claim rules.
- `Schema`, `Property`, `MaxClaimBytes` (4096), and `MaxClaimProperties` (32)
  define the supported shape.

Supported property types are `string`, `integer`, `number`, and `boolean`, with
optional `enum`, `minimum`, `maximum`, `minLength`, `maxLength`, `pattern`, and
`format` constraints. Formats are `uuid`, `date-time`, and `uri`. Reserved JWT
claims cannot be declared as custom claims; `scope` is intentionally **not**
reserved because capability custom claims live in the nested `claims` object,
so resource contracts such as message's `message_group_manage` may define a
scoped `scope` claim (`owned`/`all`).

The package also owns the capability principal encoding used by auth mint,
auth introspection, and every service verifier:

- `MaxIdentityLength` (128 bytes, including the prefix) and `ValidVisible`
  bound non-empty visible UTF-8 values with no control or whitespace.
- `UserSubject(authSub)` and `ClientSubject(clientID)` construct the
  `user:<sub>` and `client:<clientID>` principal forms.
- `ValidatePrincipal(subject, sessionID)` enforces the pair invariant:
  `user:` principals require a non-empty visible `sid`, while `client:`
  principals require an empty `sid`. It returns `PrincipalKind` and does not
  decide whether a route accepts that kind.
- `ErrInvalidPrincipal` reports any violation of these rules.

Service grant layers retain principal-kind policy: media accepts paired user
and client grants as its purposes allow, message requires `user:`, and speech
endpoints require session-minted user grants.

The capability protocol and purpose rules are owned by
[Capability tokens](auth-server.md#capability-tokens).

### `contract`

`contract` defines the versioned purpose contract a resource service publishes
to the deployment seed. The service owns the contract; the seed copies it into
auth and fails on drift. The package performs no file or network I/O.

`Contract.Validate()` requires a positive version, a non-empty audience, at
least one purpose, unique purpose names, purpose audiences matching the
contract audience, valid TTL bounds, a positive mint rate, and a parseable
claim schema. Each service's `authcontract` owns its exact wire version and
purpose set (message version 3; media and speech version 1); version is not
restricted to one globally.

Media's contract is the worked example; see
[Media Server](media-server.md).

### `client`

`client` is the bounded auth HTTP client used by Go backend services. It handles
config discovery and capability introspection and never logs raw tokens.

- `New(baseURL, serviceToken)` creates a client with a 5-second default timeout.
- `GetConfig(ctx)` returns the issuer (normalized and validated as an
  `http`/`https` origin) and the JWKS URL.
- `IntrospectCapability(ctx, token, audience, purpose)` posts a capability
  introspection request.
- `ServiceError` reports a non-2xx response with its status and body fields.
  Its `Error()` text includes only the status and never the response body, so
  error logs cannot leak upstream payloads.

Responses are capped at 1 MiB. Callers should still apply their own timeout and
error policy. The service token is a deployment secret and must stay
server-side. Endpoint details are owned by
[Sessions and self-service API](auth-server.md#sessions-and-self-service-api).

### `httpauth`

`httpauth` owns HTTP credential parsing and constant-time secret comparison for
service management tokens and capability credentials.

- `ParseAuthorization(header, scheme)` returns `(token, Result)` where `Result`
  is `NoMatch`, `Malformed`, or `OK`.
- `EqualSecret(a, b)` compares secrets in constant time.

Parsing rules are canonical for `Bearer`, `Capability`, and `Upload` schemes:

- Multiple `Authorization` field values are malformed.
- Leading and trailing ASCII SP/HTAB OWS is trimmed; scheme matching is
  case-insensitive.
- A matching scheme must be followed by exactly one non-empty opaque credential
  containing only visible ASCII (`0x21`-`0x7E`). Extra fields, tabs or spaces
  inside the credential, empty credentials, and Unicode whitespace or control
  characters are malformed.
- An absent header or a single header with a different scheme is `NoMatch`.

Each service maps results to its existing route error envelope. Query-string
capability parameters and WebSocket bearer subprotocols remain service-owned.

### `verifier`

`verifier` is the shared capability verification pipeline. Services retain
only grant extraction, purpose allowlists, principal-kind policy, and error
envelopes.

- `New(Options)` validates required values and skew, validates the contract,
  parses every purpose claim schema, constructs the JWKS cache and auth client,
  and fails when any purpose requires introspection but no introspection secret
  is configured. It performs no network I/O.
- `Options` includes `Contract`, explicit `Audience` (`authcontract.Audience`
  for media/message, `cfg.AuthAudience` for speech), `AuthServiceURL`,
  `JWKSURL`, optional `IntrospectionSecret`, `ClockSkew`, `HTTPClient`,
  `Now`, and `IssuerRetryDelay` (default 5 seconds).
- `Verify(ctx, token, allowedPurposes...) (*jwt.Claims, error)` requires at
  least one allowed purpose and a token of at most 8192 bytes. It peeks the
  unverified purpose only to select the contract purpose and check the
  allowlist, then uses either local JWT verification or auth introspection as
  declared by that purpose. Both paths validate the principal pair, visible
  `client_id`/`jti`, and the purpose claim schema.
- Local verification resolves and caches the issuer (`/config`, with retry
  delay), ensures a fresh JWKS key set, verifies typ/issuer/audience/purpose/
  token-use/times, and performs one forced JWKS refresh on an unknown `kid`.
- Introspection verifies purpose, audience, time bounds, identity, and schema.
  Transport, non-2xx, timeout, and malformed-response failures are unavailable;
  `active:false` and invalid active payloads are invalid.
- Errors are classified into two classes only: `ErrInvalid` for malformed,
  expired, mismatched, schema/identity-invalid, or still-unknown-kid tokens
  inside the successful-refresh cooldown; `ErrUnavailable` for issuer/JWKS
  fetch failures, failure-cooldown blocks, and introspection availability
  failures. Services map `ErrUnavailable` to their 503 envelope without adding
  `Retry-After`.

The verifier never logs tokens or response bodies. Current service contracts
keep `requireIntrospection:false` / `revocable:false` (TTL-only); media retains
its optional introspection secret surface, and message/speech add none until a
purpose explicitly opts in.

### `ratelimit`

`ratelimit` owns the mechanical fixed-window bucket behavior shared by the
deployment services. Callers own key composition, policy, live settings reads,
and response mapping; see [Service Protection](service-protection.md#shared-limiter).

- `New()` returns an empty limiter. Its sweep clock starts on the first `Hit`
  call, and all time is supplied by the caller.
- `Hit(key, limit, window, maxEntries, now)` records one attempt and returns
  `Result{Allowed, ResetAt}`. The result intentionally exposes no limit,
  remaining count, or reset headers for callers to leak.
- `Reset(key)` drops a bucket, for example after a successful login clears a
  failed-attempt window.

Inputs are normalized defensively: a non-positive limit becomes `1`, a
non-positive window becomes one second, and a non-positive max-entries bound
becomes `1`. Expired entries are swept at most once per minute on hits.
Inserting a new key at capacity removes expired entries first, then evicts
other entries until below the bound; it never evicts the caller's current key.

The limiter is process-local and resets on restart. It is not a distributed
limiter and makes no cross-replica guarantees. Auth, media, and message use it
for rate buckets; speech uses it for edge per-IP buckets while keeping its
synthesis domain gate in `speech-server`. It has no third-party dependencies.

## Design boundaries

- Backend-only: never bundle the library or its tokens into browser code.
- No key generation, private-key storage, or JWKS serving; `auth-server` owns
  signing keys and publishes the public set.
- No account, session, or role database access; identity and app authorization
  remain with `auth-server` and the consuming application.
- No authorization policy: verification answers "who is calling?", not "what
  may they do here?".
- No OIDC, third-party identity providers, or a shared verification service.

## Development

```bash
cd web-deploy-env/services/go-authkit
gofmt -l .
GOWORK=off go vet ./...
GOWORK=off go test -race ./...
GOWORK=off staticcheck ./...
```

The module has no third-party dependencies; its tests use only the standard
library and local `httptest` servers.
