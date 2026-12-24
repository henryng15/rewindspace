/** Reconnect delays: 250 ms doubling up to 8 s (P0-FR-06). */
export class Backoff {
  private delay: number;

  constructor(
    private readonly initialMs = 250,
    private readonly maxMs = 8000,
  ) {
    this.delay = initialMs;
  }

  /** The delay to wait now; the one after it doubles. */
  next(): number {
    const d = this.delay;
    this.delay = Math.min(d * 2, this.maxMs);
    return d;
  }

  reset(): void {
    this.delay = this.initialMs;
  }
}
