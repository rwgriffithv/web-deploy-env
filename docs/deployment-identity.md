# Deployment Identity

One project directory is one deployment in its selected mode. Compose and K3s
share one identity formula from the physical project-directory basename and the
effective `.env DOMAIN`; each mode uses that identity to namespace its own
resources. Run separate deployments with distinct basenames or domains; see
[Multiple deployments on one host](host-multi-deployment.md).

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

## Derivation (shared by Compose and K3s)

The single code owner is
[`scripts/lib/deployment-name.sh`](../scripts/lib/deployment-name.sh):

```text
DEPLOYMENT_NAME = <directory-slug>-<domain-slug>-<hash8>
```

- **Physical basename** — `deployment_project_basename` resolves the project
  directory with `pwd -P` and takes its basename. A symlinked checkout alias
  therefore resolves to the same physical basename and the same identity.
- **`directory-slug` / `domain-slug`** — lowercased with each run of
  non-alphanumeric characters replaced by `-`, and leading/trailing `-`
  removed. An empty slug falls back to `app`.
- **`hash8`** — the first 8 hex characters of SHA-256 over the raw
  `<directory-basename>\n<DOMAIN>` pair (not the slugs).
- **Full identity digest** — the NUL-delimited full SHA-256 of the raw
  basename and raw domain, used by K3s namespace/PV collision markers. NUL
  delimiting prevents concatenation ambiguity for unusual directory names.

Example: `example-app` + `blog.example.com` produces the same
`DEPLOYMENT_NAME` in Compose and K3s.

The only identity input guard is that effective `DOMAIN` is non-empty
(`deployment_domain_require`). There is no custom `DOMAIN`/`PUBLIC_ORIGIN`
syntax validation, lowercasing, or safe-subset check in lifecycle scripts: any
non-empty value passes through unchanged to identity/origin derivation and is
serialized where embedded (for example YAML Helm overrides via a standard
serializer). Canonical spelling is a single lowercase hostname without scheme,
path, or trailing slash; invalid spellings fail naturally in Caddy, Helm, and
consuming service configuration.

## Single domain and origin inputs

`DOMAIN` in the project `.env` is the only domain/origin owner for both modes:

- Compose declaratively derives `PUBLIC_ORIGIN=https://${DOMAIN}` (and the
  same issuer for auth/message/speech) through Compose interpolation.
- K3s derives `PUBLIC_ORIGIN` with `deployment_public_origin` and
  `k3s-runtime.sh` exports it once for auth-key scripts, Helm runtime override
  serialization, and deploy. Top-level K3s values-file `publicOrigin` is not
  part of the current schema and is rejected. The Helm chart requires the
  generated runtime override `values.publicOrigin`; a missing chart value fails
  render naturally with no chart-side or script-side fallback.
- `validators/k3s-parity.sh` verifies Compose interpolation and the shared shell
  helper agree for K3s-declared projects, and rejects stray K3s shell origin
  concatenation outside the two owner files.

`PUBLIC_ORIGIN` is HTTPS-only. Changing `DOMAIN` changes the issuer and
invalidates tokens minted under the old issuer; cut over by stopping the old
deployment, completing the identity-change lifecycle below, and starting the
new deployment.

## Persistence, precedence, and shell overrides

- Compose `deploy.sh` is the only Compose script that derives identity from the
  physical basename plus effective `DOMAIN`; it writes the result to `.env` as
  `DEPLOYMENT_NAME` after `.state/compose` validation and before Compose calls.
- K3s `k3s/bootstrap.sh` is the only K3s script that derives identity and
  persists `.env DEPLOYMENT_NAME`. Other K3s lifecycle scripts recompute identity
  read-only from the current physical basename and effective `DOMAIN` and ignore
  stale `.env DEPLOYMENT_NAME`.
- Compose auxiliary entrypoints (`down.sh`, `backup.sh`, `restore.sh`,
  `auth-keys-*.sh`) consume the cached `.env DEPLOYMENT_NAME` and do not
  recompute it after a `DOMAIN` edit. Teardown still works with a lost `.env`
  when `DEPLOYMENT_NAME` is exported; otherwise it derives from the current
  directory/`DOMAIN` so a fresh checkout can be torn down.
- An exported shell `DOMAIN` or `DEPLOYMENT_NAME` overrides `.env` for that
  invocation (shared `env.sh` parser precedence; empty is unset). Shell
  overrides are the operator's per-invocation responsibility: there is no
  stale-export detection. A Compose deploy with an exported `DOMAIN` persists
  the override-derived cache; unexported auxiliary commands then follow that
  cache until the next deploy. K3s recomputes on every invocation, so an
  exported `DOMAIN` affects every K3s script in that shell session.

## Intentional aliasing

Identity uses only the physical basename and `DOMAIN`; it does not encode the
full path and performs no alias detection. Two different directories with the
same basename and the same `DOMAIN` intentionally alias to the same Compose
project/names and the same K3s namespace/resource identity. That is useful for a
clone or worktree that intentionally replaces another checkout, but concurrent
independent deployments require a distinct basename or `DOMAIN`.

## What is namespaced

Compose:

| Scope | Name |
|---|---|
| Compose project | `<deployment>` (`-p` and template `name:`) |
| Networks | `<deployment>_frontend`, `<deployment>_backend`, `<deployment>_egress` |
| Containers | `<deployment>-app-1`, `<deployment>-media-1`, … |
| Built service images | `<IMAGE_REGISTRY>/<deployment>-<service>:latest` (default `IMAGE_REGISTRY=local`); only active services are built |
| Labels | `com.web-deploy-env.{deployment,domain,managed,role}` |
| Host backup timer | `web-deploy-backup-<deployment>.{service,timer}` (deploy-owned) |

Base images (`web-deploy-ts-base`, `web-deploy-go-base`,
`web-deploy-ts-build`, `web-deploy-go-build`, `web-deploy-dev-base`) are shared
under the registry prefix and carry no deployment identity.

K3s (`k3s-runtime.sh` projection):

- `K3S_RESOURCE_NAME` is `deployment_k8s_resource_name(DEPLOYMENT_NAME)`: the
  full `DEPLOYMENT_NAME` is used verbatim when it is already a valid DNS-1123
  label of at most 63 characters; otherwise the slug prefix is truncated to
  fit while preserving the `-hash8` suffix. Identity is unchanged.
- `NAMESPACE=<K3S_RESOURCE_NAME>`. Charts use `.Release.Namespace` in image
  references and all namespaced resources.
- Cluster-scoped PVs are `backup-pv-<resource>` and `media-pv-<resource>`
  (media only when selected).
- Deployment directories under the shared roots are
  `<backupExport>/<resource>`, `<authKeys>/<resource>`, and (when selected)
  `<mediaExport>/<resource>`.
- The OCI repository prefix is
  `<imageRegistry>/<resource>`, defaulting to
  `REGISTRY_HOST:5000/web-deploy/<resource>`.
- The host backup timer is
  `web-deploy-k3s-backup-<resource>.{service,timer}` on the declared timer host.
- The lifecycle lock and restore reports/markers use the namespace/resource
  name under `<web-deploy-env>/.state`.

## Collision markers, order, and recovery

K3s bootstrap refuses to adopt an existing namespace or derived PV whose
`web-deploy-env/deployment` label or `web-deploy-env/identity-digest`
annotation is missing or differs from the current identity. This protects
against an unrelated unmarked or foreign object or a different deployment that
projects to the same resource name. Namespace creation is the first
cluster-mutating bootstrap step; PV and directory guards follow before any
workload or image mutation. Recovery is an operator action: inspect the
existing namespace/PV/export directory, confirm the owning deployment, and
either reuse the matching identity or remove the stale/foreign resources with
its own teardown before bootstrapping the new identity. Scripts never delete or
rewrite unmarked resources.

## Identity changes and teardown

An identity change (renaming the project directory or editing `DOMAIN`) is a
full lifecycle change, not a rolling update. Stop the old deployment, then run a
complete operator teardown (`down.sh`; for K3s `k3s/down.sh` plus removal of
old timer/PV/namespace/deployment directories as appropriate), re-run host
setup if needed, re-bootstrap, and re-deploy. Scripts do not clean up
old-configuration resources after a new identity is derived. Compose backup
data and K3s pgBackRest/media/key backup export data remain portable across
identities and domains after copying them into the new target's backup storage
and completing restore placement preflight; cross-mode restore (Compose backup
into K3s or vice versa) remains unsupported.

## Direct Compose commands

After Compose `deploy.sh` has persisted `DEPLOYMENT_NAME`, ordinary commands
work from any host shell:

```bash
docker compose ps
docker compose logs -f caddy
docker compose down
```

Run `./deploy.sh` first; before it writes the name, `docker compose` stops at
the required `DEPLOYMENT_NAME` interpolation.

## Related

- [README](../README.md) — service architecture and operation
- [`.env.example`](../deploy/compose/.env.example) — authoritative variable list
- [`scripts/lib/deployment-name.sh`](../scripts/lib/deployment-name.sh) — code owner
- [Cloudflare setup](cloudflare-setup.md) — one tunnel per deployment
- [Multiple deployments on one host](host-multi-deployment.md) — procedure and verification
- [K3s Fleet](k3s-fleet.md) — K3s identity projection and storage roots
