# Service Logging

The Go backend services (`auth-server`, `media-server`, `speech-server`, and
`message-server`) share one logging contract. The opt-in `remote-dev` app/seed
in `agent-dev-env` follows the same output and level conventions.

## Output and level

- Every service writes structured `log/slog` JSON objects to stdout, one line
  per event. Configuration-load failures that happen before the logger is
  constructed go to stderr with a `<service>:` prefix and exit non-zero.
- Every service reads the generic `LOG_LEVEL` environment variable. It is
  optional (default `info`), trimmed, case-insensitive, and limited to
  `debug`, `info`, `warn`, and `error`. An invalid value fails configuration
  loading before the service starts running; there is no silent fallback.
- Compose env files document `LOG_LEVEL` under the generic logging convention,
  not under a service-specific name. The remote-dev stack maps
  `REMOTE_DEV_LOG_LEVEL` to `LOG_LEVEL` for the app, seed job, auth, and speech
  containers.
- Docker's `json-file` rotation is configured in Compose and owns retention; the
  services do not rotate or persist their own log files.

## What is logged

- **No HTTP access logging.** Successful management API, client-asset,
  readiness-probe (`/healthz`, `/speech/healthz`), and health-wait requests
  produce no generic request log line. Routine probe traffic must not fill
  service logs.
- **Internal HTTP failures** log at error level as
  `msg="request failed"` with `err`, `method`, and `path`, or
  `msg="encode response failed"` with `err` and `status`.
- **Expected client and domain failures** are returned as JSON error codes and
  are not logged as request failures.
- **Lifecycle and domain events** log as explicit, metadata-only structured
  events: listening and shutdown, maintenance and worker outcomes, and speech
  recognition session and synthesis outcome events. They carry identifiers,
  counts, durations, and stable codes, never request bodies or sensitive
  content.

## Field conventions and privacy

- Use `err` for Go error values and `code` for stable, non-sensitive error or
  reason codes. Do not put raw errors in `code` or guess an error value when
  only a stable code is available.
- Never log request or response bodies, passwords, tokens, API or signing
  secrets, transcripts, audio, TTS input text, phrase or confirmation text,
  opaque message envelopes, or other sensitive row contents. Log identifiers,
  counts, durations, and stable codes instead; service-specific privacy rules
  remain in the owning service documents.
