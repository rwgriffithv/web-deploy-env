import { HttpError } from "./errors.js";

// Allows at most one task at a time; concurrent callers fail fast with 409.
export class SingleFlight {
  private running = false;

  async run<T>(task: () => Promise<T>): Promise<T> {
    if (this.running) {
      throw new HttpError(409, "already_running");
    }
    this.running = true;
    try {
      return await task();
    } finally {
      this.running = false;
    }
  }
}
