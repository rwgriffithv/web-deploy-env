# go-authkit

`go-authkit` is the shared Go backend library for services that integrate with
[`auth-server`](auth-server.md). It owns the JWT, JWKS, capability, and purpose
contract primitives so every backend verifies credentials the same way, plus
the process-local fixed-window rate limiter shared by deployment services.

It is a general library, not an internal helper of `auth-server`: `auth-server`,
`media-server`, `speech-server`, `message-server`, and any other Go backend in
a deployment that consumes `auth-server` can import it. The library is
backend-only. It does not
issue credentials, store private keys, manage sessions, or make application
authorization decisions; callers decide which roles, scopes, or operations a
verified identity may use.

## Quick start

The module requires Go 1.27.5 and has no third-party dependencies. Add it to the
consumer's `go.mod` and point the replace at the checked-out `go-authkit`
directory:

```go
require github.com/rwgriffithv/web-deploy-env/go-authkit v0.0.0

// Relative to the consumer's go.mod. The services in this repository are
// siblings of go-authkit; another backend points into its web-deploy-env
// submodule instead.
replace github.com/rwgriffithv/web-deploy-env/go-authkit => ../go-authkit
```

Docker builds must copy `go-authkit/` alongside the service, as
[`templates/Dockerfile.go-service`](../templates/Dockerfile.go-service),
[`media-server/Dockerfile`](../media-server/Dockerfile), and
[`speech-server/Dockerfile`](../speech-server/Dockerfile) do.

Create one cache per auth issuer and reuse it. A cache per request defeats the
purpose of caching the key set:

```go
package authverify

import (
	"context"
	"errors"
	"time"

	"github.com/rwgriffithv/web-deploy-env/go-authkit/jwks"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"
)

type Verifier struct {
	cache  *jwks.Cache
	issuer string
}

func NewVerifier(jwksURL, issuer string) *Verifier {
	return &Verifier{
		cache: jwks.NewCache(jwksURL,
			jwks.WithMaxAge(5*time.Minute),
			jwks.WithCooldown(30*time.Second),
		),
		issuer: issuer,
	}
}

func (v *Verifier) Verify(ctx context.Context, raw string) (*authkitjwt.Claims, error) {
	if err := v.cache.Ensure(ctx); err != nil {
		return nil, err
	}
	options := authkitjwt.VerifyOptions{
		Issuer:   v.issuer,
		TokenUse: "access",
		Typ:      "at+jwt",
	}
	claims, err := authkitjwt.Verify(v.cache, raw, options)
	if errors.Is(err, authkitjwt.ErrUnknownKID) && v.cache.Refresh(ctx, true) == nil {
		claims, err = authkitjwt.Verify(v.cache, raw, options)
	}
	return claims, err
}
```

Run the library suite from the `go-authkit` directory:

```bash
cd web-deploy-env/go-authkit
GOWORK=off go test ./...
```

## Packages

| Package | Purpose |
| --- | --- |
| [`jwt`](../go-authkit/jwt/) | EdDSA JWS signing and verification; token claim checks. |
| [`jwks`](../go-authkit/jwks/) | JWKS fetch, validation, caching, and key lookup. |
| [`capability`](../go-authkit/capability/) | Capability claim schema and claim validation. |
| [`contract`](../go-authkit/contract/) | Versioned purpose contracts published by resource services. |
| [`client`](../go-authkit/client/) | Bounded auth HTTP client for config discovery and capability introspection. |
| [`ratelimit`](../go-authkit/ratelimit/) | Process-local bounded fixed-window bucket mechanics for service rate limits. |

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
- `Refresh(ctx, force)` reloads the key set. A forced refresh inside the
  cooldown returns `ErrRefreshCooldown`; a non-forced refresh is a no-op while
  the cache is fresh.
- `PublicKey(kid)` returns a loaded key, or `nil, false` before the first fetch
  or for an unknown `kid`.
- `FetchedAt()` reports when the key set was last successfully fetched or
  revalidated; `ExpiresAt()` reports when it stops being fresh. Both are zero
  before the first successful fetch.
- `Parse(raw)` validates a JWKS document; `Thumbprint(public)` computes the
  RFC 7638 `kid` for an Ed25519 public key.

| Option | Default | Behavior |
| --- | --- | --- |
| `WithHTTPClient(client)` | 5-second-timeout client | Replaces the HTTP client; `nil` is ignored. |
| `WithMaxAge(maxAge)` | 5 minutes | Fallback cache lifetime when the response has no usable `Cache-Control` max-age. Values are capped at 5 minutes; non-positive values are ignored. |
| `WithCooldown(cooldown)` | 30 seconds | Minimum interval between forced refreshes. Non-positive values are ignored. |

`WithMaxAge` and `WithCooldown` stay configurable for consumers that need
tighter bounds. A response `Cache-Control: max-age` takes precedence over the
configured fallback and is itself capped at 5 minutes; `no-store` expires the
cache immediately. Conditional requests use the response `ETag`, and a `304 Not
Modified` extends the lifetime without replacing the keys.

The cache fetches only from its configured URL, never from token-supplied URLs,
keeps only public keys, rejects unsupported key types, and requires each `kid`
to be the key's RFC 7638 thumbprint. Fetches are bounded to 1 MiB and use a
5-second timeout when the caller's context has no deadline. The cache is safe
for concurrent use, and refreshes are serialized.

Errors:

- `ErrUnavailable` wraps fetch, status, size, and parse failures.
- `ErrRefreshCooldown` reports a forced refresh attempted inside the cooldown.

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

The capability protocol and purpose rules are owned by
[Capability tokens](auth-server.md#capability-tokens).

### `contract`

`contract` defines the versioned purpose contract a resource service publishes
to the deployment seed. The service owns the contract; the seed copies it into
auth and fails on drift. The package performs no file or network I/O.

`Contract.Validate()` requires version 1, a non-empty audience, at least one
purpose, unique purpose names, purpose audiences matching the contract
audience, valid TTL bounds, a positive mint rate, and a parseable claim schema.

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
- `ServiceError` reports a non-2xx response with its status and body.

Responses are capped at 1 MiB. Callers should still apply their own timeout and
error policy. The service token is a deployment secret and must stay
server-side. Endpoint details are owned by
[Sessions and self-service API](auth-server.md#sessions-and-self-service-api).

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
cd web-deploy-env/go-authkit
gofmt -l .
GOWORK=off go vet ./...
GOWORK=off go test -race ./...
GOWORK=off staticcheck ./...
```

The module has no third-party dependencies; its tests use only the standard
library and local `httptest` servers.
