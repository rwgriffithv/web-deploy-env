import type { FastifyInstance, FastifyReply, FastifyRequest } from "fastify";
import {
  audit,
  bearerToken,
  buildTokenPair,
  issueTokenPair,
  newFamilyId,
  resolveAccessUser,
  resolveAccountToken,
} from "../access.js";
import { hashRefreshToken } from "../auth.js";
import type { Config } from "../config.js";
import { isBanned, isUniqueViolation, toIdentity, type AuthDb } from "../db.js";
import { HttpError } from "../errors.js";
import { counters } from "../metrics.js";
import { hashPassword, verifyPassword } from "../password.js";
import { clientIp, type RateLimiter } from "../rate-limit.js";
import type { SettingsStore } from "../settings.js";
import { bodyRecord, requirePassword, requireString, requireUsername } from "../validate.js";

export interface SessionDeps {
  config: Config;
  db: AuthDb;
  settings: SettingsStore;
  limiter: RateLimiter;
}

// Verified against when the identifier names no account, so unknown-user
// logins cost the same scrypt work as wrong-password logins.
const DUMMY_PASSWORD_HASH = hashPassword("dummy-password-for-timing-equalization");

function rateLimited(reply: FastifyReply, resetAt: number): void {
  counters.rateLimited += 1;
  const retryAfter = Math.max(Math.ceil((resetAt - Date.now()) / 1000), 1);
  reply.header("Retry-After", String(retryAfter));
  void reply.code(429).send({ error: "rate_limited" });
}

function requireAccess(deps: SessionDeps, token: string | null) {
  if (!deps.config.signingSecret) {
    throw new HttpError(503, "signing_secret_not_configured");
  }
  const resolved = token ? resolveAccessUser(deps.config, deps.db, token) : null;
  if (!resolved) {
    throw new HttpError(401, "invalid_access_token");
  }
  return resolved;
}

export function registerSessionRoutes(app: FastifyInstance, deps: SessionDeps): void {
  const { config, db, settings, limiter } = deps;
  const windowMs = () => settings.get("rate_limit_window_seconds") * 1000;

  app.post("/auth/api/v1/login", async (req, reply) => {
    const body = bodyRecord(req.body);
    const identifier = requireString(body, "identifier", 254).trim();
    const password = body.password;
    if (typeof password !== "string" || password === "") {
      throw new HttpError(400, "password_required");
    }
    const ip = clientIp(req);
    const byIp = limiter.hit(`login-ip:${ip}`, settings.get("login_rate_limit_per_ip"), windowMs());
    if (!byIp.allowed) return rateLimited(reply, byIp.resetAt);

    // Username is the only identifier (it may itself be email-shaped).
    const user = db.getUserByUsername(identifier);
    const passwordOk = verifyPassword(password, user?.passwordHash ?? DUMMY_PASSWORD_HASH);
    if (!user || !passwordOk) {
      // The per-identifier limit counts failures only, and a correct
      // password is never blocked by it: otherwise anyone who knows a
      // username could lock its owner out for the window.
      const byId = limiter.hit(
        `login-id:${identifier.toLowerCase()}`,
        settings.get("login_rate_limit_per_identifier"),
        windowMs(),
      );
      if (!byId.allowed) return rateLimited(reply, byId.resetAt);
      counters.loginFailures += 1;
      audit(db, user?.sub ?? null, "login.failed", { identifier }, ip);
      throw new HttpError(401, "invalid_credentials");
    }
    // A proven password clears earlier failures for this identifier.
    limiter.reset(`login-id:${identifier.toLowerCase()}`);
    if (user.deletedAt !== null || !user.isActive) {
      counters.loginFailures += 1;
      audit(db, user.sub, "login.failed", { identifier, reason: "account_disabled" }, ip);
      throw new HttpError(403, "account_disabled");
    }
    if (isBanned(user)) {
      counters.loginFailures += 1;
      audit(db, user.sub, "login.failed", { identifier, reason: "account_banned" }, ip);
      return reply.code(403).send({ error: "account_banned", bannedUntil: user.bannedUntil });
    }
    counters.logins += 1;
    audit(db, user.sub, "login.succeeded", undefined, ip);
    return issueTokenPair(config, db, settings, user, newFamilyId());
  });

  app.post("/auth/api/v1/refresh", async (req, reply) => {
    const body = bodyRecord(req.body);
    const refreshToken = requireString(body, "refreshToken", 512);
    const byIp = limiter.hit(`refresh-ip:${clientIp(req)}`, settings.get("refresh_rate_limit_per_ip"), windowMs());
    if (!byIp.allowed) return rateLimited(reply, byIp.resetAt);

    const row = db.getRefreshByHash(hashRefreshToken(refreshToken));
    if (!row) {
      throw new HttpError(401, "invalid_refresh_token");
    }
    if (row.revokedAt !== null) {
      // A rotated-away token presented again means it leaked: kill the family.
      if (row.replacedByJti !== null) {
        db.revokeRefreshFamily(row.familyId);
        audit(db, row.sub, "session.reuse_detected", { familyId: row.familyId }, clientIp(req));
        throw new HttpError(401, "refresh_reuse_detected");
      }
      throw new HttpError(401, "invalid_refresh_token");
    }
    if (row.expiresAt <= Math.floor(Date.now() / 1000)) {
      throw new HttpError(401, "invalid_refresh_token");
    }
    const user = db.getUserBySub(row.sub);
    if (!user || user.deletedAt !== null || !user.isActive || isBanned(user) || user.tokenVersion !== row.tokenVersion) {
      throw new HttpError(401, "invalid_refresh_token");
    }
    const issued = buildTokenPair(config, settings, user, row.familyId);
    if (!db.rotateRefreshToken(row.jti, issued.refreshRow)) {
      // Lost a race with a concurrent rotation: this presentation is
      // indistinguishable from reuse, so fail closed and kill the family.
      db.revokeRefreshFamily(row.familyId);
      audit(db, row.sub, "session.reuse_detected", { familyId: row.familyId }, clientIp(req));
      throw new HttpError(401, "refresh_reuse_detected");
    }
    counters.refreshes += 1;
    return issued.pair;
  });

  app.post("/auth/api/v1/logout", async (req) => {
    const body = bodyRecord(req.body);
    const raw = body.refreshToken;
    if (raw !== undefined && raw !== null) {
      if (typeof raw !== "string" || raw === "") {
        throw new HttpError(400, "invalid_refresh_token");
      }
      const row = db.getRefreshByHash(hashRefreshToken(raw));
      if (row) {
        db.revokeRefreshFamily(row.familyId);
        audit(db, row.sub, "session.revoked", { familyId: row.familyId }, clientIp(req));
      }
    }
    return { success: true };
  });

  app.get("/auth/api/v1/me", async (req) => {
    const { claims, user } = requireAccess(deps, bearerToken(req.headers.authorization));
    return { user: toIdentity(user), expiresAt: claims.exp };
  });

  // Single-token revocation: denylist the presented access token's jti
  // (valid until its expiry). The session's refresh chain is untouched
  // unless a refreshToken is also presented — token, session, and global
  // (token_version) revocation are three separate granularities.
  app.post("/auth/api/v1/revoke", async (req) => {
    const { claims, user } = requireAccess(deps, bearerToken(req.headers.authorization));
    db.revokeTokenJti(claims.jti, user.sub, claims.exp);
    audit(db, user.sub, "token.revoked", { jti: claims.jti }, clientIp(req));
    const rawBody = (req.body ?? {}) as Record<string, unknown>;
    if (typeof rawBody.refreshToken === "string" && rawBody.refreshToken) {
      const row = db.getRefreshByHash(hashRefreshToken(rawBody.refreshToken));
      if (row && row.sub === user.sub) {
        db.revokeRefreshFamily(row.familyId);
        audit(db, user.sub, "session.revoked", { familyId: row.familyId }, clientIp(req));
      }
    }
    return { success: true };
  });

  app.post("/auth/api/v1/change-password", async (req) => {
    const { user } = requireAccess(deps, bearerToken(req.headers.authorization));
    const body = bodyRecord(req.body);
    const current = body.currentPassword;
    if (typeof current !== "string" || current === "") {
      throw new HttpError(400, "currentPassword_required");
    }
    if (!verifyPassword(current, user.passwordHash)) {
      throw new HttpError(401, "invalid_credentials");
    }
    const next = requirePassword(body, "newPassword", settings.get("password_min_length"));
    db.setPassword(user.sub, hashPassword(next));
    db.revokeAllRefreshTokens(user.sub);
    // Any password change invalidates outstanding reset links for this user.
    db.consumeAllAccountTokens(user.sub, "password_reset");
    audit(db, user.sub, "password.changed", undefined, clientIp(req));
    const updated = db.getUserBySub(user.sub);
    if (!updated) {
      throw new HttpError(401, "invalid_access_token");
    }
    return issueTokenPair(config, db, settings, updated, newFamilyId());
  });

  // Non-secret policy values so apps can render forms without duplicating
  // deployment defaults. No credential required (still backend-only in the
  // reference deployment, like every other route here).
  app.get("/auth/api/v1/config", async () => ({
    passwordMinLength: settings.get("password_min_length"),
    accessTtlSeconds: settings.get("access_ttl_seconds"),
    refreshTtlSeconds: settings.get("refresh_ttl_seconds"),
    tokenTtlSeconds: settings.get("token_ttl_seconds"),
  }));

  app.get("/auth/api/v1/sessions", async (req) => {
    const { user } = requireAccess(deps, bearerToken(req.headers.authorization));
    return { items: db.listActiveSessions(user.sub) };
  });

  app.delete<{ Params: { familyId: string } }>("/auth/api/v1/sessions/:familyId", async (req) => {
    const { user } = requireAccess(deps, bearerToken(req.headers.authorization));
    const revoked = db.revokeRefreshFamilyForUser(user.sub, req.params.familyId);
    if (revoked === 0) {
      throw new HttpError(404, "session_not_found");
    }
    audit(db, user.sub, "session.revoked", { familyId: req.params.familyId }, clientIp(req));
    return { success: true };
  });

  app.patch("/auth/api/v1/me", async (req) => {
    const { user } = requireAccess(deps, bearerToken(req.headers.authorization));
    const body = bodyRecord(req.body);
    const patch: { username?: string; name?: string } = {};
    const changedFields: string[] = [];
    if (body.name !== undefined) {
      patch.name = requireString(body, "name", 128).trim();
      changedFields.push("name");
    }
    if (body.username !== undefined) {
      const username = requireUsername(body);
      const clash = db.getUserByUsername(username);
      if (clash && clash.sub !== user.sub) {
        throw new HttpError(409, "username_taken");
      }
      patch.username = username;
      changedFields.push("username");
    }
    if (Object.keys(patch).length === 0) {
      throw new HttpError(400, "no_fields_provided");
    }
    try {
      db.updateProfile(user.sub, patch);
    } catch (error) {
      if (isUniqueViolation(error)) {
        throw new HttpError(409, "username_taken");
      }
      throw error;
    }
    if (changedFields.length > 0) {
      audit(db, user.sub, "user.updated", { fields: changedFields }, clientIp(req));
    }
    const updated = db.getUserBySub(user.sub);
    if (!updated) {
      throw new HttpError(401, "invalid_access_token");
    }
    return toIdentity(updated);
  });

  const confirmRateLimited = (req: FastifyRequest, reply: FastifyReply): boolean => {
    const result = limiter.hit(
      `token-confirm-ip:${clientIp(req)}`,
      settings.get("token_confirm_rate_limit_per_ip"),
      windowMs(),
    );
    if (!result.allowed) {
      rateLimited(reply, result.resetAt);
      return true;
    }
    return false;
  };

  app.post("/auth/api/v1/password-reset/confirm", async (req, reply) => {
    if (confirmRateLimited(req, reply)) return;
    const body = bodyRecord(req.body);
    const token = requireString(body, "token", 512);
    const newPassword = requirePassword(body, "newPassword", settings.get("password_min_length"));
    const { jti, user } = resolveAccountToken(deps.db, token, "password_reset");
    if (!db.consumeAccountToken(jti)) {
      throw new HttpError(401, "invalid_token");
    }
    db.setPassword(user.sub, hashPassword(newPassword));
    db.revokeAllRefreshTokens(user.sub);
    db.consumeAllAccountTokens(user.sub, "password_reset");
    audit(db, user.sub, "password.reset_completed", undefined, clientIp(req));
    return { success: true };
  });

}
