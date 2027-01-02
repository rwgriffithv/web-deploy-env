# Lifecycle Scripts

- **Date:** 2027-01-02
- **Status:** Implemented
- **Rules:** `agent-dev-env/rules/scripting.md`, `agent-dev-env/rules/env.md`,
  `agent-dev-env/rules/migration.md`.

## Context

The toolkit lifecycle scripts share a pipeline (`setup-host.sh → bootstrap.sh →
deploy.sh`, orchestrated by the parent `setup.sh`) with explicit ownership:
bootstrap owns stable configuration/state and deploy owns runtime artifacts.
Compose is the mandatory single-host baseline for every project; K3s is an
optional mode declared solely by canonical `<project-root>/k3s-values.yaml`.

## Script shapes and action-name layout

| Shape | Contract | Examples |
|---|---|---|
| Stage script | One lifecycle stage; convergent | `setup-host.sh`, `bootstrap.sh`, `deploy.sh`, `down.sh`, `k3s/setup-host.sh`, `k3s/bootstrap.sh`, `k3s/deploy.sh`, `k3s/down.sh` |
| Operational tool | Repeatable but not convergent; own safety guards | `backup.sh`, `restore.sh`, `k3s/backup.sh`, `k3s/restore.sh`, `auth-keys-*.sh`, `k3s/auth-keys-*.sh` |
| Stack facade | Optional multi-command stack | `agent-dev-env/scripts/remote-dev.sh` |
| Orchestrator | Ordered delegation only | parent `setup.sh`, `k3s/fleet.sh` |

Action-name layout:

- `scripts/validators/`: standalone current-state validators
  (`compose-deploy.sh`, `k3s-parity.sh`, `deploy-contract.sh`,
  `caddy-policy.sh`, `image-lineage.sh`). They validate current projects,
  renders, files, and structural contracts and may be invoked by CI or
  operators.
- `scripts/k3s/`: K3s lifecycle and auth-key stage scripts.
- project-root symlinked scripts: Compose/shared lifecycle entrypoints
  (`deploy.sh`, `down.sh`, `backup.sh`, `restore.sh`, `auth-keys-*.sh`) plus
  setup/bootstrap invoked from the toolkit path.
- `scripts/lib/`: function-only shared libraries and Python helpers.
- `scripts/tests/`: shell regression/fixture tests for scripts, libraries, and
  validators; they may invoke validators, but validators never invoke tests.

Scripts are invoked at their current paths with no wrapper or symlink
indirection and no lifecycle `--check` flags.

## Bootstrap vs deploy ownership

| Phase | Bootstrap (`bootstrap.sh`, `k3s/bootstrap.sh`) | Deploy (`deploy.sh`, `k3s/deploy.sh`) |
|---|---|---|
| Env files | Copy-on-create `.env`, `.env.app`, `.env.auth`, `.env.seed` for every project/mode; optional `.env.<service>`/secrets/DSNs/tokens only when that service is selected; preserve existing values and never delete deselected files; `k3s/bootstrap.sh` also persists derived `.env DEPLOYMENT_NAME` | Never runs env-init and never rewrites `.env` except Compose `deploy.sh` writing the derived `DEPLOYMENT_NAME` cache after `.state/compose` validation |
| Selection/stable state | Compose: renders bounded `.state/compose/{selection.yml,Caddyfile,initdb.roles,stamp.json}` from current Compose root/catalog; K3s: validates canonical declaration/selection parity, creates namespaces/PVs/deployment dirs/locks and stable Secrets/ConfigMaps/initdb owner roles | Consumes/verifies bootstrap-owned state read-only; fails closed before mutation when missing/stale; no regeneration |
| Host data config | Host data directories and permissions (Compose); cluster-scoped PVs, derived directories, auth-key lock (K3s); preflight probe checks | Verifies prerequisites read-only |
| Runtime artifacts | Compose base images; no workloads, no host backup timer | Active images/digests (Compose build/start; K3s build/push/digest resolution), PGO PostgresCluster + initdb Job, Helm platform/app releases/workloads, Compose stack run + standardized seed execution, and per-deployment host backup timer reconciliation last |

Stable env/secret/selection changes require `bootstrap` then `deploy`;
editing `.state/compose` inputs or K3s `composition.services` without rerunning
bootstrap fails closed. Compose lifecycle scripts never inspect K3s values or
invoke K3s declaration validation. K3s lifecycle scripts call the shared
lightweight `k3s-config.sh` declaration validator directly before mutation.

Optional service selection (`media`, `message`, `speech`) may be empty
(core-only) or any valid subset; auth/app/seed are core. Standardized seed is
mandatory: Compose roots always include `services/seed.yml`, `.env.seed` is
always created/used, `deploy.sh` always runs seed, and K3s always renders/runs
the app seed Job. There is no seed-omission path.

## Shared libraries

Function-only libraries live in `web-deploy-env/scripts/lib/`; callers keep
`set -euo pipefail` and pass their own paths and command arrays.

| Library | Responsibility |
|---|---|
| `logging.sh` | `info`, `success`, `warn`, `fail`, `section`; `warn`/`fail` to stderr |
| `docker.sh` | Docker, Compose, and image helpers; `compose_literal_images`; `dockerfile_arg_default` |
| `base-images.sh` | Shared toolkit base-image build order: production `web-deploy-ts-base`, `web-deploy-go-base`, `web-deploy-ts-build`, `web-deploy-go-build`, then development-only `web-deploy-dev-base`; K3s production builds use only the production subset; honors caller `FORCE_OVERWRITE` |
| `host-guard.sh` | Host-only guard |
| `env.sh` | Shared read-only parser/loader (`parse_env_line`, `load_env`, `env_value`, `env_has_key`); shell precedence and empty-is-unset |
| `env-init.sh` | `random_hex`, `persist_env_value`, `ensure_env_secret`, `ensure_deployment_env_db_dsn`, copy-on-create helpers, and shared `init_deployment_env_files` selection-aware env initializer used by Compose and K3s bootstrap |
| `deployment-name.sh` | Single shared identity/origin/projection/collision owner for Compose and K3s (physical basename + `.env DOMAIN`; `PUBLIC_ORIGIN=https://${DOMAIN}`; NUL-delimited identity digest; DNS-1123 `K3S_RESOURCE_NAME` projection) |
| `catalog.sh` | Sole sourceable catalog validation/metadata query API (`deploy/service-catalog.json`): selection closure, active services/DBs/roles/images/routes/jobs, env-init plan, storage/data-dir expectations, listener budget, K3s role/topology metadata, helper modes |
| `compose_state.py` | Compose root parser (`include:` block mapping), bounded `.state/compose` renderer/validator (`selection.yml`, filtered shared `Caddyfile`, `initdb.roles`, `stamp.json` last), toolkit-copy predicate, and the single shared filtered-Caddyfile renderer used by Compose bootstrap and K3s deploy |
| `state.sh` / `state_helper.py` | Atomic mode-600 JSON reset records/restore reports/target markers/queries; strict K3s/Compose manifest schema validator (exact per-form top-level allowlist, canonical sorted active DB inventory, release-only `writingRelease`, key archive always, conditional media fields/artifacts, exact active `imageDigests` keys, unknown/inapplicable rejection, no deployment/domain/path binding) |
| `backup-config.sh` | Single `.env` backup-policy parser/validator for both modes: systemd `EnvironmentFile` intersection grammar (plain `KEY=value`, no export/quotes/escapes/inline comments/continuation), defaults/bounds, period/retention/max-bytes normalization |
| `backup-state.sh` | Shared pre/post-capture free-space formula, newest-set/live estimate, catalog-derived DB selection, and restore-report helpers |
| `lifecycle-lock.sh` | Shared per-deployment lock (`lifecycle-<key>.lock`, mode 600) serializing deploy, schema reset, backup, and restore |
| `key-ops.sh` / `auth-key-script.sh` / `k3s-auth-key-script.sh` | Shared key-operation lock/run-state/archive capture, provision validation/no-op and Secret-heal helpers, and deployment-specific one-shot vehicles |
| `health.sh` | Compose health wait (`ps --all`) |
| `project-root.sh` | Project-root resolution from invocation path |
| `data-dir.sh` | Host data-directory validation |
| `services.sh` | Compose service-set projection and host data-service lookup helpers used by lifecycle scripts |
| `k3s-config.sh` | Mandatory pinned-`yq` strict documented-YAML-subset parser/validator and catalog-derived queries; rejects unsupported top-level K3s values-file `publicOrigin`/`backup`; shared lightweight K3s lifecycle declaration validator (canonical declaration, shape/strict subset, optional selection/seed parity vs Compose root; no Docker/Helm) |
| `k3s-runtime.sh` | Shared K3s runtime setup: canonical `<project>/k3s-values.yaml` resolver, `.env` load, shape/selection/backup validation, identity/origin recomputation, role/path/export/UID exports, host normalization; top-level K3s shell origin concatenation forbidden outside owner pair |
| `k3s-ops.sh` | Shared K3s helpers: exact b64/dry-run Secret/ConfigMap compare/apply/prune, bootstrap-state stamp write/verify, namespace/PV marker ensure/verify, pinned helper/probe Pod rendering and verification, initdb owner ConfigMap roles renderer, helper `with_media`/`backup_only` mount contract, image digest/repo prefix resolution, preflight prerequisite gate |
| `k3s-readiness.sh` / `k3s-idempotency.sh` | Declared-node registered/Ready checks and waits; generic file compare/atomic replacement helpers |
| `host-timer.sh` | Compose and per-deployment K3s host systemd backup oneshot/timer rendering (literal canonicalized paths, `EnvironmentFile=.env`, `--values`, period from shared backup config), compare-before-write, enable/disable/remove convergence, changed-only reload/restart, exactly-one-active-timer verification, timer-host guard |
| `k3s-fleet.sh` | Fleet schema/profile parsing, resolution/precedence, topology/values preflight, strict SSH/local transport builders, allowlist/exclusion validation, stage policy; published usage in [`k3s-fleet.md`](k3s-fleet.md) |

### Compose identity and state

Compose `deploy.sh` is the only Compose entrypoint that derives identity from
the physical project basename and effective `.env DOMAIN`, validates
`.state/compose`, writes `.env DEPLOYMENT_NAME`, and reconciles the host backup
timer. Compose auxiliaries (`down.sh`, `backup.sh`, `restore.sh`, auth-key
scripts) validate `.state/compose` where applicable and consume the cached
`DEPLOYMENT_NAME` without recomputing after a `DOMAIN` edit; `down.sh` keeps a
lost-`.env` fallback when teardown identity is available. Every Compose call
uses one pinned array: `-p <project>`, absolute `-f`, `--project-directory`,
and `--env-file` when it exists. `COMPOSE_PROJECT_NAME` is not exported.

K3s scripts recompute identity from the physical basename and effective
`DOMAIN` on every invocation; only `k3s/bootstrap.sh` persists the derived cache
to `.env`. K3s lifecycle state lives under `<web-deploy-env>/.state`.

### Env initialization

`bootstrap.sh`, `k3s/bootstrap.sh` (through the shared
`init_deployment_env_files` helper), and `remote-dev.sh init` create real env
files from examples only when absent, atomically, mode `600`, verbatim from
the example(s). Required active assignments ship empty; optional/generated
values are commented with generation markers. Generated secrets and database
passwords/DSNs fill their commented/empty assignment in place only when
missing/empty and never overwrite non-empty values. Optional service files and
secrets are created only when selected; omitted optional values are never
sanitized or shadowed. Existing env files are never overwritten, merged,
migrated, or repaired (except the documented parent additive `.env.app`/
`.env.seed` key step and the derived `DEPLOYMENT_NAME` cache writers).

`.env.app` and `.env.seed` are intentionally co-owned: a new `.env.app`
combines the toolkit template then the parent `.env.example` guidance verbatim;
a new `.env.seed` uses the parent `.env.seed.example` verbatim when present,
falling back to the toolkit template. The app loads only `.env.app`; the seed
job loads `.env.app` then `.env.seed`.

`k3s/bootstrap.sh` materializes app-only managed content values from the
effective `.env`/shell environment into the stable `app-runtime-secrets`
Secret. When `message` is selected, `MESSAGE_CONTENT_KEY` is required;
optional `MESSAGE_CONTENT_PREVIOUS_KEYS` and `MESSAGE_CONTENT_MAX_KEYS` are
projected only when non-empty, while empty/unset optional values are omitted so
the consuming application applies its own defaults. Exact-map Secret
convergence prunes stale keys, and the bootstrap-state stamp records the
projected key set; changing these stable values requires running
`k3s/bootstrap.sh` then `k3s/deploy.sh`. The consuming application owns managed
content key validation and rotation policy.

Consumer-owned configuration is validated by the consuming process/Compose
model, not by lifecycle scripts. Scripts check only non-empty `DOMAIN` for
identity and script-owned safety/path invariants. Service URL behavior is owned
by `agent-dev-env/rules/env.md` and the service configuration owners: required
`AUTH_SERVICE_URL` fails at consumer config when empty; optional
`MEDIA_SERVICE_URL`/`MESSAGE_SERVICE_URL`/`SPEECH_SERVICE_URL` empty/unset
means absent/unconfigured with no hardcoded cluster-host defaults.

### Base image rebuilds

Local base images are `:latest` only: there are no image version tags or a
release process. `scripts/lib/base-images.sh` owns the dependency order
(`web-deploy-ts-base`, `web-deploy-go-base`, `web-deploy-ts-build`,
`web-deploy-go-build`, then `web-deploy-dev-base`). Compose
`bootstrap.sh`/`setup-host.sh` build all five when missing, while K3s
`deploy.sh` builds/preloads only the production lineage and never requires
`web-deploy-dev-base`; existing images are skipped unless `--force` is passed.
`k3s/bootstrap.sh` does not build images. Pulling toolkit updates is manual:
review changes and run `bootstrap.sh --force` (or the matching `--force`
lifecycle path).

### Schema reset and restore lifecycle contract

`deploy.sh --reset-schemas <list>` and `k3s/deploy.sh --reset-schemas <list>`
run the same `scripts/lib/schema-reset.sh` orchestration with thin form
adapters. The confirmation contract is one owner:

- Interactive TTY: operator must type exactly `reset <targets>` (targets
  space-separated in the given order).
- Non-interactive: requires shell-only `RESET_SCHEMAS_CONFIRM="reset <targets>"`;
  missing/wrong fails closed; values from `.env` or other env files are ignored.
- Destructive reset runs under the shared lifecycle lock, refuses while
  application workloads are running, writes a mode-600 `in-progress` JSON record
  before any drop, updates `failed` on error/signal or `complete` on success,
  and aborts before any drop when the pre-reset backup fails. Partial
  drop/initdb reruns are idempotent. K3s asserts exactly one ready PGO primary.
- Target/DB/role names come from `deploy/service-catalog.json`; targets must be
  present in the deployment selection. State roots are `<project>/.state`
  (Compose) and `<web-deploy-env>/.state` (K3s).

Restore (`restore.sh`/`k3s/restore.sh`) is strictly offline data-only
replacement; its preconditions, explicit-backup requirement, lock/marker/report
schema, manifest/catalog validation, artifact placement, report-only reconcile,
same-mode-only boundary, and no-start/no-deploy/no-seed contract are owned by
[`docs/backup-restore.md`](backup-restore.md). K3s restore selects data
placement through the target deployment and has no namespace override; `--drill`
requires a separate deployment project directory, explicit canonical live
project context (`K3S_LIVE_PROJECT_DIR` + `K3S_LIVE_VALUES_FILE` with live `.env
DOMAIN`), and a drill target with no active backup timer.

### Copy vs. symlink

`--copy` applies only to declarative shared artifacts managed by the toolkit
(the Compose file, Caddyfile, `.dockerignore`, devcontainer templates). Utility
lifecycle scripts linked by bootstrap (`deploy`, `down`, `backup`, `restore`,
auth-key scripts) and optional `remote-dev.sh` plus shared skills are always
symlinked. `setup-host.sh` runs before bootstrap exists and is invoked from the
toolkit path, so it is not linked into the project root. Env files are created
from examples, not copied as artifacts. The root `Dockerfile` is parent-owned:
bootstrap symlinks a default template only when no root Dockerfile exists and
never overwrites an existing symlink or regular file. `Caddyfile.app` is
parent-owned and never managed.

### Validator contract and K3s prerequisites

Standalone validators live in `scripts/validators/` and are current-state-only:
they validate current inputs, real renders, required current files, and current
structural contracts. They are not regression tests (those live in
`scripts/tests/`) and must never search the repository, docs, comments, tests,
or history for old/removed/vestigial references or maintain obsolete-identifier
deny-lists (per `agent-dev-env/rules/migration.md`). Post-change stale-reference
documentation audits are one-off uncommitted verification, not repository
scripts, package entries, or CI gates.

- `scripts/validators/compose-deploy.sh`: mandatory Compose baseline; requires
  Docker Compose + python3 only; no Helm/yq/K3s values.
- `scripts/validators/k3s-parity.sh`: full real-render K3s parity; requires
  Docker Compose config support, Helm, `yq`, python3; only for K3s-declared
  projects. Config-only checks require the Compose plugin (not a daemon); the
  development base installs the pinned Helm/yq/Docker CLI/Compose tools.
- `scripts/validators/deploy-contract.sh`: always runs Compose baseline; runs K3s
  parity iff canonical `<project-root>/k3s-values.yaml` exists.
- `scripts/validators/caddy-policy.sh` and `scripts/validators/image-lineage.sh`:
  current-state edge-policy and image/tool lineage invariants (including the
  single `ARG YQ_VERSION` owner in `docker/Dockerfile.dev-base` and devcontainer
  inheritance).

The K3s values file uses a strict documented YAML subset and mandatory `yq`
(version owner: `docker/Dockerfile.dev-base`, inherited by the devcontainer;
no awk fallback). A repo-owned
python3 lexical pre-scan rejects duplicate keys and anchors/aliases/merge
keys/tags before `yq`. Unsupported top-level K3s values-file `publicOrigin` and
`backup` keys are rejected by `k3s_validate_values_shape` with actionable
errors naming `.env DOMAIN` and `.env BACKUP_*`; they are never read as
fallbacks. K3s lifecycle scripts call `k3s_validate_lifecycle_declaration`
directly before mutation without Docker/Helm; this lightweight validator does
not claim to catch template-only drift.

### Contract enforcement

The parent registry stays flat (`path|label`). `./setup.sh --check` verifies
the selected toolkit stage scripts exist and are executable (Compose or K3s
paths); Step 2 fails on a missing/non-executable stage. `--deploy-only` skips
`agent-dev-env`; `--k3s [--values FILE] [--stage setup-host|bootstrap|all]`
runs deploy-only K3s stages without `agent-dev-env`. `./setup.sh --k3s --fleet
...` pre-scans raw argv and execs the WDE commander after rejecting
`--check`/`--deploy-only` and requiring an already-present executable checkout.
Parent CI invokes `scripts/validators/deploy-contract.sh` plus direct validator
entries and regression tests.

## Blueprint

- `web-deploy-env/scripts/{setup-host,bootstrap,deploy,down,backup,restore}.sh`
- `web-deploy-env/scripts/k3s/*.sh` and `web-deploy-env/scripts/validators/*.sh`
- `web-deploy-env/scripts/lib/*.sh` and `scripts/lib/{compose_state,state_helper}.py`
- `web-deploy-env/scripts/tests/*.sh`
- `web-deploy-env/deploy/k3s/.env.k3s-fleet.example`
- `agent-dev-env/scripts/{setup-host,bootstrap,remote-dev}.sh`
- `setup.sh` and parent CI

## Compliance

- [x] Shared libraries are function-only; callers keep strict mode.
- [x] Compose bootstrap/deploy ownership is split; deploy-only identity/timer;
      K3s bootstrap/deploy ownership includes bootstrap-state stamp and
      verify-only deploy preflight.
- [x] Env files are copy-on-create, verbatim, mode 600, with documented
      exceptions and never rewritten otherwise.
- [x] Local base images are `:latest` only; no version tags or release process.
- [x] Generated secrets are idempotent and never overwrite non-empty values.
- [x] Lifecycle scripts are always symlinked; `--copy` is declarative-only.
- [x] Parent `setup.sh --check` is read-only and reports failures.
- [x] ShellCheck (plain and `-x`) and `bash -n` pass; library tests pass.
- [x] Consumer validation stays with application/service owners; scripts check
      only non-empty `DOMAIN` and script safety/path invariants.
- [x] Backup/restore are data-only, strict manifests, same-mode only, and
      report-only reconcile; no registry archive.
- [x] Schema reset uses shared catalog validation, unified confirmation,
      lifecycle lock, state record with partial failure status, and pre-reset
      backup abort.
- [x] K3s lifecycle uses per-deployment names/paths/timers, canonical
      declaration, mandatory `yq`, helper Jobs with no SA token, and validators
      never scan for stale references or obsolete identifiers.
- [x] `k3s/fleet.sh` is thin ordered delegation with strict SSH/local transport,
      local-validation dry-run by default, explicit `--execute`, and published
      contracts in [`k3s-fleet.md`](k3s-fleet.md).
- [x] Env examples keep required active assignments empty, optional/generated
      values commented with generation markers, and service-only runtime values
      in the owning `.env.<service>` template.
