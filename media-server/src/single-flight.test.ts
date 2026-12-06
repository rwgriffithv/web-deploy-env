import { describe, expect, it } from "vitest";
import { SingleFlight } from "./single-flight.js";

describe("SingleFlight", () => {
  it("runs one task at a time and recovers after completion", async () => {
    const flight = new SingleFlight();
    let release: () => void = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });

    const first = flight.run(async () => {
      await gate;
      return "first";
    });
    await expect(flight.run(async () => "second")).rejects.toMatchObject({ statusCode: 409 });

    release();
    await expect(first).resolves.toBe("first");
    await expect(flight.run(async () => "third")).resolves.toBe("third");
  });

  it("releases the lock after a failure", async () => {
    const flight = new SingleFlight();
    await expect(flight.run(async () => Promise.reject(new Error("boom")))).rejects.toThrow("boom");
    await expect(flight.run(async () => "ok")).resolves.toBe("ok");
  });
});
