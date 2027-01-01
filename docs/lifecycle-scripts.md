# Lifecycle Scripts

- **Date:** 2026-12-11
- **Status:** Implemented
- **Rules:** `agent-dev-env/rules/scripting.md` (§8, §12–§17),
  `agent-dev-env/rules/env.md` (§1, §4, §7).

## Context

The toolkit lifecycle scripts shared a pipeline
(`setup-host.sh → bootstrap.sh → deploy.sh`, orchestrated by the parent
`setup.sh`) but had drifted: copy-pasted logging, repeated Docker checks,
inconsistent Compose identity, two different env-file initialization schemes,
and ad-hoc cross-submodule library discovery. The deployment behavior was
correct; the maintenance contract was implicit.

This record captures the design that made the contract explicit. The rules
remain the source of truth for the constraints.

## Design Decisions

### Script shapes

The script shapes are:

| Shape | Contract | Examples |
|---|---|---|
| Stage script | One lifecycle stage; convergent | `setup-host.sh`, `bootstrap.sh`, `deploy.sh`, `down.sh`, `k3s-setup-host.sh`, `k3s-bootstrap.sh`, `k3s-deploy.sh`, `k3s-down.sh` |
| Operational tool | Repeatable but not convergent; own safety guards | `backup.sh`, `restore.sh`, `k3s-backup.sh`, `k3s-restore.sh`, `auth-keys-*.sh`, `k3s-auth-keys-*.sh`, `check-deploy-parity.sh` |
| Stack facade | Optional multi-command stack | `agent-dev-env/scripts/remote-dev.sh` |
| Orchestrator | Ordered delegation only | parent `setup.sh`, `k3s-fleet.sh` (thin fleet commander; delegates to host-local stages with transport/preflight) |

Backup and restore derive their data paths from the data-owning services
present in the current Compose model; prefixed cron loggers are unchanged.
The orchestrator keeps a minimal local logger because it runs before
submodules are available.
`deploy.sh` derives the present backend services from the Compose model, starts
and health-waits only those present among `auth`, `media`, `speech`, and
`message`, runs the one-shot `seed` service only when it is present, and then
starts the rest of the new stack; on a redeploy, the previous release keeps
serving until then, and a seed failure leaves it serving. A project that removes
`seed` from its Compose model skips seeding and runs `up -d` directly.

### Shared libraries

Function-only libraries live in `web-deploy-env/scripts/lib/`; callers keep
`set -euo pipefail` and pass their own paths and command arrays.

| Library | Responsibility |
|---|---|
| `logging.sh` | `info`, `success`, `warn`, `fail`, `section`; `warn`/`fail` to stderr |
| `docker.sh` | Docker, Compose, and image helpers (`image_exists`, `build_image_if_needed`); `compose_literal_images`; `dockerfile_arg_default` |
| `base-images.sh` | Shared toolkit base-image build order (`build_toolkit_base_images`): `web-deploy-ts-base`, `web-deploy-go-toolchain`, `web-deploy-go-base`, `web-deploy-dev-base`; honors caller `FORCE_OVERWRITE` |
| `host-guard.sh` | Host-only guard |
| `env-init.sh` | `random_hex`, `persist_env_value`, `ensure_env_secret`, `ensure_deployment_env_db_dsn`, `init_env_file_from_example`, `init_env_file_from_examples`, `append_missing_env_keys`, and the shared `init_deployment_env_files` deployment env-file initializer used by Compose and K3s bootstrap |
| `env.sh` | Read-only parser/loader (`parse_env_line`, `load_env`, `env_value`, `env_has_key`) |
| `deployment-name.sh` | Deterministic Compose/deployment identity |
| `health.sh` | Compose health wait (`ps --all`) |
| `project-root.sh` | Project-root resolution from the invocation path |
| `data-dir.sh` | Host data-directory validation |
| `services.sh` | Compose service-set projection: `compose_services`, `service_in_list`, `present_data_services`, and data-service env/default mappings |
| `backup-config.sh` | Single owner for `BACKUP_PERIOD` (`Nh`/`Nd`/`off`, default `24h`), `BACKUP_RETENTION_DAYS` (7), `BACKUP_MAX_BYTES` (100 GiB); rejects count keys and cron expressions |
| `backup-state.sh` | Shared pre/post-capture free-space formula (`scripts/lib/backup-state.sh`), newest-set/live estimate, catalog-derived DB service selection, and strict current-shape manifest validation (unique inventory, exact artifacts) |
| `lifecycle-lock.sh` | Shared per-deployment lock (`lifecycle-<key>.lock`, mode 600) serializing deploy, schema reset, backup, and restore; reentrant only for the same process tree (reset pre-backup) |
| `state.sh` / `state_helper.py` | Unified mode-600 atomic JSON reset records, restore reports/target markers, and catalog/manifest queries via narrow stdlib-only Python helper (`python3` host prerequisite shared with `catalog.sh`) |
| `schema-reset.sh` | Shared guarded schema-reset contract: catalog target validation, unified confirmation, shared lock/state record, pre-reset backup abort, form hook orchestration (`reset_assert_stopped`, `reset_prepare_primary`, `reset_primary_ready`, `reset_run_pre_backup`, `reset_drop_db`, `reset_run_initdb`, `reset_record_path`) |
| `key-ops.sh` / `auth-key-script.sh` / `k3s-auth-key-script.sh` | Shared key-operation lock/run-state/archive capture, provision validation/no-op and Secret-heal helpers, and deployment-specific one-shot vehicles |
| `k3s-config.sh` / `k3s-runtime.sh` / `k3s-ops.sh` / `k3s-registry.sh` | K3s values/role/replica/backup parsing (with `k3s_hosts` as single owner of ordered declared hosts, bare-key grammar, and duplicate rejection), required-image and connection-budget derivation, runtime/state setup, pinned helper-Job execution, registry read-only/archive helpers, and compare/apply-if-changed Secret/ConfigMap plus role-metadata convergence |
| `k3s-readiness.sh` / `k3s-idempotency.sh` | Single owner for declared-node registered/Ready=True immediate checks and bounded waits; generic file content/mode/owner compare and atomic replacement helpers |
| `host-timer.sh` | Host systemd backup oneshot/timer rendering, compare-before-write, enable/disable/remove convergence, changed-only reload/restart, and exactly-one-active-timer verification |
| `k3s-fleet.sh` | Fleet commander schema/profile/validation/target/preflight-matrix/SSH/local transport helpers; published usage and idempotency contract are in [`k3s-fleet.md`](k3s-fleet.md) |

`agent-dev-env/scripts/lib/paths.sh` is the single cross-submodule resolver. It
checks the requested libraries, so version skew names the missing file instead
of failing on an unrelated import.

### Compose identity

Every Compose caller builds one pinned array:
`-p <project>` (the single identity), absolute `-f`, `--project-directory`, and
`--env-file` when it exists. `COMPOSE_PROJECT_NAME` is not exported. Teardown
omits `--env-file` only when the file is lost, keeping the project pinned so
`down.sh` works with an exported `DEPLOYMENT_NAME` and `remote-dev.sh down` works
with an exported `REMOTE_DEV_PROJECT_NAME`.

### Env initialization

`bootstrap.sh`, `k3s-bootstrap.sh` (through the shared
`init_deployment_env_files` helper), and `remote-dev.sh init` create a real env
file from its example only when absent. The example is copied verbatim
(atomically, mode `600`); required active assignments ship empty in the
template and are set by the operator; optional values and bootstrap-generated
secrets/DSNs ship commented with explicit generation comments (for example
`# KEY=<openssl rand -hex 32>` or a generated DSN comment). Generated secrets
and database passwords/DSNs fill their commented or empty assignment in place
and never overwrite a non-empty value. Optional operator-supplied secrets
(such as `AUTH_VERIFIER_CLIENT_SECRET`, when a feature opts in) stay commented
with an explicit generation command and are not auto-generated. Service-only
runtime values (including generic `DATABASE_MAX_*`/
`DATABASE_CONN_MAX_LIFETIME`/`DATABASE_HEALTH_CHECK_PERIOD` bounds and media
`MEDIA_UPLOAD_*` protocol bounds) belong in the owning `.env.<service>`
template; Compose does not forward them from `.env` (K3s charts keep their
values/chart defaults). Existing files are never overwritten, modified, merged,
migrated, or repaired; `--force` never touches them.
`.env.app` and `.env.seed` are intentionally co-owned. A new `.env.app` combines
the toolkit template followed by the parent `.env.example` guidance verbatim; a
new `.env.seed` uses the parent `.env.seed.example` verbatim when present,
falling back to the toolkit template. On an existing file, the operator or the
parent project's bootstrap step may append missing active keys from its
matching example only; it never overwrites an existing value or removes a key.
The app service loads only `.env.app`; the seed job loads `.env.app` then
`.env.seed`.

Consumer-owned configuration is validated by the process that uses it, not by
lifecycle scripts or Compose. `deploy.sh` checks only that `DOMAIN` is present
to derive `DEPLOYMENT_NAME`; `remote-dev.sh up` checks only that
`REMOTE_DEV_DOMAIN` is present to derive `REMOTE_DEV_PROJECT_NAME` and that
script-owned workspace/path invariants are safe. `bootstrap.sh` may warn about
missing values without failing. Remote-dev Compose reserves `:?` for
script-owned project/workspace/path values; consumer-owned values forward
empty, so `validate`, `down`, `status`, `logs`, and `shell` need no inert
placeholders and teardown stays reachable after `init` or a cleared value.
Missing/invalid app, seed, service, tunnel, or protocol configuration is
reported by that consumer.

### Base image rebuilds

Local base images are `:latest` only: there are no image version tags and no
release process. `scripts/lib/base-images.sh` owns the dependency order:
`web-deploy-ts-base:latest`, `web-deploy-go-toolchain:latest`,
`web-deploy-go-base:latest`, then `web-deploy-dev-base:latest` (which inherits
`web-deploy-ts-base` and copies the Go toolchain from `web-deploy-go-toolchain`).
`bootstrap.sh`, `setup-host.sh`, and `k3s-bootstrap.sh` build them in that order
when missing and skip existing images unless `--force` is passed; `k3s-deploy.sh`
builds the same bases under the fleet registry before ops-tools/service images.
Pulling toolkit updates is a manual operation: review the changes and run
`bootstrap.sh --force` (or the matching lifecycle `--force`) so every base is
rebuilt from the current Dockerfiles. Without `--force`, a changed Dockerfile
does not affect an existing image.

### Schema reset and restore lifecycle contract

`deploy.sh --reset-schemas <list>` and `k3s-deploy.sh --reset-schemas <list>`
run the same `scripts/lib/schema-reset.sh` orchestration with thin form
adapters. The confirmation contract is one owner:

- Interactive TTY: operator must type exactly `reset <targets>` (targets
  space-separated in the given order, for example `reset auth media`).
- Non-interactive: requires shell-only
  `RESET_SCHEMAS_CONFIRM="reset <targets>"`; a missing/wrong value fails
  closed. Values for `RESET_SCHEMAS_CONFIRM` in `.env` or other env files are
  ignored (captured before `load_env`).
- Destructive reset runs under the shared lifecycle lock, refuses while
  application workloads are running, writes a mode-600 `in-progress` JSON
  record under the form's state root before any drop, updates it `failed` on
  error/signal or `complete` on success, and aborts before any drop when the
  pre-reset backup fails. Partial drop/initdb reruns are idempotent. K3s
  asserts exactly one ready PGO primary and fails on zero/multiple.
- Target validation and database/role names come from
  `deploy/service-catalog.json`; targets must be present in the deployment
  selection. State roots are `<project>/.state` (Compose) and
  `<web-deploy-env>/.state` (K3s); reset records are
  `reset-schemas-<UTC>.json` with schema
  `deployment,targets,databases,started_at,status,failed_at,error,recorded_at`.

Restore (`restore.sh`/`k3s-restore.sh`) is strictly offline data-only
replacement; its preconditions, explicit-backup requirement, lock/marker/
report schema, report-only reconcile, and no-start/no-deploy/no-seed contract
are owned by [`docs/backup-restore.md`](backup-restore.md).

### Copy vs. symlink

`--copy` applies only to declarative shared artifacts managed by the toolkit
(the Compose file, Caddyfile, `.dockerignore`, devcontainer templates).
Utility lifecycle scripts linked by bootstrap (`deploy`, `down`, `backup`,
`restore`) and optional `remote-dev.sh` plus shared skills are always
symlinked; copying them would fork security-sensitive logic. `setup-host.sh`
runs before bootstrap exists and is invoked from the toolkit path, so it is not
linked into the project root. Env files are created from examples, not copied
as artifacts. The root `Dockerfile` is a parent-owned selection: bootstrap
symlinks a default template only when no root Dockerfile exists and never
overwrites an existing symlink or regular file (even with `--force`);
`Caddyfile.app` is parent-owned and never managed. The default `--copy`
behavior for a missing Dockerfile copies the default template, while an
existing selection is preserved.

### Contract enforcement

The parent registry stays flat (`path|label`). `./setup.sh --check` verifies
that every selected toolkit has executable `scripts/setup-host.sh` and
`scripts/bootstrap.sh` (or `scripts/k3s-setup-host.sh` and
`scripts/k3s-bootstrap.sh` with `--k3s`); Step 2 fails on a missing/non-executable
stage instead of skipping it. `--deploy-only` skips `agent-dev-env`
initialization and setup; `--k3s [--values FILE] [--stage
setup-host|bootstrap|all]` runs the deploy-only K3s stages and never requires or
touches `agent-dev-env`. `./setup.sh --k3s --fleet ...` raw-argv pre-scans and
execs the WDE commander with remaining arguments unchanged after rejecting
`--check`/`--deploy-only` and requiring an already-present executable WDE
checkout (no submodule init/network, no parent env append). Each submodule's CI
asserts the same paths; `web-deploy-env` CI also runs the shared library tests.

K3s convergence/idempotency boundaries are published in
[`k3s-fleet.md`](k3s-fleet.md); the commander usage/profile/transport/guard
contract is also owned there. This document indexes the scripts and libraries
without restating that contract.

## Blueprint

- `web-deploy-env/scripts/{setup-host,bootstrap,deploy,down}.sh`
- `web-deploy-env/scripts/k3s-fleet.sh` and `web-deploy-env/scripts/k3s-*.sh`
- `web-deploy-env/scripts/lib/*.sh` (see the library table above)
- `web-deploy-env/scripts/tests/{env_test,compose_test,lifecycle_test,docker_test,health_test,template_test,parity_test,image_lineage_test,k3s_config_test,k3s_runtime_test,k3s_idempotency_test,k3s_fleet_setup_test,chart_subset_test}.sh`
- `web-deploy-env/scripts/check-deploy-parity.sh`
- `web-deploy-env/deploy/k3s/.env.k3s-fleet.example`
- `agent-dev-env/scripts/{setup-host,bootstrap,remote-dev}.sh`
- `agent-dev-env/scripts/lib/paths.sh`
- `setup.sh` (`--check`, stage contract, `--k3s --fleet` delegation)
- `web-deploy-env/deploy/compose/.env*.example`,
  `agent-dev-env/remote-dev/.env.remote-dev.example`

## Compliance

- [x] Shared libraries are function-only; callers keep strict mode.
- [x] `-p` plus absolute `-f`/`--project-directory` and a conditional
  `--env-file` pin Compose; teardown works with a lost env file when the project
  name is exported.
- [x] Env files are copy-on-create, verbatim byte copies with mode 600, and
  existing files are never modified, merged, or migrated.
- [x] Local base images are `:latest` only; bootstrap rebuilds them with
  `--force` after an update, with no version tags or release process.
- [x] Generated secrets are idempotent and never overwrite a non-empty value.
- [x] Lifecycle scripts are always symlinked; `--copy` is declarative-only.
- [x] Parent `setup.sh --check` is read-only and reports every failure.
- [x] ShellCheck (plain and `-x`) and `bash -n` pass; library tests pass.
- [x] Consumer validation stays with the application/service; scripts check only
  logic/safety/identity and Compose uses `:?` only for script-owned invariants.
- [x] Backup is online (no writer quiesce/scale-to-zero), uses the media
  destructive-cleanup hold, excludes media `tmp/`, captures PostgreSQL online
  plus a plaintext sensitive key archive, enforces the shared pre/post-capture
  free-space formula from `lib/backup-state.sh`, and validates
  period/retention/quota from `lib/backup-config.sh`.
- [x] Restore is strictly offline data-only replacement requiring a stopped
  deployment and an explicitly selected existing backup; it never
  starts/stops/scales/redeploys services, calls deploy, runs seed, or leaves
  services running, and records report-only reconciliation without gating or
  starting services.
- [x] Schema reset uses the shared catalog validation, unified confirmation
  (interactive exact phrase, shell-only env, non-TTY fail-closed, env-file
  ignored), shared lifecycle lock, unified mode-600 state record with partial
  failure status, and pre-reset backup abort; both forms use the same filename
  pattern under their documented state root.
- [x] K3s lifecycle mirrors the same standard verbs (`k3s-*`), keeps services
  deployment-agnostic, and uses pinned one-shot helper Jobs (no SA token) and
  the single `scripts/check-deploy-parity.sh` parity owner.
- [x] `k3s-fleet.sh` is thin ordered delegation with strict SSH/local transport,
  dry-run local validation by default, explicit `--execute`, and no duplicated
  stage logic; its published commander and bounded idempotency contracts live in
  [`k3s-fleet.md`](k3s-fleet.md) with drift/regression tests in
  `k3s_fleet_setup_test.sh`/`k3s_idempotency_test.sh`.
- [x] Env examples keep required active assignments empty, optional/generated
  values commented with generation markers, and service-only runtime values in
  the owning `.env.<service>` template; bootstrap generates commented secrets
  and DB passwords/DSNs in place without overwriting existing values.
