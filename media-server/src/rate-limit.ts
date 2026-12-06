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

// Behind the tunnel, Cloudflare sets CF-Connecting-IP and Caddy passes it
// through. Only trust it when the peer is our own proxy network; otherwise use
// the socket address so clients cannot spoof their identity.
export function clientIp(req: FastifyRequest): string {
  const socket = req.socket.remoteAddress ?? "unknown";
  if (!isPrivateAddress(socket)) return socket;
  const header = req.headers["cf-connecting-ip"];
  if (typeof header === "string" && header.trim() !== "") return header.trim();
  return req.ip ?? socket;
}

export function trustProxy(address: string): boolean {
  return isPrivateAddress(address);
}

export type LimitClass = "public" | "private" | "upload" | "api" | "gc" | "settings_write";

export function limitClass(url: string, method = "GET"): LimitClass | null {
  if (url.startsWith("/healthz")) return null;
  if (url.startsWith("/media/public")) return "public";
  if (url.startsWith("/media/private")) return "private";
  if (url.startsWith("/media/uploads")) return "upload";
  if (url.startsWith("/media/api/v1/maintenance/gc")) return "gc";
  if (url.startsWith("/media/api/v1/settings") && method !== "GET" && method !== "HEAD") {
    return "settings_write";
  }
  return "api";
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

  private evict(now: number, maxEntries: number, keepKey: string): void {
    for (const [key, bucket] of this.buckets) {
      if (bucket.resetAt <= now) this.buckets.delete(key);
    }
    while (this.buckets.size >= maxEntries) {
      // Never evict the caller's own bucket: that would silently reset its limit.
      let evicted = false;
      for (const key of this.buckets.keys()) {
        if (key === keepKey) continue;
        this.buckets.delete(key);
        evicted = true;
        break;
      }
      if (!evicted) return;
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
