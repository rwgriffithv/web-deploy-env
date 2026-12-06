import net from "node:net";
import type { FastifyRequest } from "fastify";

function isPrivateAddress(address: string): boolean {
  // Dual-stack sockets report IPv4 peers as ::ffff:a.b.c.d.
  const mapped = address.toLowerCase().match(/^::ffff:(\d+\.\d+\.\d+\.\d+)$/);
  if (mapped?.[1]) {
    return isPrivateAddress(mapped[1]);
  }
  const family = net.isIP(address);
  if (family === 4) {
    const [a, b] = address.split(".").map(Number);
    return (
      a === 10 ||
      a === 127 ||
      (a === 172 && b !== undefined && b >= 16 && b <= 31) ||
      (a === 192 && b === 168) ||
      (a === 169 && b === 254)
    );
  }
  if (family === 6) {
    const lower = address.toLowerCase();
    return lower === "::1" || lower.startsWith("fc") || lower.startsWith("fd") || lower.startsWith("fe80");
  }
  return false;
}

// The real client IP reaches this service only if an intermediary forwards
// it. This service is backend-only (Caddy 404s /auth/*), so the webapp is
// its only caller: it asserts X-Client-IP, derived at its own edge from
// CF-Connecting-IP. X-Forwarded-For is never used (its leftmost entry is
// client-controlled). Trust X-Client-IP only from a private peer and only
// when it parses as an IP literal; else CF-Connecting-IP under the same
// checks; else the socket address, so clients cannot spoof their identity.
// Edge-facing services (the webapp, media) must ignore X-Client-IP entirely;
// see agent-dev-env/rules/client-ip-standards.md §5.
export function clientIp(req: FastifyRequest): string {
  const socket = req.socket.remoteAddress ?? "unknown";
  if (!isPrivateAddress(socket)) return socket;
  for (const name of ["x-client-ip", "cf-connecting-ip"] as const) {
    const header = req.headers[name];
    if (typeof header !== "string") continue;
    const candidate = header.split(",")[0]?.trim() ?? "";
    if (candidate && net.isIP(candidate)) return candidate;
  }
  return req.ip ?? socket;
}

export function trustProxy(address: string): boolean {
  return isPrivateAddress(address);
}

interface Bucket {
  count: number;
  resetAt: number;
}

export interface RateLimitResult {
  allowed: boolean;
  limit: number;
  remaining: number;
  resetAt: number;
}

export class RateLimiter {
  private readonly buckets = new Map<string, Bucket>();
  private lastSweep = Date.now();

  get size(): number {
    return this.buckets.size;
  }

  hit(key: string, limit: number, windowMs: number, maxEntries = 10_000, now = Date.now()): RateLimitResult {
    this.sweep(now);
    const bucket = this.buckets.get(key);
    if (!bucket || bucket.resetAt <= now) {
      if (this.buckets.size >= maxEntries) {
        this.evict(now, maxEntries, key);
      }
      const resetAt = now + windowMs;
      this.buckets.set(key, { count: 1, resetAt });
      return { allowed: true, limit, remaining: limit - 1, resetAt };
    }
    bucket.count += 1;
    return {
      allowed: bucket.count <= limit,
      limit,
      remaining: Math.max(limit - bucket.count, 0),
      resetAt: bucket.resetAt,
    };
  }

  /** Drop a bucket (e.g. after a successful login proved the caller). */
  reset(key: string): void {
    this.buckets.delete(key);
  }

  private evict(now: number, maxEntries: number, keepKey: string): void {
    for (const [key, bucket] of this.buckets) {
      if (bucket.resetAt <= now) this.buckets.delete(key);
    }
    if (this.buckets.size < maxEntries) return;
    for (const key of this.buckets.keys()) {
      if (this.buckets.size < maxEntries) break;
      // Never evict the caller's own bucket: that would silently reset its limit.
      if (key === keepKey) continue;
      this.buckets.delete(key);
    }
  }

  private sweep(now: number): void {
    if (now - this.lastSweep < 60_000) return;
    this.lastSweep = now;
    for (const [key, bucket] of this.buckets) {
      if (bucket.resetAt <= now) this.buckets.delete(key);
    }
  }
}
