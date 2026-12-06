import type { FastifyReply, FastifyRequest } from "fastify";
import send from "send";
import type { FileStorage } from "./storage.js";

export interface ServeOptions {
  private: boolean;
  downloadName?: string;
  sandbox?: boolean;
}

function attachmentHeader(name: string): string {
  const fallback = name.replace(/[^\x20-\x7e]/g, "_").replace(/["\\]/g, "_");
  return `attachment; filename="${fallback}"; filename*=UTF-8''${encodeURIComponent(name)}`;
}

export function serveStoredFile(
  req: FastifyRequest,
  reply: FastifyReply,
  storage: FileStorage,
  relativePath: string,
  options: ServeOptions,
): void {
  reply.hijack();
  const res = reply.raw;

  res.setHeader("X-Content-Type-Options", "nosniff");
  res.setHeader("Cross-Origin-Resource-Policy", "same-site");
  res.setHeader(
    "Cache-Control",
    options.private ? "private, no-store" : "public, max-age=31536000, immutable",
  );
  if (options.private) {
    res.setHeader("Referrer-Policy", "no-referrer");
  }
  if (options.downloadName) {
    res.setHeader("Content-Disposition", attachmentHeader(options.downloadName));
  }
  if (options.sandbox) {
    res.setHeader("Content-Security-Policy", "sandbox; default-src 'none'");
  }

  const stream = send(req.raw, relativePath, {
    root: storage.baseDir,
    dotfiles: "deny",
    etag: true,
    lastModified: true,
    cacheControl: false,
  });

  stream.on("error", (error: NodeJS.ErrnoException & { status?: number }) => {
    req.log.warn({ err: error, path: relativePath }, "media stream error");
    if (!res.headersSent) {
      res.statusCode = error.status ?? 500;
      res.end();
    } else {
      res.destroy(error);
    }
  });

  stream.pipe(res);
}
