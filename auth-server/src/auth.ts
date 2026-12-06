import crypto from "node:crypto";
import type { FastifyRequest } from "fastify";
import { HttpError } from "./errors.js";

export interface AccessTokenClaims {
  typ: "access";
  sub: string;
  username: string;
  name: string;
  /** Snapshot of the user's token_version at issuance; revocation bumps it. */
  tv: number;
  /** Refresh-token family (session) this token belongs to. Required. */
  fam: string;
  jti: string;
  iat: number;
  exp: number;
}

function base64UrlEncode(value: Buffer | string): string {
  return Buffer.from(value).toString("base64url");
}

function hmac(secret: string, value: string): string {
  return crypto.createHmac("sha256", secret).update(value).digest("base64url");
}

export function safeEqual(a: string, b: string): boolean {
  const bufA = Buffer.from(a);
  const bufB = Buffer.from(b);
  if (bufA.length !== bufB.length) {
    return false;
  }
  return crypto.timingSafeEqual(bufA, bufB);
}

/** Management/introspection APIs are authenticated by the shared service token. */
export function requireApiToken(req: FastifyRequest, token: string | null): void {
  if (!token) {
    throw new HttpError(503, "api_token_not_configured");
  }
  const header = req.headers.authorization;
  const match = header?.match(/^Bearer\s+(.+)$/);
  if (!match || !safeEqual(match[1] ?? "", token)) {
    throw new HttpError(401, "unauthorized");
  }
}

export function createAccessToken(
  secret: string,
  user: { sub: string; username: string; name: string; tokenVersion: number },
  ttlSeconds: number,
  familyId: string,
  now = Math.floor(Date.now() / 1000),
): { token: string; expiresAt: number } {
  const claims: AccessTokenClaims = {
    typ: "access",
    sub: user.sub,
    username: user.username,
    name: user.name,
    tv: user.tokenVersion,
    fam: familyId,
    jti: crypto.randomBytes(16).toString("hex"),
    iat: now,
    exp: now + ttlSeconds,
  };
  const encoded = base64UrlEncode(JSON.stringify(claims));
  return { token: `${encoded}.${hmac(secret, encoded)}`, expiresAt: claims.exp };
}

export function verifyAccessToken(
  secret: string,
  token: string,
  now = Math.floor(Date.now() / 1000),
): AccessTokenClaims | null {
  const parts = token.split(".");
  if (parts.length !== 2) return null;
  const [encoded, signature] = parts as [string, string];
  if (!encoded || !signature || !safeEqual(hmac(secret, encoded), signature)) {
    return null;
  }
  let payload: unknown;
  try {
    payload = JSON.parse(Buffer.from(encoded, "base64url").toString("utf8"));
  } catch {
    return null;
  }
  if (typeof payload !== "object" || payload === null) return null;
  const claims = payload as Partial<AccessTokenClaims>;
  if (
    claims.typ !== "access" ||
    typeof claims.sub !== "string" ||
    typeof claims.username !== "string" ||
    typeof claims.name !== "string" ||
    typeof claims.tv !== "number" ||
    typeof claims.fam !== "string" ||
    claims.fam === "" ||
    typeof claims.jti !== "string" ||
    typeof claims.exp !== "number" ||
    claims.exp <= now
  ) {
    return null;
  }
  return claims as AccessTokenClaims;
}

/** Refresh tokens are opaque; only this digest is ever stored. */
export function generateRefreshToken(): string {
  return crypto.randomBytes(32).toString("base64url");
}

export function hashRefreshToken(token: string): string {
  return crypto.createHash("sha256").update(token).digest("hex");
}

/** Generic opaque bearer tokens (account tokens); same construction as refresh tokens. */
export function generateOpaqueToken(): string {
  return crypto.randomBytes(32).toString("base64url");
}

export function hashOpaqueToken(token: string): string {
  return crypto.createHash("sha256").update(token).digest("hex");
}
