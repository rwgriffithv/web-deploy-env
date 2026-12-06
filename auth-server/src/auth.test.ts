import crypto from "node:crypto";
import { describe, expect, it } from "vitest";
import {
  createAccessToken,
  generateRefreshToken,
  hashRefreshToken,
  safeEqual,
  verifyAccessToken,
} from "./auth.js";

const SECRET = "test-signing-secret";
const USER = { sub: "sub-1", username: "alice", email: "alice@example.com", name: "Alice", tokenVersion: 1 };
const NOW = 1_700_000_000;

describe("access tokens", () => {
  it("round-trips claims including the family binding", () => {
    const { token, expiresAt } = createAccessToken(SECRET, USER, 600, "fam-1", NOW);
    const claims = verifyAccessToken(SECRET, token, NOW);
    expect(claims).toMatchObject({ sub: "sub-1", username: "alice", tv: 1, fam: "fam-1", exp: expiresAt });
    expect(expiresAt).toBe(NOW + 600);
  });

  it("rejects correctly-signed tokens without a family binding", () => {
    // Hand-craft an unbound payload: valid signature, no fam claim.
    // Current format only — unbound tokens are rejected outright.
    const payload = {
      typ: "access",
      sub: "sub-1",
      username: "alice",
      email: "alice@example.com",
      name: "Alice",
      tv: 1,
      jti: "unbound-jti",
      iat: NOW,
      exp: NOW + 600,
    };
    const encoded = Buffer.from(JSON.stringify(payload)).toString("base64url");
    const signature = crypto.createHmac("sha256", SECRET).update(encoded).digest("base64url");
    expect(verifyAccessToken(SECRET, `${encoded}.${signature}`, NOW)).toBeNull();
  });

  it("rejects expired tokens", () => {
    const { token } = createAccessToken(SECRET, USER, -10, "fam-1", NOW);
    expect(verifyAccessToken(SECRET, token, NOW)).toBeNull();
  });

  it("rejects tampered payloads and wrong secrets", () => {
    const { token } = createAccessToken(SECRET, USER, 600, "fam-1", NOW);
    const [encoded, signature] = token.split(".");
    const forged = `${Buffer.from(JSON.stringify({ ...USER, sub: "admin" })).toString("base64url")}.${signature}`;
    expect(verifyAccessToken(SECRET, forged, NOW)).toBeNull();
    expect(verifyAccessToken("other-secret", token, NOW)).toBeNull();
    expect(verifyAccessToken(SECRET, `${encoded}.deadbeef`, NOW)).toBeNull();
    expect(verifyAccessToken(SECRET, "not-a-token", NOW)).toBeNull();
  });
});

describe("refresh token hashing", () => {
  it("is deterministic and token-dependent", () => {
    const token = generateRefreshToken();
    expect(hashRefreshToken(token)).toBe(hashRefreshToken(token));
    expect(hashRefreshToken(token)).not.toBe(token);
    expect(hashRefreshToken(generateRefreshToken())).not.toBe(hashRefreshToken(token));
  });
});

describe("safeEqual", () => {
  it("compares by content and length", () => {
    expect(safeEqual("abc", "abc")).toBe(true);
    expect(safeEqual("abc", "abd")).toBe(false);
    expect(safeEqual("abc", "abcd")).toBe(false);
  });
});
