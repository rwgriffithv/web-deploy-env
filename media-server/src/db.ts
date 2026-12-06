import fs from "node:fs";
import path from "node:path";
import Database from "better-sqlite3";

export type MediaKind = "image" | "video" | "audio" | "document";
export type Visibility = "public" | "private";

export interface MediaRow {
  id: string;
  originalName: string;
  mime: string;
  ext: string;
  size: number;
  width: number | null;
  height: number | null;
  kind: MediaKind;
  visibility: Visibility;
  createdAt: string;
  deletedAt: string | null;
}

interface MediaDbRow {
  id: string;
  original_name: string;
  mime: string;
  ext: string;
  size: number;
  width: number | null;
  height: number | null;
  kind: MediaKind;
  visibility: Visibility;
  created_at: string;
  deleted_at: string | null;
}

function toMediaRow(row: MediaDbRow): MediaRow {
  return {
    id: row.id,
    originalName: row.original_name,
    mime: row.mime,
    ext: row.ext,
    size: row.size,
    width: row.width,
    height: row.height,
    kind: row.kind,
    visibility: row.visibility,
    createdAt: row.created_at,
    deletedAt: row.deleted_at,
  };
}

export interface VariantRow {
  media_id: string;
  variant: string;
  format: string;
  width: number;
  height: number;
  size: number;
  created_at: string;
}

export interface NewMedia {
  id: string;
  originalName: string;
  mime: string;
  ext: string;
  size: number;
  width: number | null;
  height: number | null;
  kind: MediaKind;
  visibility: Visibility;
}

export interface ListOptions {
  limit: number;
  offset: number;
  kind?: MediaKind;
  visibility?: Visibility;
}

const SCHEMA = `
CREATE TABLE IF NOT EXISTS media (
  id TEXT PRIMARY KEY,
  original_name TEXT NOT NULL,
  mime TEXT NOT NULL,
  ext TEXT NOT NULL,
  size INTEGER NOT NULL,
  width INTEGER,
  height INTEGER,
  kind TEXT NOT NULL CHECK (kind IN ('image','video','audio','document')),
  visibility TEXT NOT NULL DEFAULT 'public' CHECK (visibility IN ('public','private')),
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  deleted_at TEXT
) STRICT;
CREATE TABLE IF NOT EXISTS variants (
  media_id TEXT NOT NULL REFERENCES media(id) ON DELETE CASCADE,
  variant TEXT NOT NULL,
  format TEXT NOT NULL,
  width INTEGER NOT NULL,
  height INTEGER NOT NULL,
  size INTEGER NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (media_id, variant, format)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_media_created ON media(created_at DESC, id DESC);
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS upload_grants (
  jti TEXT PRIMARY KEY,
  upload_id TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
`;

export class MediaDb {
  private readonly db: Database.Database;

  constructor(dbPath: string) {
    fs.mkdirSync(path.dirname(dbPath), { recursive: true });
    this.db = new Database(dbPath);
    this.db.pragma("journal_mode = WAL");
    this.db.pragma("synchronous = NORMAL");
    this.db.pragma("foreign_keys = ON");
    this.db.pragma("busy_timeout = 5000");
    this.db.exec(SCHEMA);
  }

  insertMedia(media: NewMedia): MediaRow {
    this.db
      .prepare(
        `INSERT INTO media (id, original_name, mime, ext, size, width, height, kind, visibility)
         VALUES (@id, @originalName, @mime, @ext, @size, @width, @height, @kind, @visibility)
         ON CONFLICT(id) DO NOTHING`,
      )
      .run(media);
    const row = this.getMedia(media.id);
    if (!row) {
      throw new Error(`Failed to read media row ${media.id}`);
    }
    return row;
  }

  getMedia(id: string): MediaRow | undefined {
    const row = this.db.prepare("SELECT * FROM media WHERE id = ?").get(id) as MediaDbRow | undefined;
    return row ? toMediaRow(row) : undefined;
  }

  getActiveMedia(id: string): MediaRow | undefined {
    const row = this.db
      .prepare("SELECT * FROM media WHERE id = ? AND deleted_at IS NULL")
      .get(id) as MediaDbRow | undefined;
    return row ? toMediaRow(row) : undefined;
  }

  listMedia(options: ListOptions): MediaRow[] {
    const clauses = ["deleted_at IS NULL"];
    const params: Record<string, unknown> = {
      limit: options.limit,
      offset: options.offset,
    };
    if (options.kind) {
      clauses.push("kind = @kind");
      params.kind = options.kind;
    }
    if (options.visibility) {
      clauses.push("visibility = @visibility");
      params.visibility = options.visibility;
    }
    const rows = this.db
      .prepare(
        `SELECT * FROM media WHERE ${clauses.join(" AND ")}
         ORDER BY created_at DESC, id DESC LIMIT @limit OFFSET @offset`,
      )
      .all(params) as MediaDbRow[];
    return rows.map(toMediaRow);
  }

  // Restores a soft-deleted row. Visibility is monotonic upward: public stays
  // public, and a public request promotes a private row (public media is also
  // reachable through the signed private namespace, never the reverse).
  reviveMedia(id: string, visibility: Visibility): MediaRow | undefined {
    this.db
      .prepare(
        `UPDATE media SET deleted_at = NULL,
           visibility = CASE WHEN visibility = 'public' OR @visibility = 'public'
             THEN 'public' ELSE 'private' END
         WHERE id = @id`,
      )
      .run({ id, visibility });
    return this.getMedia(id);
  }

  softDelete(id: string): boolean {
    const result = this.db
      .prepare("UPDATE media SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ? AND deleted_at IS NULL")
      .run(id);
    return result.changes > 0;
  }

  deleteMedia(id: string): void {
    this.db.prepare("DELETE FROM media WHERE id = ?").run(id);
  }

  getVariant(mediaId: string, variant: string, format: string): VariantRow | undefined {
    return this.db
      .prepare("SELECT * FROM variants WHERE media_id = ? AND variant = ? AND format = ?")
      .get(mediaId, variant, format) as VariantRow | undefined;
  }

  upsertVariant(row: Omit<VariantRow, "created_at">): void {
    this.db
      .prepare(
        `INSERT INTO variants (media_id, variant, format, width, height, size)
         VALUES (@media_id, @variant, @format, @width, @height, @size)
         ON CONFLICT(media_id, variant, format) DO UPDATE SET
           width = excluded.width, height = excluded.height, size = excluded.size`,
      )
      .run(row);
  }

  deleteVariants(mediaId: string): VariantRow[] {
    const rows = this.db.prepare("SELECT * FROM variants WHERE media_id = ?").all(mediaId) as VariantRow[];
    this.db.prepare("DELETE FROM variants WHERE media_id = ?").run(mediaId);
    return rows;
  }

  close(): void {
    this.db.close();
  }

  getSetting(key: string): string | undefined {
    const row = this.db.prepare("SELECT value FROM settings WHERE key = ?").get(key) as
      | { value: string }
      | undefined;
    return row?.value;
  }

  setSetting(key: string, value: string): void {
    this.db
      .prepare(
        `INSERT INTO settings (key, value) VALUES (?, ?)
         ON CONFLICT(key) DO UPDATE SET value = excluded.value,
           updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
      )
      .run(key, value);
  }

  usageBytes(): number {
    const media = this.db.prepare("SELECT COALESCE(SUM(size), 0) AS total FROM media").get() as {
      total: number;
    };
    const variants = this.db.prepare("SELECT COALESCE(SUM(size), 0) AS total FROM variants").get() as {
      total: number;
    };
    return media.total + variants.total;
  }

  countMedia(): { media: number; variants: number } {
    const media = this.db.prepare("SELECT COUNT(*) AS count FROM media").get() as { count: number };
    const variants = this.db.prepare("SELECT COUNT(*) AS count FROM variants").get() as {
      count: number;
    };
    return { media: media.count, variants: variants.count };
  }

  claimUploadGrant(jti: string, uploadId: string): boolean {
    const result = this.db
      .prepare("INSERT INTO upload_grants (jti, upload_id) VALUES (?, ?) ON CONFLICT(jti) DO NOTHING")
      .run(jti, uploadId);
    return result.changes > 0;
  }

  getUploadGrant(jti: string): { upload_id: string } | undefined {
    return this.db.prepare("SELECT upload_id FROM upload_grants WHERE jti = ?").get(jti) as
      | { upload_id: string }
      | undefined;
  }

  listDeletedMediaOlderThan(days: number): MediaRow[] {
    const rows = this.db
      .prepare(
        `SELECT * FROM media WHERE deleted_at IS NOT NULL
         AND deleted_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)`,
      )
      .all(`-${days} days`) as MediaDbRow[];
    return rows.map(toMediaRow);
  }

  ping(): boolean {
    try {
      this.db.prepare("SELECT 1").get();
      return true;
    } catch {
      return false;
    }
  }

  cleanupUploadGrants(days: number): number {
    const result = this.db
      .prepare("DELETE FROM upload_grants WHERE created_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)")
      .run(`-${days} days`);
    return result.changes;
  }
}
