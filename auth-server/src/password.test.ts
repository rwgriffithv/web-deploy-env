import { describe, expect, it } from "vitest";
import { hashPassword, verifyPassword } from "./password.js";

describe("password", () => {
  it("hashPassword produces salt:hash format", () => {
    const hashed = hashPassword("test-password");
    expect(hashed).toContain(":");
    const [salt, hash] = hashed.split(":");
    expect(salt).toBeTruthy();
    expect(hash).toBeTruthy();
    expect(hashed).not.toContain("test-password");
  });

  it("verifyPassword returns true for correct password", () => {
    const hashed = hashPassword("correct-password");
    expect(verifyPassword("correct-password", hashed)).toBe(true);
  });

  it("verifyPassword returns false for incorrect password", () => {
    const hashed = hashPassword("real-password");
    expect(verifyPassword("wrong-password", hashed)).toBe(false);
  });

  it("verifyPassword returns false for a malformed stored hash", () => {
    expect(verifyPassword("x", "no-colon")).toBe(false);
    expect(verifyPassword("x", "salt:short")).toBe(false);
  });

  it("hashes are salted (same password, different hashes)", () => {
    expect(hashPassword("same-password")).not.toBe(hashPassword("same-password"));
  });
});
