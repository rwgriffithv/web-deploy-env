import crypto from "node:crypto";
import type { FastifyRequest } from "fastify";
import { HttpError } from "./errors.js";

export interface UploadGrant {
  purpose: "upload";
  jti: string;
  exp: number;
  maxBytes: number;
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

export function signUrlPath(secret: string, urlPath: string, exp: number): string {
  return crypto
    .createHmac("sha256", secret)
    .update(`${urlPath}\n${exp}`)
    .digest("hex");
}

export function verifySignedUrl(
  secret: string,
  urlPath: string,
  exp: number,
  signature: string,
  now = Math.floor(Date.now() / 1000),
): boolean {
  if (!Number.isInteger(exp) || exp <= now) {
    return false;
  }
  return safeEqual(signUrlPath(secret, urlPath, exp), signature);
}

export function createUploadGrant(secret: string, maxBytes: number, ttlSeconds: number): string {
  const payload: UploadGrant = {
    purpose: "upload",
    jti: crypto.randomBytes(16).toString("hex"),
    exp: Math.floor(Date.now() / 1000) + ttlSeconds,
    maxBytes,
  };
  const encoded = base64UrlEncode(JSON.stringify(payload));
  return `${encoded}.${hmac(secret, encoded)}`;
}

export function verifyUploadGrant(
  secret: string,
  token: string,
  now = Math.floor(Date.now() / 1000),
): UploadGrant {
  const [encoded, signature] = token.split(".");
  if (!encoded || !signature || !safeEqual(hmac(secret, encoded), signature)) {
    throw new HttpError(401, "invalid_upload_grant");
  }
  let payload: unknown;
  try {
    payload = JSON.parse(Buffer.from(encoded, "base64url").toString("utf8"));
  } catch {
    throw new HttpError(401, "invalid_upload_grant");
  }
  if (
    typeof payload !== "object" ||
    payload === null ||
    (payload as UploadGrant).purpose !== "upload" ||
    typeof (payload as UploadGrant).jti !== "string" ||
    typeof (payload as UploadGrant).exp !== "number" ||
    typeof (payload as UploadGrant).maxBytes !== "number" ||
    (payload as UploadGrant).exp <= now
  ) {
    throw new HttpError(401, "invalid_upload_grant");
  }
  return payload as UploadGrant;
}

export function uploadGrantFromHeader(header: string | null | undefined, secret: string): UploadGrant {
  const match = header?.match(/^Upload\s+(.+)$/);
  if (!match) {
    throw new HttpError(401, "upload_grant_required");
  }
  return verifyUploadGrant(secret, match[1] ?? "");
}

export function uploadGrantFromRequest(req: FastifyRequest, secret: string | null): UploadGrant {
  if (!secret) {
    throw new HttpError(503, "signing_secret_not_configured");
  }
  return uploadGrantFromHeader(req.headers.authorization, secret);
}
