import crypto from "node:crypto";
import type { FastifyInstance } from "fastify";
import {
  audit,
  issueAccountToken,
  MAX_ACCOUNT_TOKEN_TTL_SECONDS,
  resolveAccessUser,
  resolveAccountToken,
} from "../access.js";
import { requireApiToken } from "../auth.js";
import type { Config } from "../config.js";
import { isBanned, isUniqueViolation, toIdentity, type AuthDb } from "../db.js";
import { HttpError } from "../errors.js";
import { counters } from "../metrics.js";
import { hashPassword, verifyPassword } from "../password.js";
import { clientIp, type RateLimiter } from "../rate-limit.js";
import type { SettingsStore } from "../settings.js";
import { bodyRecord, requirePassword, requirePurpose, requireString, requireUsername } from "../validate.js";

export interface ApiDeps {
  config: Config;
  db: AuthDb;
  settings: SettingsStore;
  limiter: RateLimiter;
}

function clamp(value: number, min: number, max: number): number {
  return Math.min(Math.max(value, min), max);
}

/**
 * Coerce a query value to a finite integer within [min, max]. Absent, empty,
 * non-numeric, infinite, and fractional inputs all resolve safely instead of
 * reaching SQLite as a REAL (which fails with `datatype mismatch`).
 */
function intQuery(value: unknown, fallback: number, min: number, max: number): number {
  if (value === undefined || value === null || value === "") return fallback;
  const parsed = Number(value);
  if (!Number.isFinite(parsed)) return fallback;
  return clamp(Math.floor(parsed), min, max);
}

function getExistingOr404(deps: ApiDeps, sub: string) {
  const user = deps.db.getUserBySub(sub);
  if (!user || user.deletedAt !== null) {
    throw new HttpError(404, "not_found");
  }
  return user;
}

export function registerApiRoutes(app: FastifyInstance, deps: ApiDeps): Promise<void> {
  return (async () => {
    app.register(
      async (scope) => {
        scope.addHook("preHandler", async (req) => {
          requireApiToken(req, deps.config.apiToken);
        });

        scope.post("/users", async (req, reply) => {
          const body = bodyRecord(req.body);
          const username = requireUsername(body);
          const name = requireString(body, "name", 128).trim();
          const password = requirePassword(body, "password", deps.settings.get("password_min_length"));
          if (deps.db.getUserByUsername(username)) {
            throw new HttpError(409, "username_taken");
          }
          let user;
          try {
            user = deps.db.insertUser({
              sub: crypto.randomUUID(),
              username,
              name,
              passwordHash: hashPassword(password),
            });
          } catch (error) {
            // Unique index is the backstop for check-then-insert races;
            // any other DB failure surfaces as a 500, not a misleading 409.
            if (isUniqueViolation(error)) {
              throw new HttpError(409, "username_taken");
            }
            throw error;
          }
          audit(deps.db, user.sub, "user.created", { username: user.username });
          return reply.code(201).send(toIdentity(user));
        });

        scope.get("/users", async (req) => {
          const query = req.query as Record<string, unknown>;
          const limit = intQuery(query.limit, 50, 1, 200);
          const offset = intQuery(query.offset, 0, 0, Number.MAX_SAFE_INTEGER);
          const q = typeof query.q === "string" && query.q.trim() ? query.q.trim().slice(0, 128) : undefined;
          const username =
            typeof query.username === "string" && query.username.trim() ? query.username.trim() : undefined;
          const filter = { q, username };
          return {
            items: deps.db.listUsers({ ...filter, limit, offset }),
            total: deps.db.countMatchingUsers(filter),
            limit,
            offset,
          };
        });

        scope.get<{ Params: { sub: string } }>("/users/:sub", async (req) => {
          return toIdentity(getExistingOr404(deps, req.params.sub));
        });

        scope.patch<{ Params: { sub: string } }>("/users/:sub", async (req) => {
          const existing = getExistingOr404(deps, req.params.sub);
          const body = bodyRecord(req.body);
          const patch: { username?: string; name?: string; isActive?: boolean } = {};
          if (body.username !== undefined) {
            const username = requireUsername(body);
            const clash = deps.db.getUserByUsername(username);
            if (clash && clash.sub !== existing.sub) {
              throw new HttpError(409, "username_taken");
            }
            patch.username = username;
          }
          if (body.name !== undefined) {
            patch.name = requireString(body, "name", 128).trim();
          }
          if (body.isActive !== undefined) {
            if (typeof body.isActive !== "boolean") {
              throw new HttpError(400, "invalid_is_active");
            }
            patch.isActive = body.isActive;
          }
          if (Object.keys(patch).length === 0) {
            throw new HttpError(400, "no_fields_provided");
          }
          let updated;
          try {
            updated = deps.db.updateProfile(existing.sub, patch);
          } catch (error) {
            if (isUniqueViolation(error)) {
              throw new HttpError(409, "username_taken");
            }
            throw error;
          }
          if (!updated) {
            throw new HttpError(404, "not_found");
          }
          audit(deps.db, updated.sub, "user.updated", { fields: Object.keys(patch) });
          return toIdentity(updated);
        });

        scope.delete<{ Params: { sub: string }; Querystring: { purge?: string } }>(
          "/users/:sub",
          async (req) => {
            if (req.query.purge === "true") {
              const user = deps.db.getUserBySub(req.params.sub);
              if (!user) {
                throw new HttpError(404, "not_found");
              }
              if (user.deletedAt === null) {
                throw new HttpError(409, "user_not_deleted");
              }
              const username = user.username;
              deps.db.purgeUser(user.sub);
              audit(deps.db, null, "user.purged", { purgedSub: user.sub, username });
              return { success: true, purged: true };
            }
            getExistingOr404(deps, req.params.sub);
            deps.db.revokeAllRefreshTokens(req.params.sub);
            deps.db.softDeleteUser(req.params.sub);
            audit(deps.db, req.params.sub, "user.deleted");
            return { success: true };
          },
        );

        scope.post<{ Params: { sub: string } }>("/users/:sub/restore", async (req) => {
          const user = deps.db.getUserBySub(req.params.sub);
          if (!user) {
            throw new HttpError(404, "not_found");
          }
          if (user.deletedAt === null) {
            throw new HttpError(409, "user_not_deleted");
          }
          const restored = deps.db.restoreUser(user.sub);
          if (!restored) {
            throw new HttpError(404, "not_found");
          }
          audit(deps.db, restored.sub, "user.restored");
          return toIdentity(restored);
        });

        // Ban ≠ deactivate ≠ delete: login/refresh/validation reject while
        // banned_until is in the future; refresh rows are preserved, so a
        // timed ban (or an unban) restores access without re-login only if
        // the refresh token itself is still valid.
        scope.post<{ Params: { sub: string } }>("/users/:sub/ban", async (req) => {
          const user = getExistingOr404(deps, req.params.sub);
          const body = (req.body ?? {}) as Record<string, unknown>;
          // All bans are timed; there is no permanent ban. Extend by re-banning.
          if (typeof body.durationSeconds !== "number") {
            throw new HttpError(400, "invalid_duration");
          }
          const duration = body.durationSeconds;
          if (!Number.isInteger(duration) || duration <= 0 || duration > 315360000) {
            throw new HttpError(400, "invalid_duration");
          }
          const bannedUntil = Math.floor(Date.now() / 1000) + duration;
          let reason: string | null = null;
          if (body.reason !== undefined && body.reason !== null) {
            if (typeof body.reason !== "string" || body.reason.trim() === "" || body.reason.length > 256) {
              throw new HttpError(400, "invalid_reason");
            }
            reason = body.reason.trim();
          }
          const banned = deps.db.banUser(user.sub, bannedUntil, reason);
          if (!banned) {
            throw new HttpError(404, "not_found");
          }
          audit(deps.db, banned.sub, "user.banned", { bannedUntil, reason });
          return toIdentity(banned);
        });

        scope.post<{ Params: { sub: string } }>("/users/:sub/unban", async (req) => {
          const user = getExistingOr404(deps, req.params.sub);
          if (!isBanned(user)) {
            throw new HttpError(409, "user_not_banned");
          }
          const unbanned = deps.db.unbanUser(user.sub);
          if (!unbanned) {
            throw new HttpError(404, "not_found");
          }
          audit(deps.db, unbanned.sub, "user.unbanned");
          return toIdentity(unbanned);
        });

        scope.get<{ Params: { sub: string } }>("/users/:sub/sessions", async (req) => {
          getExistingOr404(deps, req.params.sub);
          return { items: deps.db.listActiveSessions(req.params.sub) };
        });

        scope.delete<{ Params: { sub: string; familyId: string } }>(
          "/users/:sub/sessions/:familyId",
          async (req) => {
            getExistingOr404(deps, req.params.sub);
            const revoked = deps.db.revokeRefreshFamilyForUser(req.params.sub, req.params.familyId);
            if (revoked === 0) {
              throw new HttpError(404, "session_not_found");
            }
            audit(deps.db, req.params.sub, "session.revoked", { familyId: req.params.familyId });
            return { success: true };
          },
        );

        scope.post<{ Params: { sub: string } }>("/users/:sub/tokens", async (req, reply) => {
          const user = getExistingOr404(deps, req.params.sub);
          const body = bodyRecord(req.body);
          const purpose = requirePurpose(body);
          let ttlSeconds: number | undefined;
          if (body.ttlSeconds !== undefined) {
            const ttl = Number(body.ttlSeconds);
            if (!Number.isInteger(ttl) || ttl < 60 || ttl > MAX_ACCOUNT_TOKEN_TTL_SECONDS) {
              throw new HttpError(400, "invalid_ttl");
            }
            ttlSeconds = ttl;
          }
          const issued = issueAccountToken(deps.db, deps.settings, user, purpose, ttlSeconds);
          audit(deps.db, user.sub, "token.issued", { purpose });
          return reply.code(201).send({ token: issued.token, expiresAt: issued.expiresAt, purpose });
        });

        scope.get<{ Params: { sub: string } }>("/users/:sub/tokens", async (req) => {
          const user = getExistingOr404(deps, req.params.sub);
          const query = req.query as Record<string, unknown>;
          const purpose = typeof query.purpose === "string" && query.purpose ? query.purpose : undefined;
          const limit = intQuery(query.limit, 50, 1, 200);
          const offset = intQuery(query.offset, 0, 0, Number.MAX_SAFE_INTEGER);
          return {
            items: deps.db.listAccountTokensMetadata(user.sub, { purpose, limit, offset }),
            total: deps.db.countAccountTokens(user.sub, purpose),
            limit,
            offset,
          };
        });

        // Generic confirmation for app-defined purposes. The service proves
        // the token was minted for this exact purpose and consumes it once,
        // then the app applies its own effect (at most once: the app must be
        // idempotent). Password reset keeps its dedicated endpoint because
        // the service owns that effect.
        scope.post("/tokens/confirm", async (req, reply) => {
          const windowMs = deps.settings.get("rate_limit_window_seconds") * 1000;
          const limited = deps.limiter.hit(
            `token-confirm-ip:${clientIp(req)}`,
            deps.settings.get("token_confirm_rate_limit_per_ip"),
            windowMs,
          );
          if (!limited.allowed) {
            reply.header("Retry-After", String(Math.max(Math.ceil((limited.resetAt - Date.now()) / 1000), 1)));
            return reply.code(429).send({ error: "rate_limited" });
          }
          const body = bodyRecord(req.body);
          const token = requireString(body, "token", 512);
          const purpose = requirePurpose(body);
          if (purpose === "password_reset") {
            throw new HttpError(400, "use_password_reset_confirm");
          }
          const { jti, user } = resolveAccountToken(deps.db, token, purpose);
          if (!deps.db.consumeAccountToken(jti)) {
            throw new HttpError(401, "invalid_token");
          }
          audit(deps.db, user.sub, "token.consumed", { purpose });
          return { sub: user.sub, username: user.username, purpose };
        });

        scope.post<{ Params: { sub: string } }>("/users/:sub/password", async (req) => {
          const existing = getExistingOr404(deps, req.params.sub);
          const body = bodyRecord(req.body);
          // Idempotent: a matching password changes nothing (no token
          // revocation, no audit), so convergent startup configuration can
          // call this on every boot without logging users out. Checked before
          // the policy so a raised minimum length never rejects a password
          // that is not actually changing.
          const submitted = body.password;
          if (
            typeof submitted === "string" &&
            submitted.length > 0 &&
            submitted.length <= 1024 &&
            verifyPassword(submitted, existing.passwordHash)
          ) {
            return { success: true, changed: false };
          }
          const password = requirePassword(body, "password", deps.settings.get("password_min_length"));
          deps.db.setPassword(existing.sub, hashPassword(password));
          deps.db.revokeAllRefreshTokens(existing.sub);
          deps.db.consumeAllAccountTokens(existing.sub, "password_reset");
          audit(deps.db, existing.sub, "password.reset");
          return { success: true, changed: true };
        });

        scope.post<{ Params: { sub: string } }>("/users/:sub/revoke-tokens", async (req) => {
          const existing = getExistingOr404(deps, req.params.sub);
          deps.db.bumpTokenVersion(existing.sub);
          deps.db.revokeAllRefreshTokens(existing.sub);
          audit(deps.db, existing.sub, "tokens.revoked");
          return { success: true };
        });

        // Service-token only: the caller (the app) still renders one generic
        // message to browsers; `found`/the token are for the app to deliver
        // out-of-band (inbox, email, support channel), never to echo back.
        scope.post("/password-reset/request", async (req, reply) => {
          const body = bodyRecord(req.body);
          const identifier = requireString(body, "identifier", 254).trim();
          const windowMs = deps.settings.get("rate_limit_window_seconds") * 1000;
          const limited = deps.limiter.hit(
            `password-reset-request:${identifier.toLowerCase()}`,
            deps.settings.get("login_rate_limit_per_identifier"),
            windowMs,
          );
          if (!limited.allowed) {
            reply.header(
              "Retry-After",
              String(Math.max(Math.ceil((limited.resetAt - Date.now()) / 1000), 1)),
            );
            return reply.code(429).send({ error: "rate_limited" });
          }
          const user = deps.db.getUserByUsername(identifier);
          if (!user || user.deletedAt !== null || !user.isActive || isBanned(user)) {
            return { found: false };
          }
          const issued = issueAccountToken(deps.db, deps.settings, user, "password_reset");
          audit(deps.db, user.sub, "password.reset_requested", { identifier });
          return { found: true, token: issued.token, expiresAt: issued.expiresAt };
        });

        scope.get("/events", async (req) => {
          const query = req.query as Record<string, unknown>;
          const limit = intQuery(query.limit, 50, 1, 200);
          const offset = intQuery(query.offset, 0, 0, Number.MAX_SAFE_INTEGER);
          const filter = {
            sub: typeof query.sub === "string" && query.sub ? query.sub : undefined,
            type: typeof query.type === "string" && query.type ? query.type : undefined,
          };
          return {
            items: deps.db.listEvents({ ...filter, limit, offset }),
            total: deps.db.countEvents(filter),
            limit,
            offset,
          };
        });

        scope.post<{ Params: { sub: string } }>("/users/:sub/revoke-token", async (req) => {
          const existing = getExistingOr404(deps, req.params.sub);
          const body = bodyRecord(req.body);
          const jti = requireString(body, "jti", 128).trim();
          const expiresAt = Number(body.expiresAt);
          const now = Math.floor(Date.now() / 1000);
          if (!Number.isInteger(expiresAt) || expiresAt <= now || expiresAt > now + 31 * 24 * 60 * 60) {
            throw new HttpError(400, "invalid_expires_at");
          }
          deps.db.revokeTokenJti(jti, existing.sub, expiresAt);
          audit(deps.db, existing.sub, "token.revoked", { jti });
          return { success: true };
        });

        scope.post("/introspect", async (req) => {
          const body = bodyRecord(req.body);
          const token = typeof body.accessToken === "string" ? body.accessToken : "";
          const resolved = resolveAccessUser(deps.config, deps.db, token);
          if (!resolved) {
            return { active: false };
          }
          const user = toIdentity(resolved.user);
          return {
            active: true,
            sub: user.sub,
            username: user.username,
            name: user.name,
            expiresAt: resolved.claims.exp,
          };
        });

        scope.get("/settings", async () => ({
          settings: deps.settings.all(),
          definitions: deps.settings.definitions(),
        }));

        scope.patch("/settings", async (req) => {
          const body = bodyRecord(req.body);
          const settings = deps.settings.update(body);
          audit(deps.db, null, "settings.updated", { keys: Object.keys(body) });
          return { settings };
        });

        scope.get("/stats", async () => ({
          uptimeSeconds: Math.round(process.uptime()),
          counters,
          users: deps.db.countUsers(),
          refreshTokens: deps.db.countRefreshTokens(Math.floor(Date.now() / 1000)),
          settings: deps.settings.all(),
        }));

        scope.post("/maintenance/gc", async () => {
          const now = Math.floor(Date.now() / 1000);
          return {
            pruned: deps.db.pruneExpiredRefreshTokens(now),
            accountTokensPruned: deps.db.pruneExpiredAccountTokens(now),
            eventsPruned:
              deps.settings.get("audit_retention_days") > 0
                ? deps.db.pruneEventsOlderThan(deps.settings.get("audit_retention_days"))
                : 0,
            revokedTokensPruned: deps.db.pruneRevokedTokens(now),
          };
        });
      },
      { prefix: "/auth/api/v1" },
    );
  })();
}
