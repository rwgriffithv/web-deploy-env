import type { FastifyRequest } from "fastify";
import { describe, expect, it } from "vitest";
import { clientIp } from "./rate-limit.js";

function fakeRequest(
  remoteAddress: string,
  headers: Record<string, string> = {},
  ip = "172.18.0.4",
): FastifyRequest {
  return {
    socket: { remoteAddress },
    headers,
    ip,
  } as unknown as FastifyRequest;
}

describe("clientIp", () => {
  it("honors X-Client-IP from a private peer (app-tier assertion), never X-Forwarded-For", () => {
    expect(clientIp(fakeRequest("172.18.0.4", { "x-client-ip": "203.0.113.7" }))).toBe("203.0.113.7");
    expect(
      clientIp(fakeRequest("172.18.0.4", { "x-forwarded-for": "198.51.100.9, 172.18.0.4" })),
    ).toBe("172.18.0.4");
  });

  it("honors CF-Connecting-IP from a private peer", () => {
    expect(clientIp(fakeRequest("172.18.0.4", { "cf-connecting-ip": "198.51.100.9" }))).toBe(
      "198.51.100.9",
    );
  });

  it("ignores forwarded headers from a public peer", () => {
    expect(
      clientIp(fakeRequest("203.0.113.1", { "cf-connecting-ip": "198.51.100.9" }, "203.0.113.1")),
    ).toBe("203.0.113.1");
  });

  it("falls back to req.ip for a private peer without valid forwarded headers", () => {
    expect(clientIp(fakeRequest("172.18.0.4", { "cf-connecting-ip": "not-an-ip" }))).toBe("172.18.0.4");
    expect(clientIp(fakeRequest("::1", {}))).toBe("172.18.0.4");
  });
});
