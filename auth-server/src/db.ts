import fs from "node:fs";
import path from "node:path";
import Database from "better-sqlite3";

/** Public identity claims. Never includes credential material or app roles. */
export interface IdentityUser {
  sub: string;
  username: string;
  name: string;
  /** Epoch seconds until which the user is banned; null or past = not banned. All bans are timed. */
  bannedUntil: number | null;
  banReason: string | null;
  isActive: boolean;
  createdAt: string;
  updatedAt: string;
}

/** Internal record for login/token paths in this service only. */
export interface UserRecord extends IdentityUser {
  passwordHash: string;
  tokenVersion: number;
  deletedAt: string | null;
}

interface UserRow {
  sub: string;
  username: string;
  banned_until: number | null;
  ban_reason: string | null;
  name: string;
  password_hash: string;
  is_active: number;
  token_version: number;
  created_at: string;
  updated_at: string;
  deleted_at: string | null;
}

function toRecord(row: UserRow): UserRecord {
  return {
    sub: row.sub,
    username: row.username,
    name: row.name,
    passwordHash: row.password_hash,
    isActive: row.is_active === 1,
    tokenVersion: row.token_version,
    createdAt: row.created_at,
    updatedAt: row.updated_at,
    deletedAt: row.deleted_at,
    bannedUntil: row.banned_until ?? null,
    banReason: row.ban_reason ?? null,
  };
}

export function isBanned(record: UserRecord, nowSeconds = Math.floor(Date.now() / 1000)): boolean {
  return record.bannedUntil !== null && record.bannedUntil > nowSeconds;
}

export function toIdentity(record: UserRecord): IdentityUser {
  return {
    sub: record.sub,
    username: record.username,
    bannedUntil: record.bannedUntil,
    banReason: record.banReason,
    name: record.name,
    isActive: record.isActive,
    createdAt: record.createdAt,
    updatedAt: record.updatedAt,
  };
}

// Account-token purposes are app-defined labels (e.g. "password_reset",
// "verify"), validated at the API boundary by requirePurpose.

export interface AccountTokenRow {
  jti: string;
  sub: string;
  purpose: string;
  tokenHash: string;
  expiresAt: number;
  consumedAt: string | null;
  createdAt: string;
}

/** Token metadata for tracking UIs; never includes the token or its digest. */
export interface AccountTokenSummary {
  jti: string;
  purpose: string;
  expiresAt: number;
  consumedAt: string | null;
  createdAt: string;
}

interface AccountTokenDbRow {
  jti: string;
  sub: string;
  purpose: string;
  token_hash: string;
  expires_at: number;
  consumed_at: string | null;
  created_at: string;
}

function toAccountTokenRow(row: AccountTokenDbRow): AccountTokenRow {
  return {
    jti: row.jti,
    sub: row.sub,
    purpose: row.purpose,
    tokenHash: row.token_hash,
    expiresAt: row.expires_at,
    consumedAt: row.consumed_at,
    createdAt: row.created_at,
  };
}

interface AccountTokenMetadataRow {
  jti: string;
  purpose: string;
  expires_at: number;
  consumed_at: string | null;
  created_at: string;
}

function toAccountTokenMetadata(row: AccountTokenMetadataRow): AccountTokenSummary {
  return {
    jti: row.jti,
    purpose: row.purpose,
    expiresAt: row.expires_at,
    consumedAt: row.consumed_at,
    createdAt: row.created_at,
  };
}

export interface SessionSummary {
  familyId: string;
  jti: string;
  createdAt: string;
  expiresAt: number;
  tokenVersion: number;
}

export interface AuditEvent {
  id: number;
  sub: string | null;
  type: string;
  metadata: Record<string, unknown> | null;
  ip: string | null;
  createdAt: string;
}

interface AuditEventRow {
  id: number;
  sub: string | null;
  type: string;
  metadata: string | null;
  ip: string | null;
  created_at: string;
}

function toAuditEvent(row: AuditEventRow): AuditEvent {
  let metadata: Record<string, unknown> | null = null;
  if (row.metadata) {
    try {
      const parsed = JSON.parse(row.metadata) as unknown;
      if (typeof parsed === "object" && parsed !== null) {
        metadata = parsed as Record<string, unknown>;
      }
    } catch {
      metadata = null;
    }
  }
  return { id: row.id, sub: row.sub, type: row.type, metadata, ip: row.ip, createdAt: row.created_at };
}

export interface ListUsersOptions {
  limit: number;
  offset: number;
  q?: string;
  username?: string;
}

export interface NewUser {
  sub: string;
  username: string;
  name: string;
  passwordHash: string;
}

export interface RefreshTokenRow {
  jti: string;
  sub: string;
  familyId: string;
  tokenHash: string;
  tokenVersion: number;
  expiresAt: number;
  replacedByJti: string | null;
  revokedAt: string | null;
  createdAt: string;
}

interface RefreshRow {
  jti: string;
  sub: string;
  family_id: string;
  token_hash: string;
  token_version: number;
  expires_at: number;
  replaced_by_jti: string | null;
  revoked_at: string | null;
  created_at: string;
}

function toRefreshRow(row: RefreshRow): RefreshTokenRow {
  return {
    jti: row.jti,
    sub: row.sub,
    familyId: row.family_id,
    tokenHash: row.token_hash,
    tokenVersion: row.token_version,
    expiresAt: row.expires_at,
    replacedByJti: row.replaced_by_jti,
    revokedAt: row.revoked_at,
    createdAt: row.created_at,
  };
}

const SCHEMA = `
CREATE TABLE IF NOT EXISTS users (
  sub TEXT PRIMARY KEY,
  username TEXT NOT NULL COLLATE NOCASE,
  banned_until INTEGER,
  ban_reason TEXT,
  name TEXT NOT NULL,
  password_hash TEXT NOT NULL,
  is_active INTEGER NOT NULL DEFAULT 1 CHECK (is_active IN (0, 1)),
  token_version INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  deleted_at TEXT
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS uq_users_username ON users(username);
CREATE TABLE IF NOT EXISTS refresh_tokens (
  jti TEXT PRIMARY KEY,
  sub TEXT NOT NULL REFERENCES users(sub) ON DELETE CASCADE,
  family_id TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_version INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  replaced_by_jti TEXT,
  revoked_at TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_sub ON refresh_tokens(sub);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_family ON refresh_tokens(family_id);
CREATE TABLE IF NOT EXISTS account_tokens (
  jti TEXT PRIMARY KEY,
  sub TEXT NOT NULL REFERENCES users(sub) ON DELETE CASCADE,
  purpose TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  expires_at INTEGER NOT NULL,
  consumed_at TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_account_tokens_sub_purpose ON account_tokens(sub, purpose);
CREATE TABLE IF NOT EXISTS audit_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  sub TEXT REFERENCES users(sub) ON DELETE SET NULL,
  type TEXT NOT NULL,
  metadata TEXT,
  ip TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS revoked_tokens (
  jti TEXT PRIMARY KEY,
  sub TEXT NOT NULL REFERENCES users(sub) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_audit_events_sub_created ON audit_events(sub, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_events_created ON audit_events(created_at DESC);
`;
const UPDATED_AT = `strftime('%Y-%m-%dT%H:%M:%fZ','now')`;

/** True only for SQLite uniqueness violations — other DB errors must surface as 500s. */
export function isUniqueViolation(error: unknown): boolean {
  const err = error as { code?: string; message?: string } | null;
  return err?.code === "SQLITE_CONSTRAINT_UNIQUE" || /UNIQUE constraint failed/.test(err?.message ?? "");
}

export class AuthDb {
  private readonly db: Database.Database;

  constructor(dbPath: string) {
    fs.mkdirSync(path.dirname(dbPath), { recursive: true });
    this.db = new Database(dbPath);
    this.db.pragma("journal_mode = WAL");
    this.db.pragma("synchronous = NORMAL");
    this.db.pragma("foreign_keys = ON");
    this.db.pragma("busy_timeout = 5000");
    // One current schema only (migration-standards.md): no runtime
    // upgrades of older tables. Pre-release databases are recreated by
    // operator seed tooling, never migrated by this code path.
    this.db.exec(SCHEMA);
  }

  insertUser(user: NewUser): UserRecord {
    this.db
      .prepare(
        `INSERT INTO users (sub, username, name, password_hash)
         VALUES (@sub, @username, @name, @passwordHash)`,
      )
      .run(user);
    const row = this.getUserBySub(user.sub);
    if (!row) {
      throw new Error(`Failed to read user row ${user.sub}`);
    }
    return row;
  }

  getUserBySub(sub: string): UserRecord | undefined {
    const row = this.db.prepare("SELECT * FROM users WHERE sub = ?").get(sub) as UserRow | undefined;
    return row ? toRecord(row) : undefined;
  }

  getUserByUsername(username: string): UserRecord | undefined {
    const row = this.db
      .prepare("SELECT * FROM users WHERE username = ? COLLATE NOCASE")
      .get(username) as UserRow | undefined;
    return row ? toRecord(row) : undefined;
  }

  private userListClause(options: ListUsersOptions): { where: string; params: Record<string, unknown> } {
    const clauses = ["deleted_at IS NULL"];
    const params: Record<string, unknown> = {};
    if (options.q) {
      const pattern = `%${options.q.replace(/[%_\\]/g, "\\$&")}%`;
      clauses.push("(username LIKE @q ESCAPE '\\' OR name LIKE @q ESCAPE '\\')");
      params.q = pattern;
    }
    if (options.username) {
      clauses.push("username = @username COLLATE NOCASE");
      params.username = options.username;
    }
    return { where: clauses.join(" AND "), params };
  }

  listUsers(options: ListUsersOptions): IdentityUser[] {
    const { where, params } = this.userListClause(options);
    const rows = this.db
      .prepare(
        `SELECT * FROM users WHERE ${where}
         ORDER BY created_at DESC, sub DESC LIMIT @limit OFFSET @offset`,
      )
      .all({ ...params, limit: options.limit, offset: options.offset }) as UserRow[];
    return rows.map((row) => toIdentity(toRecord(row)));
  }

  countMatchingUsers(options: Omit<ListUsersOptions, "limit" | "offset">): number {
    const { where, params } = this.userListClause({ ...options, limit: 0, offset: 0 });
    const row = this.db.prepare(`SELECT COUNT(*) AS count FROM users WHERE ${where}`).get(params) as {
      count: number;
    };
    return row.count;
  }

  updateProfile(
    sub: string,
    patch: { username?: string; name?: string; isActive?: boolean },
  ): UserRecord | undefined {
    const sets: string[] = [`updated_at = ${UPDATED_AT}`];
    const params: Record<string, unknown> = { sub };
    if (patch.username !== undefined) {
      sets.push("username = @username");
      params.username = patch.username;
    }
    if (patch.name !== undefined) {
      sets.push("name = @name");
      params.name = patch.name;
    }
    if (patch.isActive !== undefined) {
      sets.push("is_active = @isActive");
      params.isActive = patch.isActive ? 1 : 0;
    }
    this.db.prepare(`UPDATE users SET ${sets.join(", ")} WHERE sub = @sub`).run(params);
    return this.getUserBySub(sub);
  }

  setPassword(sub: string, passwordHash: string): void {
    this.db
      .prepare(
        `UPDATE users SET password_hash = ?, token_version = token_version + 1,
           updated_at = ${UPDATED_AT} WHERE sub = ?`,
      )
      .run(passwordHash, sub);
  }

  /** Invalidate every outstanding access token for this user. */
  bumpTokenVersion(sub: string): void {
    this.db
      .prepare(`UPDATE users SET token_version = token_version + 1, updated_at = ${UPDATED_AT} WHERE sub = ?`)
      .run(sub);
  }

  banUser(sub: string, bannedUntil: number, reason: string | null): UserRecord | undefined {
    this.db
      .prepare(`UPDATE users SET banned_until = ?, ban_reason = ?, updated_at = ${UPDATED_AT} WHERE sub = ?`)
      .run(bannedUntil, reason, sub);
    return this.getUserBySub(sub);
  }

  unbanUser(sub: string): UserRecord | undefined {
    this.db
      .prepare(`UPDATE users SET banned_until = NULL, ban_reason = NULL, updated_at = ${UPDATED_AT} WHERE sub = ?`)
      .run(sub);
    return this.getUserBySub(sub);
  }

  softDeleteUser(sub: string): boolean {
    const result = this.db
      .prepare(
        `UPDATE users SET deleted_at = ${UPDATED_AT}, is_active = 0,
           token_version = token_version + 1, updated_at = ${UPDATED_AT}
         WHERE sub = ? AND deleted_at IS NULL`,
      )
      .run(sub);
    return result.changes > 0;
  }

  restoreUser(sub: string): UserRecord | undefined {
    const result = this.db
      .prepare(
        `UPDATE users SET deleted_at = NULL, is_active = 1, updated_at = ${UPDATED_AT}
         WHERE sub = ? AND deleted_at IS NOT NULL`,
      )
      .run(sub);
    return result.changes > 0 ? this.getUserBySub(sub) : undefined;
  }

  /** Hard-delete a soft-deleted user. Refresh/account tokens cascade; audit rows survive anonymized. */
  purgeUser(sub: string): boolean {
    const result = this.db.prepare("DELETE FROM users WHERE sub = ? AND deleted_at IS NOT NULL").run(sub);
    return result.changes > 0;
  }

  listActiveSessions(sub: string, nowSeconds = Math.floor(Date.now() / 1000)): SessionSummary[] {
    const rows = this.db
      .prepare(
        `SELECT * FROM refresh_tokens WHERE sub = ? AND revoked_at IS NULL AND expires_at > ?
         ORDER BY created_at DESC`,
      )
      .all(sub, nowSeconds) as RefreshRow[];
    // Rotation revokes predecessors, so normally one live row per family;
    // dedupe defensively, keeping the newest.
    const byFamily = new Map<string, RefreshTokenRow>();
    for (const row of rows.map(toRefreshRow)) {
      if (!byFamily.has(row.familyId)) byFamily.set(row.familyId, row);
    }
    return [...byFamily.values()].map((row) => ({
      familyId: row.familyId,
      jti: row.jti,
      createdAt: row.createdAt,
      expiresAt: row.expiresAt,
      tokenVersion: row.tokenVersion,
    }));
  }

  /** True while the family has a live (unrevoked, unexpired) refresh token. */
  hasActiveRefreshFamily(sub: string, familyId: string): boolean {
    const now = Math.floor(Date.now() / 1000);
    const row = this.db
      .prepare(
        `SELECT 1 AS ok FROM refresh_tokens
         WHERE sub = ? AND family_id = ? AND revoked_at IS NULL AND expires_at > ? LIMIT 1`,
      )
      .get(sub, familyId, now) as { ok: number } | undefined;
    return row !== undefined;
  }

  /** Denylist one access token by jti until its own expiry (single-token revocation). */
  revokeTokenJti(jti: string, sub: string, expiresAt: number): void {
    this.db
      .prepare(
        `INSERT INTO revoked_tokens (jti, sub, expires_at) VALUES (?, ?, ?)
         ON CONFLICT(jti) DO NOTHING`,
      )
      .run(jti, sub, expiresAt);
  }

  isTokenRevoked(jti: string): boolean {
    const row = this.db.prepare("SELECT 1 AS ok FROM revoked_tokens WHERE jti = ?").get(jti) as
      | { ok: number }
      | undefined;
    return row !== undefined;
  }

  pruneRevokedTokens(nowSeconds: number): number {
    const result = this.db.prepare("DELETE FROM revoked_tokens WHERE expires_at <= ?").run(nowSeconds);
    return result.changes;
  }

  revokeRefreshFamilyForUser(sub: string, familyId: string): number {
    const result = this.db
      .prepare(
        `UPDATE refresh_tokens SET revoked_at = ${UPDATED_AT}
         WHERE sub = ? AND family_id = ? AND revoked_at IS NULL`,
      )
      .run(sub, familyId);
    return result.changes;
  }

  /** Issue a token, consuming every older unconsumed token of the same purpose for the user. */
  issueAccountToken(row: {
    jti: string;
    sub: string;
    purpose: string;
    tokenHash: string;
    expiresAt: number;
  }): void {
    const issue = this.db.transaction(() => {
      this.consumeAllAccountTokens(row.sub, row.purpose);
      this.db
        .prepare(
          `INSERT INTO account_tokens (jti, sub, purpose, token_hash, expires_at)
           VALUES (@jti, @sub, @purpose, @tokenHash, @expiresAt)`,
        )
        .run(row);
    });
    issue();
  }

  getAccountTokenByHash(tokenHash: string): AccountTokenRow | undefined {
    const row = this.db.prepare("SELECT * FROM account_tokens WHERE token_hash = ?").get(tokenHash) as
      | AccountTokenDbRow
      | undefined;
    return row ? toAccountTokenRow(row) : undefined;
  }

  /**
   * Token metadata for one user (optionally one purpose), newest first.
   * Selects metadata columns only - token digests never leave the table.
   */
  listAccountTokensMetadata(
    sub: string,
    options: { purpose?: string; limit: number; offset: number },
  ): AccountTokenSummary[] {
    const columns = "jti, purpose, expires_at, consumed_at, created_at";
    const rows = (
      options.purpose
        ? this.db
            .prepare(
              `SELECT ${columns} FROM account_tokens WHERE sub = ? AND purpose = ?
               ORDER BY created_at DESC, jti DESC LIMIT ? OFFSET ?`,
            )
            .all(sub, options.purpose, options.limit, options.offset)
        : this.db
            .prepare(
              `SELECT ${columns} FROM account_tokens WHERE sub = ?
               ORDER BY created_at DESC, jti DESC LIMIT ? OFFSET ?`,
            )
            .all(sub, options.limit, options.offset)
    ) as AccountTokenMetadataRow[];
    return rows.map(toAccountTokenMetadata);
  }

  countAccountTokens(sub: string, purpose?: string): number {
    const row = (
      purpose
        ? this.db
            .prepare("SELECT COUNT(*) AS count FROM account_tokens WHERE sub = ? AND purpose = ?")
            .get(sub, purpose)
        : this.db.prepare("SELECT COUNT(*) AS count FROM account_tokens WHERE sub = ?").get(sub)
    ) as { count: number };
    return row.count;
  }

  consumeAccountToken(jti: string): boolean {
    const result = this.db
      .prepare(`UPDATE account_tokens SET consumed_at = ${UPDATED_AT} WHERE jti = ? AND consumed_at IS NULL`)
      .run(jti);
    return result.changes > 0;
  }

  consumeAllAccountTokens(sub: string, purpose: string): number {
    const result = this.db
      .prepare(
        `UPDATE account_tokens SET consumed_at = ${UPDATED_AT}
         WHERE sub = ? AND purpose = ? AND consumed_at IS NULL`,
      )
      .run(sub, purpose);
    return result.changes;
  }

  pruneExpiredAccountTokens(nowSeconds: number): number {
    const result = this.db.prepare("DELETE FROM account_tokens WHERE expires_at <= ?").run(nowSeconds);
    return result.changes;
  }

  insertEvent(event: {
    sub: string | null;
    type: string;
    metadata?: Record<string, unknown>;
    ip?: string | null;
  }): void {
    this.db
      .prepare("INSERT INTO audit_events (sub, type, metadata, ip) VALUES (?, ?, ?, ?)")
      .run(event.sub, event.type, event.metadata ? JSON.stringify(event.metadata) : null, event.ip ?? null);
  }

  private eventClause(filter: { sub?: string; type?: string }): { where: string; params: Record<string, unknown> } {
    const clauses: string[] = [];
    const params: Record<string, unknown> = {};
    if (filter.sub) {
      clauses.push("sub = @sub");
      params.sub = filter.sub;
    }
    if (filter.type) {
      clauses.push("type = @type");
      params.type = filter.type;
    }
    return { where: clauses.length ? `WHERE ${clauses.join(" AND ")}` : "", params };
  }

  listEvents(filter: { sub?: string; type?: string; limit: number; offset: number }): AuditEvent[] {
    const { where, params } = this.eventClause(filter);
    const rows = this.db
      .prepare(`SELECT * FROM audit_events ${where} ORDER BY id DESC LIMIT @limit OFFSET @offset`)
      .all({ ...params, limit: filter.limit, offset: filter.offset }) as AuditEventRow[];
    return rows.map(toAuditEvent);
  }

  countEvents(filter: { sub?: string; type?: string }): number {
    const { where, params } = this.eventClause(filter);
    const row = this.db.prepare(`SELECT COUNT(*) AS count FROM audit_events ${where}`).get(params) as {
      count: number;
    };
    return row.count;
  }

  pruneEventsOlderThan(days: number): number {
    const result = this.db
      .prepare("DELETE FROM audit_events WHERE created_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)")
      .run(`-${days} days`);
    return result.changes;
  }

  insertRefresh(row: {
    jti: string;
    sub: string;
    familyId: string;
    tokenHash: string;
    tokenVersion: number;
    expiresAt: number;
  }): void {
    this.db
      .prepare(
        `INSERT INTO refresh_tokens (jti, sub, family_id, token_hash, token_version, expires_at)
         VALUES (@jti, @sub, @familyId, @tokenHash, @tokenVersion, @expiresAt)`,
      )
      .run(row);
  }

  getRefreshByHash(tokenHash: string): RefreshTokenRow | undefined {
    const row = this.db.prepare("SELECT * FROM refresh_tokens WHERE token_hash = ?").get(tokenHash) as
      | RefreshRow
      | undefined;
    return row ? toRefreshRow(row) : undefined;
  }

  /**
   * Mark `oldJti` replaced by `newRow` in one immediate transaction. Returns
   * false when `oldJti` was already rotated/revoked (a concurrent refresh
   * won the race), so the caller can treat the loser as token reuse instead
   * of minting a second live token in the same family.
   */
  rotateRefreshToken(
    oldJti: string,
    newRow: { jti: string; sub: string; familyId: string; tokenHash: string; tokenVersion: number; expiresAt: number },
  ): boolean {
    const rotate = this.db.transaction(() => {
      const result = this.db
        .prepare(
          `UPDATE refresh_tokens SET replaced_by_jti = ?, revoked_at = ${UPDATED_AT}
           WHERE jti = ? AND revoked_at IS NULL`,
        )
        .run(newRow.jti, oldJti);
      if (result.changes !== 1) return false;
      this.insertRefresh(newRow);
      return true;
    });
    return rotate.immediate();
  }

  revokeRefreshFamily(familyId: string): number {
    const result = this.db
      .prepare(`UPDATE refresh_tokens SET revoked_at = ${UPDATED_AT} WHERE family_id = ? AND revoked_at IS NULL`)
      .run(familyId);
    return result.changes;
  }

  revokeAllRefreshTokens(sub: string): number {
    const result = this.db
      .prepare(`UPDATE refresh_tokens SET revoked_at = ${UPDATED_AT} WHERE sub = ? AND revoked_at IS NULL`)
      .run(sub);
    return result.changes;
  }

  pruneExpiredRefreshTokens(nowSeconds: number): number {
    const result = this.db
      .prepare("DELETE FROM refresh_tokens WHERE expires_at <= ?")
      .run(nowSeconds);
    return result.changes;
  }

  countUsers(): { total: number; active: number } {
    const total = this.db
      .prepare("SELECT COUNT(*) AS count FROM users WHERE deleted_at IS NULL")
      .get() as { count: number };
    const active = this.db
      .prepare("SELECT COUNT(*) AS count FROM users WHERE deleted_at IS NULL AND is_active = 1")
      .get() as { count: number };
    return { total: total.count, active: active.count };
  }

  countRefreshTokens(nowSeconds: number): { total: number; active: number } {
    const total = this.db.prepare("SELECT COUNT(*) AS count FROM refresh_tokens").get() as {
      count: number;
    };
    const row = this.db
      .prepare("SELECT COUNT(*) AS count FROM refresh_tokens WHERE revoked_at IS NULL AND expires_at > ?")
      .get(nowSeconds) as { count: number };
    return { total: total.count, active: row.count };
  }

  getSetting(key: string): string | undefined {
    const row = this.db.prepare("SELECT value FROM settings WHERE key = ?").get(key) as
      | { value: string }
      | undefined;
    return row?.value;
  }

  setSetting(key: string, value: string): void {
    this.db
      .prepare(
        `INSERT INTO settings (key, value) VALUES (?, ?)
         ON CONFLICT(key) DO UPDATE SET value = excluded.value,
           updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
      )
      .run(key, value);
  }

  ping(): boolean {
    try {
      this.db.prepare("SELECT 1").get();
      return true;
    } catch {
      return false;
    }
  }

  close(): void {
    this.db.close();
  }
}
