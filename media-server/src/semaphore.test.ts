import { describe, expect, it } from "vitest";
import { Semaphore } from "./semaphore.js";

describe("Semaphore", () => {
  it("bounds concurrency and drains the queue", async () => {
    const semaphore = new Semaphore();
    const release1 = await semaphore.acquire(1, 1);
    let secondAcquired = false;
    const second = semaphore.acquire(1, 1).then((release) => {
      secondAcquired = true;
      return release;
    });
    await Promise.resolve();
    expect(secondAcquired).toBe(false);
    release1();
    const release2 = await second;
    expect(secondAcquired).toBe(true);
    release2();
  });

  it("rejects when the queue is full", async () => {
    const semaphore = new Semaphore();
    const release = await semaphore.acquire(1, 0);
    await expect(semaphore.acquire(1, 0)).rejects.toMatchObject({ statusCode: 503 });
    release();
  });
});
