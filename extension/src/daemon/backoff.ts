export class Backoff {
  constructor(
    private readonly initialMs = 250,
    private readonly maxMs = 8000,
  ) {}

  next(): number {
    throw new Error("not implemented");
  }

  reset(): void {
    throw new Error("not implemented");
  }
}
