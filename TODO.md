# TODO (web-deploy-env source of truth)

> Prune completed items before committing this file.

## Deferred — media serve default + backup

- **Status:** deferred; requires explicit operator prompting before design or
  implementation.
- **Scope:** a larger "default + backup" media-serving feature so stored
  background/asset references resolve to a currently configured variant (or a
  safe original/backup) at read time instead of pinning a derivative filename
  that an operator can remove from `MEDIA_VARIANTS`. Related audit finding:
  Audit 6 L7.
