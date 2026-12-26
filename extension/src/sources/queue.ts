// A bounded queue of the events the sources saw, sent to the daemon with
// events.ingest one workspace folder at a time (docs/phases/
// phase-1-workspace-protection.md section 5.6, "Event sources"). Free of
// `vscode`.

import { RpcError } from "../daemon/rpc";
import type { EditorSaveEvent, EventsIngestParams, GitStateEvent, TerminalCommandEvent } from "../protocol";

/** One event of a source. */
export type SourceEvent =
  | { kind: "save"; event: EditorSaveEvent }
  | { kind: "command"; event: TerminalCommandEvent }
  | { kind: "git"; event: GitStateEvent };

/** What a source returns; ExtensionContext.subscriptions takes it. */
export interface Stoppable {
  dispose(): void;
}

/** Where the sources put their events. */
export interface EventSink {
  push(root: string, ev: SourceEvent): void;
}

export interface QueueDeps {
  /** Sends one events.ingest call; rejects with an RpcError when the daemon refused it. */
  send(params: EventsIngestParams): Promise<unknown>;
}

export interface QueueOptions {
  /** Events kept while the daemon is away; past it the oldest is dropped and counted. */
  capacity: number;
  /** Delay between the first queued event and its call. */
  flushMs: number;
  /** Delay before a call that could not reach the daemon is tried again. */
  retryMs: number;
  /** Most events in one call. */
  batchMax: number;
  /** Most bytes of JSON events in one call, well under the daemon's 1 MiB line. */
  batchBytes: number;
}

export const QUEUE_DEFAULTS: QueueOptions = {
  capacity: 1000,
  flushMs: 250,
  retryMs: 2000,
  batchMax: 100,
  batchBytes: 256 * 1024,
};

interface Item {
  root: string;
  ev: SourceEvent;
  /** The size of the event as JSON in UTF-8 bytes, for the byte budget of a call. */
  bytes: number;
}

/**
 * Events wait here until a call takes them. While the daemon cannot be
 * reached (not connected, timed out, connection lost) the queue keeps at
 * most `capacity` events: a new one drops the oldest, which is counted, and
 * the next accepted call of that folder reports the count. A call the
 * daemon answers with an error (for example a folder that is not protected,
 * or a store that failed) is not retried: its events are counted as
 * rejected. One call runs at a time.
 */
export class EventQueue implements EventSink {
  /** Events dropped because the queue was full, since it was made. */
  dropped = 0;
  /** Events the daemon refused, for example those of a folder that is not protected. */
  rejected = 0;

  private items: Item[] = [];
  private inFlight = 0;
  private readonly droppedBy = new Map<string, number>();
  private timer: ReturnType<typeof setTimeout> | undefined;
  private running: Promise<void> | undefined;
  private disposed = false;

  constructor(
    private readonly deps: QueueDeps,
    private readonly opts: QueueOptions = QUEUE_DEFAULTS,
  ) {}

  push(root: string, ev: SourceEvent): void {
    if (this.disposed) return;
    this.items.push({ root, ev, bytes: Buffer.byteLength(JSON.stringify(ev.event)) + 1 });
    this.trim();
    this.schedule(this.opts.flushMs);
  }

  /** Sends what is queued; resolves when the queue is empty or the daemon cannot be reached. */
  flush(): Promise<void> {
    this.running ??= this.run().finally(() => {
      this.running = undefined;
    });
    return this.running;
  }

  /** Events waiting, in flight included. */
  get size(): number {
    return this.items.length + this.inFlight;
  }

  /** Stops sending; what is still queued is lost. */
  dispose(): void {
    this.disposed = true;
    clearTimeout(this.timer);
    this.timer = undefined;
    this.items = [];
  }

  // A method, not the field, so TypeScript does not narrow `disposed` across
  // awaits; dispose() can run during any of them.
  private stopped(): boolean {
    return this.disposed;
  }

  private schedule(ms: number): void {
    if (this.disposed || this.timer !== undefined) return;
    this.timer = setTimeout(() => {
      this.timer = undefined;
      void this.flush();
    }, ms);
  }

  /** Drops the oldest events past the capacity. */
  private trim(): void {
    while (this.items.length > this.opts.capacity) {
      const old = this.items.shift();
      if (old === undefined) break;
      this.dropped++;
      this.droppedBy.set(old.root, (this.droppedBy.get(old.root) ?? 0) + 1);
    }
  }

  private async run(): Promise<void> {
    while (!this.stopped() && this.items.length > 0) {
      const batch = this.take();
      const root = batch[0]?.root ?? "";
      const dropped = this.droppedBy.get(root) ?? 0;
      const params: EventsIngestParams = { root };
      for (const { ev } of batch) {
        if (ev.kind === "save") (params.saves ??= []).push(ev.event);
        else if (ev.kind === "command") (params.commands ??= []).push(ev.event);
        else (params.git ??= []).push(ev.event);
      }
      if (dropped > 0) params.dropped = dropped;
      this.inFlight = batch.length;
      let refused = false;
      try {
        await this.deps.send(params);
      } catch (err) {
        if (!(err instanceof RpcError)) {
          // The daemon did not answer: try again later, oldest first.
          this.inFlight = 0;
          if (this.stopped()) return;
          this.items.unshift(...batch);
          this.trim();
          this.schedule(this.opts.retryMs);
          return;
        }
        refused = true;
      }
      this.inFlight = 0;
      if (refused) this.rejected += batch.length;
      // The count went with the call, accepted or refused; drops made
      // meanwhile wait for the next one.
      const left = (this.droppedBy.get(root) ?? 0) - dropped;
      if (left > 0) this.droppedBy.set(root, left);
      else this.droppedBy.delete(root);
    }
  }

  /** Takes the oldest events of the folder of the oldest event, within the limits of one call. */
  private take(): Item[] {
    const root = this.items[0]?.root;
    const batch: Item[] = [];
    let bytes = 0;
    this.items = this.items.filter((it) => {
      if (it.root !== root || batch.length >= this.opts.batchMax) return true;
      if (batch.length > 0 && bytes + it.bytes > this.opts.batchBytes) return true;
      batch.push(it);
      bytes += it.bytes;
      return false;
    });
    return batch;
  }
}
