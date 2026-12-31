# Deployment Identity

One project directory is one deployment. `deploy.sh` derives a deployment name,
writes it to `.env`, and uses it to namespace the Compose project, networks,
containers, and built images so a host can run several deployments without
collisions.

## Trust domain

One deployment is one trust domain. It is not a security boundary between
mutually untrusted applications: a deployment's auth service supports its
configured clients and minter set, and co-hosted services scope data and
operations to verified clients, users, or content protection within that same
domain. Media namespaces/references, message `source_app` scoping and
`auth_sub`-keyed notification data, and speech's single-tenant endpoints are
workload scoping inside the deployment, not tenant isolation.

Run separate deployments (separate project directory, `DOMAIN`/tunnel, auth
data, service data, and backups) when applications must not trust each other.
The namespacing and isolation below apply to those separate deployments; see
[Multiple deployments on one host](host-multi-deployment.md).

## Derivation

```text
<directory-slug>-<domain-slug>-<hash8>
```

- **`directory-slug`** — basename of the project directory, lowercased, every run
  of non-alphanumeric characters replaced with `-`, leading/trailing `-` removed.
- **`domain-slug`** — the same normalization applied to `DOMAIN`.
- **`hash8`** — the first 8 hex characters of SHA-256 over the raw
  `<directory-basename>\n<DOMAIN>` pair.

Example: `web-starter-app` + `blog.example.com` →
`web-starter-app-blog-example-com-aabbe777`.

The hash exists because slug normalization is lossy: `foo.bar.com` and
`foo-bar.com` both become `foo-bar-com`, and `my_app` / `my-app` both become
`my-app`. Hashing the raw pair keeps those distinct. Hashes can theoretically
collide too; if Compose reports a project/name collision, verify `DOMAIN` (and
the project directory basename) first.

`deploy.sh` writes the result to `.env` as `DEPLOYMENT_NAME`. The directory name
and `DOMAIN` are fixed inputs for a deployment, so the stored value is a cached
identity, not a second source of truth: every `deploy.sh` run recomputes it and
replaces the line idempotently. Persisting it is what lets `docker compose`
commands run from any host shell — an export would only affect the shell that
ran the script. `down.sh` reads the same value.

## Pinned invocation

Every Compose call in `deploy.sh` and `down.sh` is built as one array:

```bash
compose_cmd=(
  docker compose
  -p "$DEPLOYMENT_NAME"
  -f "$PROJECT_DIR/docker-compose.yml"
  --project-directory "$PROJECT_DIR"
  --env-file "$PROJECT_DIR/.env"
)
```

`-p` is the single project identity and has higher precedence than
`COMPOSE_PROJECT_NAME`; the scripts do not export the latter. Absolute paths
keep the target stable from any working directory: Compose resolves a relative
`--env-file` against the current directory. Teardown (`down.sh`) omits
`--env-file` only when `.env` is absent, so a lost env file does not block
teardown when `DEPLOYMENT_NAME` is exported. The template's `name:` plus the
stored `.env` keep direct `docker compose` commands pointed at the same project.

## What is namespaced

| Scope | Name |
|---|---|
| Compose project | `<deployment>` (template `name:`) |
| Networks | `<deployment>_frontend`, `<deployment>_backend`, `<deployment>_egress` |
| Containers | `<deployment>-app-1`, `<deployment>-media-1`, … |
| Built images | `<IMAGE_REGISTRY>/<deployment>-app:latest`, `<IMAGE_REGISTRY>/<deployment>-caddy:latest`, `<IMAGE_REGISTRY>/<deployment>-media:latest`, `<IMAGE_REGISTRY>/<deployment>-auth:latest`, `<IMAGE_REGISTRY>/<deployment>-speech:latest`, `<IMAGE_REGISTRY>/<deployment>-message:latest` (default `IMAGE_REGISTRY=local`) |
| Labels | `com.web-deploy-env.{deployment,domain,managed,role}` |

Base images (`web-deploy-ts-base`, `web-deploy-go-base`, `web-deploy-dev-base`)
are shared by every deployment that uses the same `IMAGE_REGISTRY`; they carry no
deployment identity. `bootstrap.sh` builds them under the registry prefix, and
`deploy.sh` builds only the deployment-scoped service images on top of them.

`IMAGE_REGISTRY` prefixes both the base images and the final deployment-scoped
service images. Pushing to a remote registry is a separate step; `deploy.sh`
builds and runs the images on the host.

## Public origin and issuer

Every deployed form uses the same canonical public origin as its credential
issuer:

- Compose derives `PUBLIC_ORIGIN=https://${DOMAIN}` and passes the same value
  as `AUTH_ISSUER` to auth.
- K3s derives both from `publicOrigin` in values and the chart helpers.
- Remote-dev requires a valid `REMOTE_DEV_DOMAIN` before interpolation and
  sets the same origin for auth and consuming services.

[`services/go-authkit/origin`](../services/go-authkit/origin/origin.go) is the
shared validator/canonicalizer used by service config loaders. An origin is an
absolute `http` or `https` URL with a host and no path, query, fragment, or
userinfo. Canonicalization lowercases scheme/host, removes a trailing slash,
and omits the default port (`:80` for http, `:443` for https); non-default
ports remain part of the origin. Missing, empty, or malformed values fail
configuration load; there is no internal issuer fallback in any deployed form.

Changing the public origin (including changing `DOMAIN`) is a stop-all cutover,
not a rolling change: stop auth and all verifiers, reset/redeploy as documented
for the deployment form, then start them together with the new origin and
ignore old backups/schemas as applicable. Tokens minted with the old issuer are
invalid; users must authenticate once after the cutover. Do not run old and new
issuers concurrently.

## Assumptions

- **One deployment per project directory.** Two deployments are two directories
  (a clone or a `git worktree`); they do not share `.env*`, `data/`, or
  `backups/`.
- **Directory names are user-owned.** The basename is used as a readable prefix;
  no naming rule, enforcement, or migration is imposed.
- **`DOMAIN` is an identity input for `deploy.sh`.** It must be non-empty to
  derive `DEPLOYMENT_NAME`; its format is validated by the consuming
  Caddy/app/message/speech/auth processes. `TUNNEL_TOKEN` is not preflighted
  by scripts: cloudflared consumes and validates it. Host setup and
  `bootstrap.sh` do not need a domain; bootstrap may print a non-failing
  reminder. Runtime service config fails closed when the required public
  origin/issuer is missing or invalid.
- **Reusing a `DOMAIN`, or the same directory basename and `DOMAIN`, is
  configuration error the toolkit does not detect.**
- **The directory name and `DOMAIN` are fixed inputs.** `deploy.sh` treats them
  as the identity of the deployment, not as values to reconcile after the fact.
  **Stop the deployment (`./down.sh`) before changing `DOMAIN` or renaming the
  directory.** `deploy.sh` derives a new name and overwrites `DEPLOYMENT_NAME`,
  so the old Compose project, networks, containers, and tunnel are not torn down
  by the toolkit afterwards.
- **One tunnel per deployment.** Each deployment has its own `DOMAIN` and
  `TUNNEL_TOKEN`; the tunnel's service URL is always `http://caddy:80`, resolved
  on that deployment's own network.

## Direct Compose commands

After `./deploy.sh` has run once, `DEPLOYMENT_NAME` is in `.env`, so ordinary
commands work from any host shell:

```bash
docker compose ps
docker compose logs -f caddy
docker compose down
```

Run `./deploy.sh` first; before it has written the name, `docker compose` stops
at the required `DEPLOYMENT_NAME` interpolation.

## Related

- [README](../README.md) — service architecture and operation
- [`.env.example`](../deploy/compose/.env.example) — authoritative variable list
- [Cloudflare setup](cloudflare-setup.md) — one tunnel per deployment
- [Multiple deployments on one host](host-multi-deployment.md) — procedure and verification
