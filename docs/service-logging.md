# Service Logging

The Go backend services (`auth-server`, `media-server`, `speech-server`, and
`message-server`) and the opt-in `remote-dev` app and seed follow the shared
[Logging Standards](../../agent-dev-env/rules/logging-standards.md). This
document records deployment-specific wiring and concrete event names for those
toolkit and remote-dev services; the shared rule owns output, `LOG_LEVEL`,
event selection, field, and privacy requirements. Parent-owned app servers
follow the same shared rule and document their own concrete events in the
parent repository.

## Deployment Wiring

- Each backend service's `.env.<service>.example` documents optional
  `LOG_LEVEL=info` under the generic logging convention.
- The remote-dev Compose stack maps `REMOTE_DEV_LOG_LEVEL` to `LOG_LEVEL` for
  the app, seed job, auth, and speech containers.
- Compose's `json-file` driver and rotation own retention; the services never
  write or rotate their own log files.

## Concrete Events

- Internal HTTP failures in the four Go services log `msg="request failed"`
  with `err`, `method`, and `path`, or `msg="encode response failed"` with
  `err` and `status`.
- Speech recognition and synthesis emit metadata-only domain events; the
  service-specific privacy requirements remain in
  [speech-server.md](speech-server.md).
- Message server (`message-server`) logs structured JSON through Go `slog`.
  Its HTTP wrapper logs `msg="request failed"` for panic recovery with
  `code="panic"`, `method`, and `path` (never the panic value or request
  body); ordinary handler errors use `err`, `method`, and `path`, and
  `encode response failed` uses `err` and `status`.
- Message GC coordinator events (warn level): `gc run failed` with `run_id`,
  `trigger`, `code="gc_error"`; `gc run panicked` with `run_id` and `trigger`
  (never the panic payload); `gc terminal update failed` with `run_id`,
  `trigger`, `state`, and `code="cas_failed"`; `gc reconcile failed` with
  `code="db_error"`; and `periodic gc failed` with `code="gc_error"`. Raw
  database error strings, SQL text, and message content are never logged.
- Message email worker events: `email lease reclaim failed` (warn,
  `code="db_error"`), `email leases reclaimed` (info, `count`),
  `email worker tick failed` (warn, `code="db_error"`), `stale email result
  discarded` (info, `email_job_id`, `attempt`, optional `smtp_code`),
  `email job sent` (info, `email_job_id`, `delivery_id`, `purpose`, `attempt`,
  `state`), and `email job send failed` (warn, `email_job_id`, `delivery_id`,
  `purpose`, `attempt`, `state`, `smtp_code`). Recipient addresses,
  verification URLs, tokens, and content are never logged.
- Message fan-out worker events: `fanout lease reclaim failed` (warn,
  `code="db_error"`), `fanout leases reclaimed` (info, `count`),
  `fanout worker tick failed` (warn, `code="db_error"`), `stale fanout result
  discarded` (info, `message_id`, `attempt`), `fanout batch failed` and
  `fanout completion failed` (warn, `message_id`, `group_id`, `attempt`,
  `state`, `code="db_error"`), `fanout job finished` (info, `message_id`,
  `group_id`, `attempt`, `delivered`, `target`), and `fanout release failed`
  (warn, `message_id`, `code="db_error"`).
- Message lifecycle logs at startup/shutdown: `failed to build capability
  verifier`, `failed to start`, `invalid SMTP configuration`, `SMTP is not
  configured; address writes return email_disabled`, `listening` (`addr`),
  `server failed`, `shutting down`, `http drain timed out; forcing close`,
  `email worker shutdown failed`, `maintenance shutdown failed`, and `close
  database failed`. Startup/shutdown errors log only the error value needed to
  diagnose configuration or lifecycle failure and never secrets or payloads.
