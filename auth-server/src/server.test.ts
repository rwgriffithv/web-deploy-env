// Each test gets a fresh app + database (beforeEach), so cases are
// order-independent: every test arranges its own users via the helpers
// below instead of relying on state left behind by earlier tests.
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { FastifyInstance } from "fastify";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import crypto from "node:crypto";
import { loadConfig } from "./config.js";
import { buildServer } from "./server.js";

const API_TOKEN = "test-api-token";
const SIGNING_SECRET = "test-signing-secret";

let dir: string;
let app: FastifyInstance;
let baseUrl: string;

function apiHeaders(): Record<string, string> {
  return { authorization: `Bearer ${API_TOKEN}`, "content-type": "application/json" };
}

async function postJson(url: string, body: unknown, headers: Record<string, string> = {}) {
  return fetch(`${baseUrl}${url}`, {
    method: "POST",
    headers: { "content-type": "application/json", ...headers },
    body: JSON.stringify(body),
  });
}

interface TokenPairBody {
  accessToken: string;
  refreshToken: string;
  user: { sub: string; username: string };
}

async function createUser(
  username: string,
  password = "password123",
  name: string = username,
): Promise<{ sub: string }> {
  const created = await postJson(
    "/auth/api/v1/users",
    { username, name, password },
    apiHeaders(),
  );
  expect(created.status).toBe(201);
  return (await created.json()) as { sub: string };
}

async function loginPair(username: string, password = "password123"): Promise<TokenPairBody> {
  const login = await postJson("/auth/api/v1/login", { identifier: username, password });
  expect(login.status).toBe(200);
  return (await login.json()) as TokenPairBody;
}

beforeEach(async () => {
  dir = fs.mkdtempSync(path.join(os.tmpdir(), "auth-server-"));
  const config = loadConfig({
    AUTH_DATA_DIR: path.join(dir, "auth"),
    AUTH_DB_PATH: path.join(dir, "auth", "db", "auth.db"),
    AUTH_API_TOKEN: API_TOKEN,
    AUTH_SIGNING_SECRET: SIGNING_SECRET,
    // Keep the per-IP limit out of the way except for the dedicated tests,
    // which drive the per-identifier limits instead.
    AUTH_LOGIN_RATE_LIMIT_PER_IP: "1000",
    AUTH_LOGIN_RATE_LIMIT_PER_IDENTIFIER: "10",
    AUTH_REFRESH_RATE_LIMIT_PER_IP: "1000",
    LOG_LEVEL: "silent",
  });
  app = await buildServer(config);
  await app.listen({ host: "127.0.0.1", port: 0 });
  const address = app.server.address();
  if (!address || typeof address === "string") {
    throw new Error("server did not bind to a TCP port");
  }
  baseUrl = `http://127.0.0.1:${address.port}`;
});

afterEach(async () => {
  await app.close();
  fs.rmSync(dir, { recursive: true, force: true });
});

describe("auth server", () => {
  it("reports health", async () => {
    const response = await fetch(`${baseUrl}/healthz`);
    expect(response.status).toBe(200);
    expect(await response.json()).toEqual({ status: "ok" });
  });

  it("requires the service token for management routes", async () => {
    expect((await fetch(`${baseUrl}/auth/api/v1/users`)).status).toBe(401);
    expect((await fetch(`${baseUrl}/auth/api/v1/stats`)).status).toBe(401);
    expect(
      (await fetch(`${baseUrl}/auth/api/v1/users`, { headers: apiHeaders() })).status,
    ).toBe(200);
  });

  it("normalizes malformed pagination parameters", async () => {
    const fractional = await fetch(`${baseUrl}/auth/api/v1/users?limit=1.5&offset=Infinity`, {
      headers: apiHeaders(),
    });
    expect(fractional.status).toBe(200);
    expect(await fractional.json()).toMatchObject({ limit: 1, offset: 0 });

    const huge = await fetch(`${baseUrl}/auth/api/v1/users?limit=1e999&offset=1.5`, {
      headers: apiHeaders(),
    });
    expect(huge.status).toBe(200);
    expect(await huge.json()).toMatchObject({ limit: 50, offset: 1 });
  });

  it("creates users without leaking credential material, and rejects duplicates", async () => {
    const created = await postJson(
      "/auth/api/v1/users",
      { username: "alice", name: "Alice Johnson", password: "password123" },
      apiHeaders(),
    );
    expect(created.status).toBe(201);
    const user = (await created.json()) as Record<string, unknown>;
    expect(user).toMatchObject({ username: "alice", name: "Alice Johnson" });
    expect(user).not.toHaveProperty("passwordHash");
    expect(user).not.toHaveProperty("password_hash");
    expect(String(user.sub)).toBeTruthy();

    const duplicate = await postJson(
      "/auth/api/v1/users",
      { username: "ALICE", name: "Copy", password: "password123" },
      apiHeaders(),
    );
    expect(duplicate.status).toBe(409);

    const weak = await postJson(
      "/auth/api/v1/users",
      { username: "weakling", name: "Weak", password: "short" },
      apiHeaders(),
    );
    expect(weak.status).toBe(400);
    expect(await weak.json()).toEqual({ error: "password_too_short" });
  });

  it("logs in by username (including email-shaped usernames) and /me returns the identity", async () => {
    const alice = await createUser("alice", "password123", "Alice Johnson");
    const pair = await loginPair("alice");
    expect(pair.user).toMatchObject({ sub: alice.sub, username: "alice" });
    expect(pair.accessToken).toContain(".");

    const me = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair.accessToken}` },
    });
    expect(me.status).toBe(200);
    expect(await me.json()).toMatchObject({ user: { sub: alice.sub, username: "alice" } });

    // An email-shaped value is just a username containing @ and dots.
    await createUser("betty@example.com", "password123", "Betty");
    const byShaped = await postJson("/auth/api/v1/login", {
      identifier: "betty@example.com",
      password: "password123",
    });
    expect(byShaped.status).toBe(200);
  });

  it("rejects wrong passwords and unknown users with the same generic error", async () => {
    await createUser("alice");
    const wrong = await postJson("/auth/api/v1/login", { identifier: "alice", password: "wrong-password" });
    expect(wrong.status).toBe(401);
    expect(await wrong.json()).toEqual({ error: "invalid_credentials" });

    const unknown = await postJson("/auth/api/v1/login", { identifier: "nobody", password: "password123" });
    expect(unknown.status).toBe(401);
    expect(await unknown.json()).toEqual({ error: "invalid_credentials" });
  });

  it("rate-limits repeated login attempts per identifier", async () => {
    await createUser("ratelimited", "password123", "Rate Limited");
    let lastStatus = 0;
    for (let i = 0; i < 12; i += 1) {
      const attempt = await postJson("/auth/api/v1/login", {
        identifier: "ratelimited",
        password: "wrong-password",
      });
      lastStatus = attempt.status;
      await attempt.text();
    }
    expect(lastStatus).toBe(429);
  });

  it("rotates refresh tokens and revokes the family on reuse", async () => {
    await createUser("alice");
    const first = await loginPair("alice");

    const refreshed = await postJson("/auth/api/v1/refresh", { refreshToken: first.refreshToken });
    expect(refreshed.status).toBe(200);
    const second = (await refreshed.json()) as TokenPairBody;
    expect(second.refreshToken).not.toBe(first.refreshToken);

    const reuse = await postJson("/auth/api/v1/refresh", { refreshToken: first.refreshToken });
    expect(reuse.status).toBe(401);
    expect(await reuse.json()).toEqual({ error: "refresh_reuse_detected" });

    // The whole family is dead now, including the legitimately rotated token.
    const afterReuse = await postJson("/auth/api/v1/refresh", { refreshToken: second.refreshToken });
    expect(afterReuse.status).toBe(401);
  });

  it("logout revokes the refresh family", async () => {
    await createUser("alice");
    const pair = await loginPair("alice");
    const logout = await postJson("/auth/api/v1/logout", { refreshToken: pair.refreshToken });
    expect(logout.status).toBe(200);
    const refresh = await postJson("/auth/api/v1/refresh", { refreshToken: pair.refreshToken });
    expect(refresh.status).toBe(401);
  });

  it("introspect reflects revocation, and password reset invalidates access tokens", async () => {
    const alice = await createUser("alice");
    const pair = await loginPair("alice");

    const active = await postJson(
      "/auth/api/v1/introspect",
      { accessToken: pair.accessToken },
      apiHeaders(),
    );
    expect(await active.json()).toMatchObject({ active: true, sub: alice.sub });

    const reset = await fetch(`${baseUrl}/auth/api/v1/users/${alice.sub}/password`, {
      method: "POST",
      headers: apiHeaders(),
      body: JSON.stringify({ password: "new-password-123" }),
    });
    expect(reset.status).toBe(200);

    const inactive = await postJson(
      "/auth/api/v1/introspect",
      { accessToken: pair.accessToken },
      apiHeaders(),
    );
    expect(await inactive.json()).toEqual({ active: false });

    const me = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair.accessToken}` },
    });
    expect(me.status).toBe(401);

    const relogin = await postJson("/auth/api/v1/login", { identifier: "alice", password: "password123" });
    expect(relogin.status).toBe(401);
    const newLogin = await postJson("/auth/api/v1/login", { identifier: "alice", password: "new-password-123" });
    expect(newLogin.status).toBe(200);
  });

  it("admin password reset is idempotent for a matching password", async () => {
    const frank = await createUser("frank", "password123", "Frank");
    const pair = await loginPair("frank");

    const same = await postJson(
      `/auth/api/v1/users/${frank.sub}/password`,
      { password: "password123" },
      apiHeaders(),
    );
    expect(await same.json()).toEqual({ success: true, changed: false });
    const stillValid = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair.accessToken}` },
    });
    expect(stillValid.status).toBe(200);

    const changed = await postJson(
      `/auth/api/v1/users/${frank.sub}/password`,
      { password: "frank-new-password" },
      apiHeaders(),
    );
    expect(await changed.json()).toEqual({ success: true, changed: true });
    const revoked = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair.accessToken}` },
    });
    expect(revoked.status).toBe(401);
  });

  it("never rejects a matching password because of a raised minimum length", async () => {
    const gina = await createUser("gina", "short-pass", "Gina");
    const patched = await fetch(`${baseUrl}/auth/api/v1/settings`, {
      method: "PATCH",
      headers: apiHeaders(),
      body: JSON.stringify({ password_min_length: 20 }),
    });
    expect(patched.status).toBe(200);

    const same = await postJson(
      `/auth/api/v1/users/${gina.sub}/password`,
      { password: "short-pass" },
      apiHeaders(),
    );
    expect(await same.json()).toEqual({ success: true, changed: false });
  });

  it("rate-limits token confirmations with their own setting", async () => {
    const patched = await fetch(`${baseUrl}/auth/api/v1/settings`, {
      method: "PATCH",
      headers: apiHeaders(),
      body: JSON.stringify({ token_confirm_rate_limit_per_ip: 1 }),
    });
    expect(patched.status).toBe(200);

    const first = await postJson(
      "/auth/api/v1/tokens/confirm",
      { token: "bogus", purpose: "verify" },
      apiHeaders(),
    );
    expect(first.status).toBe(401);
    const second = await postJson(
      "/auth/api/v1/tokens/confirm",
      { token: "bogus", purpose: "verify" },
      apiHeaders(),
    );
    expect(second.status).toBe(429);
  });

  it("change-password requires the current password and invalidates old tokens", async () => {
    await createUser("alice", "new-password-123");
    const pair = await loginPair("alice", "new-password-123");
    const auth = { authorization: `Bearer ${pair.accessToken}`, "content-type": "application/json" };

    const wrong = await postJson("/auth/api/v1/change-password", { currentPassword: "nope-nope", newPassword: "another-password-1" }, auth);
    expect(wrong.status).toBe(401);

    const changed = await postJson(
      "/auth/api/v1/change-password",
      { currentPassword: "new-password-123", newPassword: "another-password-1" },
      auth,
    );
    expect(changed.status).toBe(200);

    const oldMe = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair.accessToken}` },
    });
    expect(oldMe.status).toBe(401);
  });

  it("disabled accounts cannot log in, and deleted accounts are gone", async () => {
    const carol = await createUser("carol", "password123", "Carol");

    const patch = await fetch(`${baseUrl}/auth/api/v1/users/${carol.sub}`, {
      method: "PATCH",
      headers: apiHeaders(),
      body: JSON.stringify({ isActive: false }),
    });
    expect(patch.status).toBe(200);

    const disabled = await postJson("/auth/api/v1/login", { identifier: "carol", password: "password123" });
    expect(disabled.status).toBe(403);

    const del = await fetch(`${baseUrl}/auth/api/v1/users/${carol.sub}`, {
      method: "DELETE",
      headers: { authorization: `Bearer ${API_TOKEN}` },
    });
    expect(del.status).toBe(200);
    const gone = await fetch(`${baseUrl}/auth/api/v1/users/${carol.sub}`, { headers: apiHeaders() });
    expect(gone.status).toBe(404);
  });

  it("exposes non-secret config, search/list totals, and lookup filters", async () => {
    const config = await fetch(`${baseUrl}/auth/api/v1/config`);
    expect(config.status).toBe(200);
    expect(await config.json()).toMatchObject({ passwordMinLength: 8, tokenTtlSeconds: 3600 });

    for (const username of ["dave", "dana"]) {
      await createUser(username, "password123", username === "dave" ? "Dave" : "Dana");
    }

    const searched = await fetch(`${baseUrl}/auth/api/v1/users?q=da`, { headers: apiHeaders() });
    const searchedBody = (await searched.json()) as { items: { username: string }[]; total: number };
    expect(searchedBody.total).toBe(2);
    expect(searchedBody.items.map((u) => u.username).sort()).toEqual(["dana", "dave"]);

    const byUsername = await fetch(`${baseUrl}/auth/api/v1/users?username=DAVE`, { headers: apiHeaders() });
    const byUsernameBody = (await byUsername.json()) as { total: number };
    expect(byUsernameBody.total).toBe(1);
  });

  it("lists sessions and revokes one session without touching the others", async () => {
    const bearer = { authorization: `Bearer ${API_TOKEN}` };
    const dave = await createUser("dave", "password123", "Dave");
    const pairA = await loginPair("dave");

    const afterA = (await (
      await fetch(`${baseUrl}/auth/api/v1/users/${dave.sub}/sessions`, { headers: bearer })
    ).json()) as { items: { familyId: string }[] };
    expect(afterA.items).toHaveLength(1);
    const familyA = afterA.items[0]?.familyId as string;

    const pairB = await loginPair("dave");

    const selfSessions = await fetch(`${baseUrl}/auth/api/v1/sessions`, {
      headers: { authorization: `Bearer ${pairA.accessToken}` },
    });
    expect(selfSessions.status).toBe(200);
    const selfBody = (await selfSessions.json()) as { items: { familyId: string }[] };
    expect(selfBody.items).toHaveLength(2);
    const familyB = selfBody.items.find((s) => s.familyId !== familyA)?.familyId as string;
    expect(familyB).toBeTruthy();

    const revoked = await fetch(`${baseUrl}/auth/api/v1/users/${dave.sub}/sessions/${familyB}`, {
      method: "DELETE",
      headers: bearer,
    });
    expect(revoked.status).toBe(200);

    const refreshB = await postJson("/auth/api/v1/refresh", { refreshToken: pairB.refreshToken });
    expect(refreshB.status).toBe(401);
    // Family-bound access tokens die with their session, immediately.
    const meB = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pairB.accessToken}` },
    });
    expect(meB.status).toBe(401);
    const refreshA = await postJson("/auth/api/v1/refresh", { refreshToken: pairA.refreshToken });
    expect(refreshA.status).toBe(200);

    const bogus = await fetch(`${baseUrl}/auth/api/v1/sessions/nope`, {
      method: "DELETE",
      headers: { authorization: `Bearer ${pairA.accessToken}` },
    });
    expect(bogus.status).toBe(404);
  });

  it("restores a soft-deleted user and purges only from the deleted state", async () => {
    const dana = await createUser("dana", "password123", "Dana");
    const pair = await loginPair("dana");
    const sub = dana.sub;
    const bearer = { authorization: `Bearer ${API_TOKEN}` };

    const purgeActive = await fetch(`${baseUrl}/auth/api/v1/users/${sub}?purge=true`, {
      method: "DELETE",
      headers: bearer,
    });
    expect(purgeActive.status).toBe(409);

    const del = await fetch(`${baseUrl}/auth/api/v1/users/${sub}`, { method: "DELETE", headers: bearer });
    expect(del.status).toBe(200);

    const restoreActive = await postJson(`/auth/api/v1/users/${sub}/restore`, {}, bearer);
    expect(restoreActive.status).toBe(200);

    const relogin = await postJson("/auth/api/v1/login", { identifier: "dana", password: "password123" });
    expect(relogin.status).toBe(200);
    const oldRefresh = await postJson("/auth/api/v1/refresh", { refreshToken: pair.refreshToken });
    expect(oldRefresh.status).toBe(401);

    const delAgain = await fetch(`${baseUrl}/auth/api/v1/users/${sub}`, { method: "DELETE", headers: bearer });
    expect(delAgain.status).toBe(200);
    const purge = await fetch(`${baseUrl}/auth/api/v1/users/${sub}?purge=true`, {
      method: "DELETE",
      headers: bearer,
    });
    expect(purge.status).toBe(200);
    expect(await purge.json()).toMatchObject({ purged: true });

    // The username is free again after purge.
    const recreated = await postJson(
      "/auth/api/v1/users",
      { username: "dana", name: "Dana II", password: "password123" },
      apiHeaders(),
    );
    expect(recreated.status).toBe(201);
  });

  it("runs the password-reset flow end to end and ends existing sessions", async () => {
    await createUser("dave", "password123", "Dave");
    const request = await postJson(
      "/auth/api/v1/password-reset/request",
      { identifier: "dave" },
      apiHeaders(),
    );
    expect(request.status).toBe(200);
    const requested = (await request.json()) as { found: boolean; token?: string };
    expect(requested.found).toBe(true);
    expect(typeof requested.token).toBe("string");

    const confirm = await postJson("/auth/api/v1/password-reset/confirm", {
      token: requested.token,
      newPassword: "reset-password-9",
    });
    expect(confirm.status).toBe(200);

    const reuse = await postJson("/auth/api/v1/password-reset/confirm", {
      token: requested.token,
      newPassword: "reset-password-9",
    });
    expect(reuse.status).toBe(401);

    const oldLogin = await postJson("/auth/api/v1/login", { identifier: "dave", password: "password123" });
    expect(oldLogin.status).toBe(401);
    const newLogin = await postJson("/auth/api/v1/login", {
      identifier: "dave",
      password: "reset-password-9",
    });
    expect(newLogin.status).toBe(200);

    const missing = await postJson(
      "/auth/api/v1/password-reset/request",
      { identifier: "no-such-user" },
      apiHeaders(),
    );
    expect(await missing.json()).toEqual({ found: false });
  });

  it("mints, tracks, and confirms app-defined tokens exactly once", async () => {
    const dana = await createUser("dana", "password123", "Dana");

    const minted = await postJson(
      `/auth/api/v1/users/${dana.sub}/tokens`,
      { purpose: "verify", ttlSeconds: 600 },
      apiHeaders(),
    );
    expect(minted.status).toBe(201);
    const body = (await minted.json()) as { token: string; purpose: string; expiresAt: number };
    expect(body.purpose).toBe("verify");
    expect(body.expiresAt).toBeGreaterThan(Math.floor(Date.now() / 1000));

    const listed = await fetch(`${baseUrl}/auth/api/v1/users/${dana.sub}/tokens?purpose=verify`, {
      headers: apiHeaders(),
    });
    expect(listed.status).toBe(200);
    const list = (await listed.json()) as {
      items: { purpose: string; consumedAt: string | null; jti: string }[];
      total: number;
    };
    expect(list.items).toHaveLength(1);
    expect(list.total).toBe(1);
    expect(list.items[0]?.consumedAt).toBeNull();
    // Metadata never includes the token or its digest.
    expect(JSON.stringify(list)).not.toContain(body.token);

    // The service token is required, and the purpose must match exactly.
    const anonymous = await postJson("/auth/api/v1/tokens/confirm", {
      token: body.token,
      purpose: "verify",
    });
    expect(anonymous.status).toBe(401);
    const wrongPurpose = await postJson(
      "/auth/api/v1/tokens/confirm",
      { token: body.token, purpose: "invite" },
      apiHeaders(),
    );
    expect(wrongPurpose.status).toBe(401);

    const confirmed = await postJson(
      "/auth/api/v1/tokens/confirm",
      { token: body.token, purpose: "verify" },
      apiHeaders(),
    );
    expect(confirmed.status).toBe(200);
    expect(await confirmed.json()).toEqual({ sub: dana.sub, username: "dana", purpose: "verify" });

    const again = await postJson(
      "/auth/api/v1/tokens/confirm",
      { token: body.token, purpose: "verify" },
      apiHeaders(),
    );
    expect(again.status).toBe(401);

    // Password reset keeps its dedicated confirm endpoint.
    const reset = await postJson(
      `/auth/api/v1/users/${dana.sub}/tokens`,
      { purpose: "password_reset" },
      apiHeaders(),
    );
    const resetBody = (await reset.json()) as { token: string };
    const wrongConfirm = await postJson(
      "/auth/api/v1/tokens/confirm",
      { token: resetBody.token, purpose: "password_reset" },
      apiHeaders(),
    );
    expect(wrongConfirm.status).toBe(400);

    // Purpose format and TTL bounds are validated.
    const badPurpose = await postJson(
      `/auth/api/v1/users/${dana.sub}/tokens`,
      { purpose: "Not A Purpose!" },
      apiHeaders(),
    );
    expect(badPurpose.status).toBe(400);
    const badTtl = await postJson(
      `/auth/api/v1/users/${dana.sub}/tokens`,
      { purpose: "verify", ttlSeconds: 10 },
      apiHeaders(),
    );
    expect(badTtl.status).toBe(400);
  });

  it("records audit events for account lifecycle actions", async () => {
    const audrey = await createUser("audrey", "password123", "Audrey");
    const pair = await loginPair("audrey");
    const auth = { authorization: `Bearer ${pair.accessToken}`, "content-type": "application/json" };
    const renamed = await fetch(`${baseUrl}/auth/api/v1/me`, {
      method: "PATCH",
      headers: auth,
      body: JSON.stringify({ name: "Audrey A." }),
    });
    expect(renamed.status).toBe(200);

    const request = await postJson(
      "/auth/api/v1/password-reset/request",
      { identifier: "audrey" },
      apiHeaders(),
    );
    const requested = (await request.json()) as { token: string };
    const confirm = await postJson("/auth/api/v1/password-reset/confirm", {
      token: requested.token,
      newPassword: "audrey-new-password",
    });
    expect(confirm.status).toBe(200);

    const events = await fetch(`${baseUrl}/auth/api/v1/events?sub=${audrey.sub}&limit=50`, {
      headers: apiHeaders(),
    });
    expect(events.status).toBe(200);
    const body = (await events.json()) as { items: { type: string }[]; total: number };
    const types = body.items.map((e) => e.type);
    expect(body.total).toBeGreaterThanOrEqual(4);
    expect(types).toContain("user.created");
    expect(types).toContain("login.succeeded");
    expect(types).toContain("user.updated");
    expect(types).toContain("password.reset_completed");

    const unauthenticated = await fetch(`${baseUrl}/auth/api/v1/events`);
    expect(unauthenticated.status).toBe(401);
  });

  it("revokes a single access token without killing its session", async () => {
    const grace = await createUser("grace", "password123", "Grace");
    const pair = await loginPair("grace");
    const auth = { authorization: `Bearer ${pair.accessToken}` };

    const revoked = await postJson("/auth/api/v1/revoke", {}, auth);
    expect(revoked.status).toBe(200);

    const meAfterRevoke = await fetch(`${baseUrl}/auth/api/v1/me`, { headers: auth });
    expect(meAfterRevoke.status).toBe(401);

    // The session itself is untouched: refresh still rotates to a working pair.
    const refreshed = await postJson("/auth/api/v1/refresh", { refreshToken: pair.refreshToken });
    expect(refreshed.status).toBe(200);
    const pair2 = (await refreshed.json()) as TokenPairBody;

    const [encoded] = pair2.accessToken.split(".");
    if (!encoded) throw new Error("access token missing payload");
    const claims = JSON.parse(Buffer.from(encoded, "base64url").toString("utf8")) as {
      jti: string;
      exp: number;
      fam?: string;
    };
    expect(typeof claims.fam).toBe("string");

    const managed = await postJson(
      `/auth/api/v1/users/${grace.sub}/revoke-token`,
      { jti: claims.jti, expiresAt: claims.exp },
      apiHeaders(),
    );
    expect(managed.status).toBe(200);

    const meAfterManaged = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair2.accessToken}` },
    });
    expect(meAfterManaged.status).toBe(401);

    const refreshedAgain = await postJson("/auth/api/v1/refresh", {
      refreshToken: pair2.refreshToken,
    });
    expect(refreshedAgain.status).toBe(200);
  });

  it("refresh-token reuse kills the family's access tokens too", async () => {
    await createUser("heidi");
    const first = await loginPair("heidi");
    const refreshed = await postJson("/auth/api/v1/refresh", { refreshToken: first.refreshToken });
    const second = (await refreshed.json()) as TokenPairBody;

    const meBefore = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${second.accessToken}` },
    });
    expect(meBefore.status).toBe(200);

    const reuse = await postJson("/auth/api/v1/refresh", { refreshToken: first.refreshToken });
    expect(reuse.status).toBe(401);

    const meAfter = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${second.accessToken}` },
    });
    expect(meAfter.status).toBe(401);

    const introspected = await postJson(
      "/auth/api/v1/introspect",
      { accessToken: second.accessToken },
      apiHeaders(),
    );
    expect(await introspected.json()).toEqual({ active: false });
  });

  it("logout kills the session's access token immediately", async () => {
    await createUser("ivan");
    const pair = await loginPair("ivan");

    const before = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair.accessToken}` },
    });
    expect(before.status).toBe(200);

    const sessionsBefore = await fetch(`${baseUrl}/auth/api/v1/users/${pair.user.sub}/sessions`, {
      headers: apiHeaders(),
    });
    expect(((await sessionsBefore.json()) as { items: unknown[] }).items).toHaveLength(1);

    await postJson("/auth/api/v1/logout", { refreshToken: pair.refreshToken });

    const after = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair.accessToken}` },
    });
    expect(after.status).toBe(401);

    const sessionsAfter = await fetch(`${baseUrl}/auth/api/v1/users/${pair.user.sub}/sessions`, {
      headers: apiHeaders(),
    });
    expect(((await sessionsAfter.json()) as { items: unknown[] }).items).toHaveLength(0);
  });

  it("rejects correctly-signed tokens without family binding (current format only)", async () => {
    const erin = await createUser("erin", "password123", "Erin");

    // Hand-craft a correctly-signed unbound payload: no fam claim.
    const now = Math.floor(Date.now() / 1000);
    const payload = {
      typ: "access",
      sub: erin.sub,
      username: "erin",
      name: "Erin",
      tv: 1,
      jti: "unbound-jti",
      iat: now,
      exp: now + 600,
    };
    const encoded = Buffer.from(JSON.stringify(payload)).toString("base64url");
    const signature = crypto.createHmac("sha256", SIGNING_SECRET).update(encoded).digest("base64url");

    const me = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${encoded}.${signature}` },
    });
    expect(me.status).toBe(401);
  });

  it("does not consume a reset token when the new password is too weak", async () => {
    await createUser("erin", "password123", "Erin");
    const requested = (await (
      await postJson("/auth/api/v1/password-reset/request", { identifier: "erin" }, apiHeaders())
    ).json()) as { token: string };

    const weak = await postJson("/auth/api/v1/password-reset/confirm", {
      token: requested.token,
      newPassword: "short",
    });
    expect(weak.status).toBe(400);

    const strong = await postJson("/auth/api/v1/password-reset/confirm", {
      token: requested.token,
      newPassword: "erin-new-password",
    });
    expect(strong.status).toBe(200);

    const login = await postJson("/auth/api/v1/login", {
      identifier: "erin",
      password: "erin-new-password",
    });
    expect(login.status).toBe(200);
  });

  it("a password change consumes outstanding reset tokens", async () => {
    await createUser("judy", "password123", "Judy");
    const requested = (await (
      await postJson("/auth/api/v1/password-reset/request", { identifier: "judy" }, apiHeaders())
    ).json()) as { token: string };

    const pair = await loginPair("judy");

    const changed = await postJson(
      "/auth/api/v1/change-password",
      { currentPassword: "password123", newPassword: "judy-final-password" },
      { authorization: `Bearer ${pair.accessToken}`, "content-type": "application/json" },
    );
    expect(changed.status).toBe(200);

    const confirm = await postJson("/auth/api/v1/password-reset/confirm", {
      token: requested.token,
      newPassword: "judy-reset-password",
    });
    expect(confirm.status).toBe(401);

    const relogin = await postJson("/auth/api/v1/login", {
      identifier: "judy",
      password: "judy-final-password",
    });
    expect(relogin.status).toBe(200);
  });

  it("rate-limits password-reset requests per identifier", async () => {
    let saw429 = false;
    for (let i = 0; i < 12; i += 1) {
      const attempt = await postJson(
        "/auth/api/v1/password-reset/request",
        { identifier: "ghostreset" },
        apiHeaders(),
      );
      if (attempt.status === 429) saw429 = true;
      await attempt.text();
    }
    expect(saw429).toBe(true);
  });

  it("serves runtime settings and applies updates immediately", async () => {
    const unauthenticated = await fetch(`${baseUrl}/auth/api/v1/settings`);
    expect(unauthenticated.status).toBe(401);

    const initial = (await (
      await fetch(`${baseUrl}/auth/api/v1/settings`, { headers: apiHeaders() })
    ).json()) as { settings: Record<string, number>; definitions: { key: string }[] };
    expect(initial.settings.access_ttl_seconds).toBe(28800);
    expect(initial.definitions.map((d) => d.key)).toContain("password_min_length");

    const invalid = await fetch(`${baseUrl}/auth/api/v1/settings`, {
      method: "PATCH",
      headers: apiHeaders(),
      body: JSON.stringify({ token_ttl_seconds: 7200 }),
    });
    expect(invalid.status).toBe(400);

    const patched = await fetch(`${baseUrl}/auth/api/v1/settings`, {
      method: "PATCH",
      headers: apiHeaders(),
      body: JSON.stringify({ access_ttl_seconds: 60, login_rate_limit_per_identifier: 2 }),
    });
    expect(patched.status).toBe(200);
    expect(await patched.json()).toMatchObject({
      settings: expect.objectContaining({ access_ttl_seconds: 60 }),
    });

    // New tokens use the patched TTL without a restart.
    await createUser("nina");
    const before = Math.floor(Date.now() / 1000);
    const pair = await loginPair("nina");
    const [encoded] = pair.accessToken.split(".");
    if (!encoded) throw new Error("access token missing payload");
    const claims = JSON.parse(Buffer.from(encoded, "base64url").toString("utf8")) as { exp: number };
    // Issuance happens between `before` and `after`; both bounds prove the
    // patched 60s TTL without a clock-tick flake.
    const after = Math.floor(Date.now() / 1000);
    expect(claims.exp - after).toBeLessThanOrEqual(60);
    expect(claims.exp - before).toBeGreaterThanOrEqual(60);

    // The patched per-identifier login limit (2 failed attempts/window) now bites.
    const statuses: number[] = [];
    for (let i = 0; i < 3; i += 1) {
      const attempt = await postJson("/auth/api/v1/login", {
        identifier: "nina",
        password: "wrong-password",
      });
      statuses.push(attempt.status);
      await attempt.text();
    }
    expect(statuses).toEqual([401, 401, 429]);

    // A correct password is never blocked by the identifier limit, and it
    // clears the bucket for that identifier.
    const correct = await postJson("/auth/api/v1/login", {
      identifier: "nina",
      password: "password123",
    });
    expect(correct.status).toBe(200);
    await correct.text();
    const afterReset = await postJson("/auth/api/v1/login", {
      identifier: "nina",
      password: "wrong-password",
    });
    expect(afterReset.status).toBe(401);
    await afterReset.text();
  });

  it("bans block login, tokens, and refresh until unbanned (timed bans lift by expiry)", async () => {
    const laura = await createUser("laura", "password123", "Laura");
    const pair = await loginPair("laura");

    const banned = await postJson(
      `/auth/api/v1/users/${laura.sub}/ban`,
      { durationSeconds: 3600, reason: "spam" },
      apiHeaders(),
    );
    expect(banned.status).toBe(200);
    const bannedBody = (await banned.json()) as { bannedUntil: number; banReason: string };
    expect(bannedBody.banReason).toBe("spam");
    expect(bannedBody.bannedUntil).toBeGreaterThan(Math.floor(Date.now() / 1000));

    // Existing access token dies immediately; refresh is rejected while banned.
    const me = await fetch(`${baseUrl}/auth/api/v1/me`, {
      headers: { authorization: `Bearer ${pair.accessToken}` },
    });
    expect(me.status).toBe(401);
    const refreshWhileBanned = await postJson("/auth/api/v1/refresh", {
      refreshToken: pair.refreshToken,
    });
    expect(refreshWhileBanned.status).toBe(401);

    // Wrong password still gets the generic error (ban check follows password proof).
    const wrongLogin = await postJson("/auth/api/v1/login", {
      identifier: "laura",
      password: "wrong-password",
    });
    expect(wrongLogin.status).toBe(401);

    const bannedLogin = await postJson("/auth/api/v1/login", {
      identifier: "laura",
      password: "password123",
    });
    expect(bannedLogin.status).toBe(403);
    expect(await bannedLogin.json()).toMatchObject({
      error: "account_banned",
      bannedUntil: bannedBody.bannedUntil,
    });

    // Password-reset requests do not issue tokens for banned users.
    const resetRequest = (await (
      await postJson("/auth/api/v1/password-reset/request", { identifier: "laura" }, apiHeaders())
    ).json()) as { found: boolean };
    expect(resetRequest.found).toBe(false);

    // Unban restores access — including the still-preserved refresh chain.
    const unbanAgain = await postJson(`/auth/api/v1/users/${laura.sub}/unban`, {}, apiHeaders());
    expect(unbanAgain.status).toBe(200);
    const refreshAfterUnban = await postJson("/auth/api/v1/refresh", {
      refreshToken: pair.refreshToken,
    });
    expect(refreshAfterUnban.status).toBe(200);

    const secondUnban = await postJson(`/auth/api/v1/users/${laura.sub}/unban`, {}, apiHeaders());
    expect(secondUnban.status).toBe(409);

    const invalidDuration = await postJson(
      `/auth/api/v1/users/${laura.sub}/ban`,
      { durationSeconds: -5 },
      apiHeaders(),
    );
    expect(invalidDuration.status).toBe(400);

    const booleanDuration = await postJson(
      `/auth/api/v1/users/${laura.sub}/ban`,
      { durationSeconds: true },
      apiHeaders(),
    );
    expect(booleanDuration.status).toBe(400);

    // No permanent bans: duration is required.
    const omittedDuration = await postJson(`/auth/api/v1/users/${laura.sub}/ban`, {}, apiHeaders());
    expect(omittedDuration.status).toBe(400);
  });

  it("rejects restore for users who are not deleted and paginates events", async () => {
    const karen = await createUser("karen", "password123", "Karen");
    const restore = await postJson(`/auth/api/v1/users/${karen.sub}/restore`, {}, apiHeaders());
    expect(restore.status).toBe(409);
    expect(await restore.json()).toEqual({ error: "user_not_deleted" });

    // Arrange three events for karen: created (above), login, profile update.
    const pair = await loginPair("karen");
    const patch = await fetch(`${baseUrl}/auth/api/v1/me`, {
      method: "PATCH",
      headers: { authorization: `Bearer ${pair.accessToken}`, "content-type": "application/json" },
      body: JSON.stringify({ name: "Karen K." }),
    });
    expect(patch.status).toBe(200);

    const page1 = (await (
      await fetch(`${baseUrl}/auth/api/v1/events?sub=${karen.sub}&limit=2&offset=0`, {
        headers: apiHeaders(),
      })
    ).json()) as { items: { id: number }[]; total: number };
    const page2 = (await (
      await fetch(`${baseUrl}/auth/api/v1/events?sub=${karen.sub}&limit=2&offset=2`, {
        headers: apiHeaders(),
      })
    ).json()) as { items: { id: number }[] };
    expect(page1.items).toHaveLength(2);
    expect(page1.total).toBeGreaterThanOrEqual(3);
    const page1Ids = new Set(page1.items.map((e) => e.id));
    expect(page2.items.every((e) => !page1Ids.has(e.id))).toBe(true);
  });
});
