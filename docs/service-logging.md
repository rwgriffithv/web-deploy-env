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
