import { HttpError } from "./errors.js";

// Bounds memory used by image decoding: at most `concurrency` transforms run
// at once and at most `maxQueue` wait; the rest fail fast with 503.
export class Semaphore {
  private active = 0;
  private readonly queue: Array<() => void> = [];

  async acquire(concurrency: number, maxQueue: number): Promise<() => void> {
    if (this.active < concurrency) {
      this.active += 1;
      return () => this.release();
    }
    if (this.queue.length >= maxQueue) {
      throw new HttpError(503, "transform_queue_full");
    }
    return new Promise((resolve) => {
      this.queue.push(() => {
        this.active += 1;
        resolve(() => this.release());
      });
    });
  }

  private release(): void {
    this.active -= 1;
    const next = this.queue.shift();
    if (next) next();
  }
}
