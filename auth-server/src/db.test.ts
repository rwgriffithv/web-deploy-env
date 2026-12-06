import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { AuthDb, isBanned } from "./db.js";

const dirs: string[] = [];

afterEach(() => {
  for (const dir of dirs.splice(0)) {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

function makeDb(): AuthDb {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "auth-db-"));
  dirs.push(dir);
  return new AuthDb(path.join(dir, "auth.db"));
}

function seedUser(db: AuthDb, username = "alice") {
  return db.insertUser({
    sub: crypto.randomUUID(),
    username,
    name: username,
    passwordHash: "salt:hash",
  });
}

describe("AuthDb users", () => {
  it("inserts and finds users by sub and username (case-insensitive), including email-shaped usernames", () => {
    const db = makeDb();
    const user = seedUser(db);
    expect(db.getUserBySub(user.sub)?.username).toBe("alice");
    expect(db.getUserByUsername("ALICE")?.sub).toBe(user.sub);
    expect(db.getUserByUsername("nobody")).toBeUndefined();

    const shaped = seedUser(db, "carol@example.com");
    expect(db.getUserByUsername("CAROL@EXAMPLE.COM")?.sub).toBe(shaped.sub);
    db.close();
  });

  it("enforces unique username", () => {
    const db = makeDb();
    seedUser(db);
    expect(() =>
      db.insertUser({ sub: crypto.randomUUID(), username: "Alice", name: "x", passwordHash: "h" }),
    ).toThrow();
    db.close();
  });

  it("updates profiles, bumps token_version on password set, and soft-deletes", () => {
    const db = makeDb();
    const user = seedUser(db);
    const updated = db.updateProfile(user.sub, { name: "Alice A", isActive: false });
    expect(updated?.name).toBe("Alice A");
    expect(updated?.isActive).toBe(false);

    db.setPassword(user.sub, "new:hash");
    expect(db.getUserBySub(user.sub)?.tokenVersion).toBe(user.tokenVersion + 1);
    expect(db.getUserBySub(user.sub)?.passwordHash).toBe("new:hash");

    expect(db.softDeleteUser(user.sub)).toBe(true);
    expect(db.softDeleteUser(user.sub)).toBe(false);
    expect(db.listUsers({ limit: 10, offset: 0 })).toHaveLength(0);
    db.close();
  });
});

describe("AuthDb refresh tokens", () => {
  it("rotates tokens transactionally and revokes families", () => {
    const db = makeDb();
    const user = seedUser(db);
    const now = Math.floor(Date.now() / 1000);
    db.insertRefresh({
      jti: "jti-1",
      sub: user.sub,
      familyId: "fam-1",
      tokenHash: "hash-1",
      tokenVersion: 1,
      expiresAt: now + 3600,
    });

    expect(
      db.rotateRefreshToken("jti-1", {
        jti: "jti-2",
        sub: user.sub,
        familyId: "fam-1",
        tokenHash: "hash-2",
        tokenVersion: 1,
        expiresAt: now + 3600,
      }),
    ).toBe(true);

    const old = db.getRefreshByHash("hash-1");
    expect(old?.replacedByJti).toBe("jti-2");
    expect(old?.revokedAt).not.toBeNull();
    expect(db.getRefreshByHash("hash-2")?.revokedAt).toBeNull();

    // A concurrent loser must not mint a second live token in the family.
    expect(
      db.rotateRefreshToken("jti-1", {
        jti: "jti-3",
        sub: user.sub,
        familyId: "fam-1",
        tokenHash: "hash-3",
        tokenVersion: 1,
        expiresAt: now + 3600,
      }),
    ).toBe(false);
    expect(db.getRefreshByHash("hash-3")).toBeUndefined();

    expect(db.revokeRefreshFamily("fam-1")).toBe(1);
    expect(db.getRefreshByHash("hash-2")?.revokedAt).not.toBeNull();
    db.close();
  });

  it("prunes only expired tokens", () => {
    const db = makeDb();
    const user = seedUser(db);
    const now = Math.floor(Date.now() / 1000);
    db.insertRefresh({
      jti: "expired",
      sub: user.sub,
      familyId: "fam-x",
      tokenHash: "hash-expired",
      tokenVersion: 1,
      expiresAt: now - 10,
    });
    db.insertRefresh({
      jti: "live",
      sub: user.sub,
      familyId: "fam-x",
      tokenHash: "hash-live",
      tokenVersion: 1,
      expiresAt: now + 3600,
    });
    expect(db.pruneExpiredRefreshTokens(now)).toBe(1);
    expect(db.getRefreshByHash("hash-live")).toBeTruthy();
    db.close();
  });
});

describe("AuthDb account lifecycle", () => {
  it("filters lists by q/username and counts matches excluding deleted", () => {
    const db = makeDb();
    seedUser(db, "alice");
    seedUser(db, "alina");
    seedUser(db, "bob");
    expect(db.listUsers({ limit: 10, offset: 0, q: "ali" }).map((u) => u.username).sort()).toEqual([
      "alice",
      "alina",
    ]);
    expect(db.countMatchingUsers({ q: "ali" })).toBe(2);
    expect(db.listUsers({ limit: 10, offset: 0, username: "ALICE" })).toHaveLength(1);
    expect(db.countMatchingUsers({ username: "bob" })).toBe(1);
    db.close();
  });

  it("bans and unbans users, with timed bans expiring by time comparison", () => {
    const db = makeDb();
    const user = seedUser(db);
    expect(user.bannedUntil).toBeNull();
    expect(isBanned(user)).toBe(false);

    const now = Math.floor(Date.now() / 1000);
    const timed = db.banUser(user.sub, now + 3600, "abuse");
    expect(timed?.bannedUntil).toBe(now + 3600);
    expect(timed?.banReason).toBe("abuse");
    expect(isBanned(timed!, now + 3599)).toBe(true);
    expect(isBanned(timed!, now + 3600)).toBe(false);

    const farFuture = db.banUser(user.sub, now + 315360000, null);
    expect(isBanned(farFuture!)).toBe(true);

    const unbanned = db.unbanUser(user.sub);
    expect(unbanned?.bannedUntil).toBeNull();
    expect(unbanned?.banReason).toBeNull();
    expect(isBanned(unbanned!)).toBe(false);
    db.close();
  });

  it("restores soft-deleted users and purges only from the deleted state", () => {
    const db = makeDb();
    const user = seedUser(db);
    expect(db.purgeUser(user.sub)).toBe(false);
    db.softDeleteUser(user.sub);
    const restored = db.restoreUser(user.sub);
    expect(restored?.deletedAt).toBeNull();
    expect(restored?.isActive).toBe(true);
    expect(db.restoreUser(user.sub)).toBeUndefined();

    db.softDeleteUser(user.sub);
    expect(db.purgeUser(user.sub)).toBe(true);
    expect(db.getUserBySub(user.sub)).toBeUndefined();
    db.close();
  });

  it("issues account tokens superseding older ones, consumes them, and prunes expired", () => {
    const db = makeDb();
    const user = seedUser(db);
    const now = Math.floor(Date.now() / 1000);
    db.issueAccountToken({
      jti: "tok-1",
      sub: user.sub,
      purpose: "password_reset",
      tokenHash: "hash-1",
      expiresAt: now + 3600,
    });
    db.issueAccountToken({
      jti: "tok-2",
      sub: user.sub,
      purpose: "password_reset",
      tokenHash: "hash-2",
      expiresAt: now + 3600,
    });
    expect(db.getAccountTokenByHash("hash-1")?.consumedAt).not.toBeNull();
    expect(db.consumeAccountToken("tok-2")).toBe(true);
    expect(db.consumeAccountToken("tok-2")).toBe(false);

    db.issueAccountToken({
      jti: "tok-old",
      sub: user.sub,
      purpose: "password_reset",
      tokenHash: "hash-old",
      expiresAt: now - 5,
    });
    expect(db.pruneExpiredAccountTokens(now)).toBe(1);
    db.close();
  });

  it("tracks arbitrary purposes independently and lists metadata without digests", () => {
    const db = makeDb();
    const user = seedUser(db);
    const now = Math.floor(Date.now() / 1000);
    db.issueAccountToken({
      jti: "verify-1",
      sub: user.sub,
      purpose: "verify",
      tokenHash: "vhash-1",
      expiresAt: now + 3600,
    });
    db.issueAccountToken({
      jti: "invite-1",
      sub: user.sub,
      purpose: "invite",
      tokenHash: "ihash-1",
      expiresAt: now + 3600,
    });
    // Superseding is scoped to the purpose: issuing a new verify token
    // leaves the invite token alone.
    db.issueAccountToken({
      jti: "verify-2",
      sub: user.sub,
      purpose: "verify",
      tokenHash: "vhash-2",
      expiresAt: now + 7200,
    });
    expect(db.getAccountTokenByHash("vhash-1")?.consumedAt).not.toBeNull();
    expect(db.getAccountTokenByHash("ihash-1")?.consumedAt).toBeNull();

    const all = db.listAccountTokensMetadata(user.sub, { limit: 10, offset: 0 });
    // History includes superseded tokens; consumedAt distinguishes them.
    expect(all.map((item) => item.purpose).sort()).toEqual(["invite", "verify", "verify"]);
    expect(all[0]).not.toHaveProperty("tokenHash");
    const onlyVerify = db.listAccountTokensMetadata(user.sub, { purpose: "verify", limit: 10, offset: 0 });
    expect(onlyVerify).toHaveLength(2);
    expect(onlyVerify[0]?.jti).toBe("verify-2");
    expect(onlyVerify[0]?.consumedAt).toBeNull();
    expect(db.listAccountTokensMetadata(user.sub, { limit: 1, offset: 1 })).toHaveLength(1);
    db.close();
  });

  it("records and lists audit events, and prunes by retention", () => {
    const db = makeDb();
    const user = seedUser(db);
    db.insertEvent({ sub: user.sub, type: "user.created", metadata: { username: "alice" }, ip: "203.0.113.7" });
    db.insertEvent({ sub: null, type: "login.failed", metadata: { identifier: "nobody" } });

    const mine = db.listEvents({ sub: user.sub, limit: 10, offset: 0 });
    expect(mine).toHaveLength(1);
    expect(mine[0]).toMatchObject({ type: "user.created", ip: "203.0.113.7" });
    expect(mine[0]?.metadata).toEqual({ username: "alice" });
    expect(db.countEvents({ type: "login.failed" })).toBe(1);
    expect(db.pruneEventsOlderThan(3650)).toBe(0);
    db.close();
  });

  it("lists active sessions per family and revokes one for a user", () => {
    const db = makeDb();
    const user = seedUser(db);
    const now = Math.floor(Date.now() / 1000);
    db.insertRefresh({
      jti: "s1",
      sub: user.sub,
      familyId: "fam-a",
      tokenHash: "ha",
      tokenVersion: 1,
      expiresAt: now + 3600,
    });
    db.insertRefresh({
      jti: "s2",
      sub: user.sub,
      familyId: "fam-b",
      tokenHash: "hb",
      tokenVersion: 1,
      expiresAt: now + 3600,
    });
    db.insertRefresh({
      jti: "s3",
      sub: user.sub,
      familyId: "fam-expired",
      tokenHash: "hc",
      tokenVersion: 1,
      expiresAt: now - 5,
    });
    // Expired (but unrevoked, pre-GC) families are not active sessions.
    expect(db.listActiveSessions(user.sub).map((s) => s.familyId).sort()).toEqual(["fam-a", "fam-b"]);
    expect(db.revokeRefreshFamilyForUser(user.sub, "fam-a")).toBe(1);
    expect(db.revokeRefreshFamilyForUser(user.sub, "fam-a")).toBe(0);
    expect(db.listActiveSessions(user.sub)).toHaveLength(1);
    expect(db.hasActiveRefreshFamily(user.sub, "fam-a")).toBe(false);
    expect(db.hasActiveRefreshFamily(user.sub, "fam-b")).toBe(true);
    db.close();
  });


  it("treats LIKE metacharacters in q as literals", () => {
    const db = makeDb();
    seedUser(db, "a_b");
    seedUser(db, "axb");
    expect(db.listUsers({ limit: 10, offset: 0, q: "a_b" }).map((u) => u.username)).toEqual(["a_b"]);
    expect(db.countMatchingUsers({ q: "%" })).toBe(0);
    db.close();
  });


  it("denylists single tokens by jti and prunes expired entries", () => {
    const db = makeDb();
    const user = seedUser(db);
    const now = Math.floor(Date.now() / 1000);
    expect(db.isTokenRevoked("jti-1")).toBe(false);
    db.revokeTokenJti("jti-1", user.sub, now + 3600);
    db.revokeTokenJti("jti-1", user.sub, now + 3600);
    expect(db.isTokenRevoked("jti-1")).toBe(true);
    db.revokeTokenJti("jti-old", user.sub, now - 5);
    expect(db.pruneRevokedTokens(now)).toBe(1);
    expect(db.isTokenRevoked("jti-1")).toBe(true);
    db.close();
  });
});
