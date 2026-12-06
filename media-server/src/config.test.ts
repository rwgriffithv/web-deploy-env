import path from "node:path";
import { describe, expect, it } from "vitest";
import { loadConfig } from "./config.js";

describe("loadConfig", () => {
  it("treats empty values as unset", () => {
    const config = loadConfig({
      MEDIA_DATA_DIR: "",
      MEDIA_DB_PATH: "",
      MEDIA_TUS_DIR: "",
      MEDIA_HOST: "",
      LOG_LEVEL: "  ",
    });

    expect(config.dataDir).toBe(path.resolve("data/media"));
    expect(config.dbPath).toBe(path.resolve("data/media/db/media.db"));
    expect(config.tusDir).toBe(path.resolve("data/media/tmp/tus"));
    expect(config.host).toBe("0.0.0.0");
    expect(config.logLevel).toBe("info");
  });

  it("keeps explicit values", () => {
    const config = loadConfig({
      MEDIA_DATA_DIR: "/data/media",
      MEDIA_DB_PATH: "/data/media.db",
      MEDIA_TUS_DIR: "/data/tus",
      MEDIA_HOST: "127.0.0.1",
      LOG_LEVEL: "debug",
    });

    expect(config.dataDir).toBe("/data/media");
    expect(config.dbPath).toBe("/data/media.db");
    expect(config.tusDir).toBe("/data/tus");
    expect(config.host).toBe("127.0.0.1");
    expect(config.logLevel).toBe("debug");
  });
});
