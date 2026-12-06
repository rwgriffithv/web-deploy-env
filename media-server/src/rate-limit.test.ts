import type { FastifyRequest } from "fastify";
import { describe, expect, it } from "vitest";
import { clientIp, limitClass, RateLimiter, trustProxy } from "./rate-limit.js";

const NOW = 1_000_000;
const MAX_ENTRIES = 10_000;

describe("RateLimiter", () => {
  it("allows requests up to the limit and blocks beyond it", () => {
    const limiter = new RateLimiter();
    for (let i = 0; i < 3; i += 1) {
      expect(limiter.hit("ip", 3, 60_000, MAX_ENTRIES, NOW).allowed).toBe(true);
    }
    const blocked = limiter.hit("ip", 3, 60_000, MAX_ENTRIES, NOW);
    expect(blocked.allowed).toBe(false);
    expect(blocked.remaining).toBe(0);
  });

  it("resets after the window and isolates keys", () => {
    const limiter = new RateLimiter();
    limiter.hit("a", 1, 1_000, MAX_ENTRIES, NOW);
    expect(limiter.hit("a", 1, 1_000, MAX_ENTRIES, NOW).allowed).toBe(false);
    expect(limiter.hit("b", 1, 1_000, MAX_ENTRIES, NOW).allowed).toBe(true);
    expect(limiter.hit("a", 1, 1_000, MAX_ENTRIES, NOW + 1_001).allowed).toBe(true);
  });

  it("caps the number of tracked keys", () => {
    const limiter = new RateLimiter();
    for (let i = 0; i < 10; i += 1) {
      limiter.hit(`k${i}`, 1, 60_000, 3, NOW);
    }
    expect(limiter.size).toBeLessThanOrEqual(3);
  });

  it("never evicts the requesting key at capacity", () => {
    const limiter = new RateLimiter();
    for (let i = 0; i < 3; i += 1) {
      limiter.hit(`k${i}`, 2, 60_000, 3, NOW);
    }
    expect(limiter.hit("k0", 2, 60_000, 3, NOW).allowed).toBe(true);
    expect(limiter.hit("k0", 2, 60_000, 3, NOW).allowed).toBe(false);
  });
});

describe("limitClass", () => {
  it("classifies routes by surface and cost", () => {
    expect(limitClass("/healthz")).toBeNull();
    expect(limitClass("/media/public/abc/original.png")).toBe("public");
    expect(limitClass("/media/private/abc/original.png")).toBe("private");
    expect(limitClass("/media/uploads/abc")).toBe("upload");
    expect(limitClass("/media/api/v1/media")).toBe("api");
    expect(limitClass("/media/api/v1/maintenance/gc", "POST")).toBe("gc");
    expect(limitClass("/media/api/v1/settings", "GET")).toBe("api");
    expect(limitClass("/media/api/v1/settings", "PATCH")).toBe("settings_write");
  });
});

describe("clientIp", () => {
  function fakeRequest(
    remoteAddress: string,
    headers: Record<string, string> = {},
    ip = "172.18.0.4",
  ): FastifyRequest {
    return { socket: { remoteAddress }, headers, ip } as unknown as FastifyRequest;
  }

  it("never trusts X-Client-IP from any peer and honors CF-Connecting-IP", () => {
    expect(clientIp(fakeRequest("172.18.0.4", { "x-client-ip": "203.0.113.7" }))).toBe("172.18.0.4");
    expect(
      clientIp(
        fakeRequest("172.18.0.4", { "x-client-ip": "203.0.113.7", "cf-connecting-ip": "198.51.100.9" }),
      ),
    ).toBe("198.51.100.9");
  });

  it("ignores forwarded headers from a public peer and invalid values", () => {
    expect(
      clientIp(fakeRequest("203.0.113.1", { "cf-connecting-ip": "198.51.100.9" }, "203.0.113.1")),
    ).toBe("203.0.113.1");
    expect(clientIp(fakeRequest("172.18.0.4", { "cf-connecting-ip": "not-an-ip" }))).toBe("172.18.0.4");
  });
});

describe("trustProxy", () => {
  it("treats IPv4-mapped IPv6 proxy peers as private", () => {
    expect(trustProxy("::ffff:172.17.0.1")).toBe(true);
    expect(trustProxy("::ffff:127.0.0.1")).toBe(true);
    expect(trustProxy("172.17.0.1")).toBe(true);
    expect(trustProxy("203.0.113.7")).toBe(false);
  });
});
