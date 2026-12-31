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
| Orchestrator | Ordered delegation only | parent `setup.sh` |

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
| `host-guard.sh` | Host-only guard |
| `env-init.sh` | `random_hex`, `persist_env_value`, `ensure_env_secret`, `init_env_file_from_example`, `append_missing_env_keys` |
| `env.sh` | Read-only parser/loader (`parse_env_line`, `load_env`, `env_value`, `env_has_key`) |
| `deployment-name.sh` | Deterministic Compose/deployment identity |
| `health.sh` | Compose health wait (`ps --all`) |
| `project-root.sh` | Project-root resolution from the invocation path |
| `data-dir.sh` | Host data-directory validation |
| `services.sh` | Compose service-set projection: `compose_services`, `service_in_list`, `present_data_services`, and data-service env/default mappings |
| `backup-config.sh` | Single owner for `BACKUP_PERIOD` (`Nh`/`Nd`/`off`, default `24h`), `BACKUP_RETENTION_DAYS` (7), `BACKUP_MAX_BYTES` (100 GiB); rejects count keys and cron expressions |
| `key-ops.sh` / `auth-key-script.sh` / `k3s-auth-key-script.sh` | Shared key-operation lock/run-state/archive capture and deployment-specific one-shot vehicles |
| `k3s-config.sh` / `k3s-runtime.sh` / `k3s-ops.sh` / `k3s-registry.sh` | K3s values/role parsing, runtime/state setup, pinned helper-Job execution, and registry read-only/archive helpers |
| `host-timer.sh` | Host systemd backup oneshot/timer rendering, enable/disable, and exactly-one-active-timer verification |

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

`bootstrap.sh` and `remote-dev.sh init` create a real env file from its example
only when absent. The example is copied verbatim (atomically, mode `600`);
required active assignments ship empty in the template. Generated secrets
fill an empty/commented assignment in place and never overwrite a non-empty
value. Existing files are
never overwritten, modified, merged, migrated, or repaired; `--force` never
touches them.
`.env.app` and `.env.seed` are
intentionally co-owned: the toolkit seeds the generic templates, and the
operator or the parent project's bootstrap step appends the parent's keys from
its matching examples (`.env.example` and `.env.seed.example`). The parent
bootstrap may add missing keys only; it never overwrites an existing value or
removes a key. The app service loads only `.env.app`; the seed job loads
`.env.app` then `.env.seed`.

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
release process. `bootstrap.sh` builds `web-deploy-ts-base:latest`,
`web-deploy-go-base:latest`, and `web-deploy-dev-base:latest` when they are
missing, and skips existing images unless `--force` is passed. Pulling toolkit
updates is a manual operation: review the changes and run
`bootstrap.sh --force` so every base is rebuilt from the current Dockerfiles.
Without `--force`, a changed Dockerfile does not affect an existing image.

### Copy vs. symlink

`--copy` applies only to declarative shared artifacts managed by the toolkit
(the Compose file, Caddyfile, `.dockerignore`, devcontainer templates).
Lifecycle scripts and shared skills are always symlinked; copying them would
fork security-sensitive logic. Env files are created from examples, not copied
as artifacts. The root `Dockerfile` is a parent-owned selection: bootstrap
symlinks a default template only when no root Dockerfile exists and never
overwrites an existing symlink or regular file (even with `--force`);
`Caddyfile.app` is parent-owned and never managed. The default `--copy`
behavior for a missing Dockerfile copies the default template, while an
existing selection is preserved.

### Contract enforcement

The parent registry stays flat (`path|label`). `./setup.sh --check` verifies
that every selected toolkit has executable `scripts/setup-host.sh` and
`scripts/bootstrap.sh`; Step 2 fails on a missing/non-executable stage instead
of skipping it. Each submodule's CI asserts the same paths; `web-deploy-env` CI
also runs the shared library tests.

## Blueprint

- `web-deploy-env/scripts/{setup-host,bootstrap,deploy,down}.sh`
- `web-deploy-env/scripts/lib/*.sh` (see the library table above)
- `web-deploy-env/scripts/tests/{env_test,compose_test,lifecycle_test,docker_test,health_test,template_test,parity_test}.sh`
- `web-deploy-env/scripts/check-deploy-parity.sh`
- `agent-dev-env/scripts/{setup-host,bootstrap,remote-dev}.sh`
- `agent-dev-env/scripts/lib/paths.sh`
- `setup.sh` (`--check`, stage contract)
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
- [x] Backup/restore are online (no writer quiesce/scale-to-zero), use the
  media destructive-cleanup hold, exclude media `tmp/`, capture PostgreSQL
  online plus an age-encrypted key archive, and require configurable
  period/retention/space validation from `lib/backup-config.sh`.
- [x] K3s lifecycle mirrors the same standard verbs (`k3s-*`), keeps services
  deployment-agnostic, and uses pinned one-shot helper Jobs (no SA token) and
  the single `scripts/check-deploy-parity.sh` parity owner.
