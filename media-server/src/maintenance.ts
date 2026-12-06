import type { MediaDb } from "./db.js";
import { SingleFlight } from "./single-flight.js";
import type { SettingsStore } from "./settings.js";
import type { FileStorage } from "./storage.js";

export const gcFlight = new SingleFlight();

export interface GcResult {
  purgedMedia: number;
  removedFiles: number;
  removedGrants: number;
  removedUploads: number;
  removedTmp: number;
}

export interface MaintenanceDeps {
  db: MediaDb;
  storage: FileStorage;
  settings: SettingsStore;
  cleanUpExpiredUploads?: () => Promise<number>;
}

export async function runGc(deps: MaintenanceDeps): Promise<GcResult> {
  const deleted = deps.db.listDeletedMediaOlderThan(deps.settings.get("deleted_retention_days"));
  let removedFiles = 0;
  for (const media of deleted) {
    for (const variant of deps.db.deleteVariants(media.id)) {
      await deps.storage.remove(deps.storage.variantPath(media.id, variant.variant, variant.format));
      removedFiles += 1;
    }
    await deps.storage.remove(deps.storage.originalPath(media.id, media.ext));
    deps.db.deleteMedia(media.id);
    removedFiles += 1;
  }
  return {
    purgedMedia: deleted.length,
    removedFiles,
    removedGrants: deps.db.cleanupUploadGrants(7),
    removedUploads: deps.cleanUpExpiredUploads ? await deps.cleanUpExpiredUploads() : 0,
    removedTmp: await deps.storage.removeStaleTempFiles(24 * 60 * 60 * 1000),
  };
}

interface Logger {
  info: (payload: GcResult, message: string) => void;
  warn: (payload: object, message: string) => void;
}

const STARTUP_DELAY_MS = 60_000;

// Runs GC in the background: once shortly after boot, then every
// `gc_interval_hours` (0 disables). Timers are unref'd and re-read the setting.
export function startMaintenance(deps: MaintenanceDeps, logger: Logger): () => void {
  let timer: NodeJS.Timeout | null = null;
  let stopped = false;

  const schedule = (delayMs: number): void => {
    const hours = deps.settings.get("gc_interval_hours");
    if (stopped || hours <= 0) return;
    timer = setTimeout(() => {
      gcFlight
        .run(() => runGc(deps))
        .then((result) => logger.info(result, "maintenance gc complete"))
        .catch((error: Error) => logger.warn({ err: error }, "maintenance gc skipped"))
        .finally(() => schedule(hours * 60 * 60 * 1000));
    }, delayMs);
    timer.unref();
  };

  schedule(STARTUP_DELAY_MS);

  return () => {
    stopped = true;
    if (timer) clearTimeout(timer);
  };
}
