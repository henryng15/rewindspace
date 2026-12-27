// The extension side of settings delivery (T1.2.15, T1.7.1, issue #63):
// every Phase 1 `rewindspace.*` value goes to the daemon with settings.set
// when a folder is registered, and a changed value once, when it changes.
// Free of `vscode`; the extension passes callbacks.

import { RpcError } from "./daemon/rpc";
import { Method, type SettingKey, type SettingsSetParams, type SettingsSetResult } from "./protocol";

/** The Phase 1 settings of docs/02-architecture.md section 8 and their defaults. */
export const SETTING_DEFAULTS: Readonly<Record<SettingKey, unknown>> = {
  enabled: true,
  maxFileSizeMiB: 32,
  quotaGiB: null,
  retentionDays: 7,
  exclude: [],
  protectSecrets: null,
  protectGitDir: true,
  "riskyAction.minDeletedFiles": 20,
  "riskyAction.minChangedMiB": 50,
};

export const SETTING_KEYS = Object.keys(SETTING_DEFAULTS) as readonly SettingKey[];

export interface SettingsDeps {
  /** The value of `rewindspace.<key>` for the folder, undefined when VS Code has none. */
  read(folder: string, key: SettingKey): unknown;
  request<R>(method: string, params: unknown): Promise<R>;
  /** A message for the user. */
  warn(message: string): void;
  /** Called after the daemon accepted a value. */
  applied?(folder: string, key: SettingKey, value: unknown): void;
}

interface Tracked {
  workspaceId: string;
  /** The JSON of each value last sent. */
  sent: Map<SettingKey, string>;
}

/**
 * Sends the settings of each registered folder. The sends of one folder
 * run one at a time, in order, so the daemon keeps the newest value.
 */
export class SettingsSync {
  private readonly folders = new Map<string, Tracked>();
  private readonly queues = new Map<string, Promise<void>>();
  /** The JSON of each value the daemon refused, by folder, kept across sendAll. */
  private readonly refused = new Map<string, Map<SettingKey, string>>();

  constructor(private readonly deps: SettingsDeps) {}

  /** Sends every Phase 1 value of a folder just registered. */
  sendAll(folder: string, workspaceId: string): Promise<void> {
    const tracked: Tracked = { workspaceId, sent: new Map() };
    this.folders.set(folder, tracked);
    return this.enqueue(folder, () => this.send(folder, tracked, SETTING_KEYS));
  }

  /** Sends, once, each value that differs from the one last sent. */
  async changed(): Promise<void> {
    await Promise.all(
      [...this.folders].map(([folder, tracked]) =>
        this.enqueue(folder, () =>
          this.send(
            folder,
            tracked,
            SETTING_KEYS.filter((key) => tracked.sent.get(key) !== JSON.stringify(this.value(folder, key))),
          ),
        ),
      ),
    );
  }

  /** Stops sending the values of a folder that left the window. */
  forget(folder: string): void {
    this.folders.delete(folder);
    this.refused.delete(folder);
  }

  private value(folder: string, key: SettingKey): unknown {
    return this.deps.read(folder, key) ?? SETTING_DEFAULTS[key];
  }

  private enqueue(folder: string, run: () => Promise<void>): Promise<void> {
    // A failed send does not stop the next one.
    const next = (this.queues.get(folder) ?? Promise.resolve()).catch(() => undefined).then(run);
    this.queues.set(folder, next);
    return next;
  }

  private async send(folder: string, tracked: Tracked, keys: readonly SettingKey[]): Promise<void> {
    for (const key of keys) {
      // A folder forgotten or registered again meanwhile has its own sends.
      if (this.folders.get(folder) !== tracked) return;
      const json = JSON.stringify(this.value(folder, key));
      // Kept before the answer, also for a refused value: a value is sent
      // once. A reconnect sends every value again (sendAll), except one the
      // daemon refused and that has not changed since.
      tracked.sent.set(key, json);
      let refused = this.refused.get(folder);
      if (refused?.get(key) === json) continue;
      const value: unknown = JSON.parse(json);
      try {
        await this.deps.request<SettingsSetResult>(Method.SettingsSet, {
          workspace_id: tracked.workspaceId,
          key,
          value,
        } satisfies SettingsSetParams);
      } catch (err) {
        // Only the daemon's answer is news; a lost connection sends every
        // value again on the next registration.
        if (err instanceof RpcError) {
          if (refused === undefined) {
            refused = new Map();
            this.refused.set(folder, refused);
          }
          refused.set(key, json);
          this.deps.warn(`Rewindspace could not apply the setting rewindspace.${key}: ${err.message}`);
        }
        continue;
      }
      refused?.delete(key);
      this.deps.applied?.(folder, key, value);
    }
  }
}
