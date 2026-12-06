import { describe, expect, it } from "vitest";
import { loadConfig } from "./config.js";

describe("loadConfig", () => {
  it("defaults to port 8082 and null secrets", () => {
    const config = loadConfig({});
    expect(config.port).toBe(8082);
    expect(config.apiToken).toBeNull();
    expect(config.signingSecret).toBeNull();
  });

  it("captures settings seeds from the same env map", () => {
    const config = loadConfig({ AUTH_ACCESS_TTL_SECONDS: "120", AUTH_LOGIN_RATE_LIMIT_PER_IP: "99" });
    expect(config.settingsSeeds.access_ttl_seconds).toBe("120");
    expect(config.settingsSeeds.login_rate_limit_per_ip).toBe("99");
    expect(config.settingsSeeds.refresh_ttl_seconds).toBeUndefined();
  });

  it("treats empty values as unset", () => {
    const config = loadConfig({ AUTH_API_TOKEN: "", AUTH_PORT: "" });
    expect(config.apiToken).toBeNull();
    expect(config.port).toBe(8082);
  });

  it("rejects non-positive ports", () => {
    expect(() => loadConfig({ AUTH_PORT: "0" })).toThrow("AUTH_PORT must be a positive integer");
    expect(() => loadConfig({ AUTH_PORT: "abc" })).toThrow("AUTH_PORT must be a positive integer");
  });
});
