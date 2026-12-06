import { describe, expect, it } from "vitest";
import {
  createUploadGrant,
  safeEqual,
  signUrlPath,
  verifySignedUrl,
  verifyUploadGrant,
} from "./auth.js";
import { HttpError } from "./errors.js";

const SECRET = "test-secret";

describe("auth", () => {
  it("verifies a valid signed URL", () => {
    const exp = Math.floor(Date.now() / 1000) + 60;
    const sig = signUrlPath(SECRET, "/media/private/abc/original.png", exp);
    expect(verifySignedUrl(SECRET, "/media/private/abc/original.png", exp, sig)).toBe(true);
  });

  it("rejects expired, tampered, and wrong-path signatures", () => {
    const exp = Math.floor(Date.now() / 1000) + 60;
    const sig = signUrlPath(SECRET, "/media/private/abc/original.png", exp);
    const tampered = `${sig[0] === "0" ? "1" : "0"}${sig.slice(1)}`;
    expect(verifySignedUrl(SECRET, "/media/private/abc/original.png", exp - 120, sig)).toBe(false);
    expect(verifySignedUrl(SECRET, "/media/private/abc/original.png", exp, tampered)).toBe(false);
    expect(verifySignedUrl(SECRET, "/media/private/abc/thumb.avif", exp, sig)).toBe(false);
  });

  it("creates and verifies upload grants", () => {
    const token = createUploadGrant(SECRET, 1024, 300);
    const grant = verifyUploadGrant(SECRET, token);
    expect(grant.purpose).toBe("upload");
    expect(grant.maxBytes).toBe(1024);
    expect(grant.exp).toBeGreaterThan(Math.floor(Date.now() / 1000));
  });

  it("rejects tampered and expired upload grants", () => {
    const token = createUploadGrant(SECRET, 1024, 300);
    const [payload] = token.split(".");
    expect(() => verifyUploadGrant(SECRET, `${payload}.A`)).toThrow(HttpError);
    const expired = createUploadGrant(SECRET, 1024, -10);
    expect(() => verifyUploadGrant(SECRET, expired)).toThrow(HttpError);
  });

  it("compares strings safely", () => {
    expect(safeEqual("abc", "abc")).toBe(true);
    expect(safeEqual("abc", "abd")).toBe(false);
    expect(safeEqual("abc", "abcd")).toBe(false);
  });
});
