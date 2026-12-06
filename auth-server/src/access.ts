import crypto from "node:crypto";
import { createAccessToken, generateOpaqueToken, generateRefreshToken, hashOpaqueToken, hashRefreshToken, verifyAccessToken, type AccessTokenClaims } from "./auth.js";
import type { Config } from "./config.js";
import { isBanned, toIdentity, type AuthDb, type IdentityUser, type UserRecord } from "./db.js";
import { HttpError } from "./errors.js";
import type { SettingsStore } from "./settings.js";

export interface TokenPair {
  accessToken: string;
  accessExpiresAt: number;
  refreshToken: string;
  refreshExpiresAt: number;
  user: IdentityUser;
}

export interface IssuedTokenPair {
  pair: TokenPair;
  refreshRow: {
    jti: string;
    sub: string;
    familyId: string;
    tokenHash: string;
    tokenVersion: number;
    expiresAt: number;
  };
}

/** Build a token pair and its refresh row without persisting anything yet. */
export function buildTokenPair(
  config: Config,
  settings: SettingsStore,
  user: UserRecord,
  familyId: string,
): IssuedTokenPair {
  if (!config.signingSecret) {
    throw new HttpError(503, "signing_secret_not_configured");
  }
  const { token: accessToken, expiresAt: accessExpiresAt } = createAccessToken(
    config.signingSecret,
    user,
    settings.get("access_ttl_seconds"),
    familyId,
  );
  const refreshToken = generateRefreshToken();
  const refreshExpiresAt = Math.floor(Date.now() / 1000) + settings.get("refresh_ttl_seconds");
  const refreshRow = {
    jti: crypto.randomUUID(),
    sub: user.sub,
    familyId,
    tokenHash: hashRefreshToken(refreshToken),
    tokenVersion: user.tokenVersion,
    expiresAt: refreshExpiresAt,
  };
  return {
    pair: { accessToken, accessExpiresAt, refreshToken, refreshExpiresAt, user: toIdentity(user) },
    refreshRow,
  };
}

export function issueTokenPair(
  config: Config,
  db: AuthDb,
  settings: SettingsStore,
  user: UserRecord,
  familyId: string,
): TokenPair {
  const issued = buildTokenPair(config, settings, user, familyId);
  db.insertRefresh(issued.refreshRow);
  return issued.pair;
}

export function newFamilyId(): string {
  return crypto.randomUUID();
}

/**
 * Resolve an access token to its live user record: signature + expiry, then
 * existence, deletion, activation, and the revocation counter. Returns null
 * for every ordinary failure so callers can answer with one generic error.
 */
export function resolveAccessUser(
  config: Config,
  db: AuthDb,
  token: string,
): { claims: AccessTokenClaims; user: UserRecord } | null {
  if (!config.signingSecret || !token) return null;
  const claims = verifyAccessToken(config.signingSecret, token);
  if (!claims) return null;
  const user = db.getUserBySub(claims.sub);
  if (!user || user.deletedAt !== null || !user.isActive || isBanned(user) || user.tokenVersion !== claims.tv) {
    return null;
  }
  if (db.isTokenRevoked(claims.jti)) {
    return null;
  }
  // Access tokens are family-bound (fam is required at verification):
  // revoking or logging out the session kills its access tokens at once.
  if (!db.hasActiveRefreshFamily(user.sub, claims.fam)) {
    return null;
  }
  return { claims, user };
}

/** Record an audit event. Best effort: auditing must never fail the operation it describes. */
export function audit(
  db: AuthDb,
  sub: string | null,
  type: string,
  metadata?: Record<string, unknown>,
  ip?: string | null,
): void {
  try {
    db.insertEvent({ sub, type, metadata, ip: ip ?? null });
  } catch {
    // Intentionally swallowed; see above.
  }
}

/** Hard upper bound for an app-requested account-token TTL (7 days). */
export const MAX_ACCOUNT_TOKEN_TTL_SECONDS = 7 * 24 * 60 * 60;

/**
 * Issue a single-use account token for an app-defined purpose. The raw
 * token is returned once for the app to deliver out-of-band (inbox, email,
 * support channel, QR - delivery is the app's job); only its SHA-256 digest
 * is stored. Older unconsumed tokens of the same purpose are invalidated.
 * `ttlSeconds` defaults to the `token_ttl_seconds` setting.
 */
export function issueAccountToken(
  db: AuthDb,
  settings: SettingsStore,
  user: UserRecord,
  purpose: string,
  ttlSeconds?: number,
): { token: string; expiresAt: number } {
  const token = generateOpaqueToken();
  const expiresAt = Math.floor(Date.now() / 1000) + (ttlSeconds ?? settings.get("token_ttl_seconds"));
  db.issueAccountToken({
    jti: crypto.randomUUID(),
    sub: user.sub,
    purpose,
    tokenHash: hashOpaqueToken(token),
    expiresAt,
  });
  return { token, expiresAt };
}

/**
 * Resolve a presented account token for one exact purpose: it must exist,
 * match the purpose, be unconsumed and unexpired, and belong to a live
 * (existing, undeleted, active, unbanned) account. All failures collapse to
 * one generic 401 so callers never leak which check failed.
 */
export function resolveAccountToken(
  db: AuthDb,
  token: string,
  purpose: string,
): { jti: string; user: UserRecord } {
  const row = db.getAccountTokenByHash(hashOpaqueToken(token));
  if (
    !row ||
    row.purpose !== purpose ||
    row.consumedAt !== null ||
    row.expiresAt <= Math.floor(Date.now() / 1000)
  ) {
    throw new HttpError(401, "invalid_token");
  }
  const user = db.getUserBySub(row.sub);
  if (!user || user.deletedAt !== null || !user.isActive || isBanned(user)) {
    throw new HttpError(401, "invalid_token");
  }
  return { jti: row.jti, user };
}

export function bearerToken(header: string | undefined): string | null {
  const match = header?.match(/^Bearer\s+(.+)$/);
  return match?.[1] ?? null;
}
