import { describe, expect, it, vi } from "vitest";

import { ErrorCode, Method, type SettingKey, type SettingsSetParams } from "./protocol";
import { RpcError } from "./daemon/rpc";
import { SETTING_DEFAULTS, SETTING_KEYS, SettingsSync, type SettingsDeps } from "./settings";

const app = "/home/dev/app";
const api = "/home/dev/api";

/** VS Code settings per folder; a key not in the map reads as undefined. */
function setup(reject?: (p: SettingsSetParams) => RpcError | undefined) {
  const values = new Map<string, Map<SettingKey, unknown>>([
    [app, new Map()],
    [api, new Map()],
  ]);
  const sent: SettingsSetParams[] = [];
  const request = vi.fn((method: string, params: unknown) => {
    expect(method).toBe(Method.SettingsSet);
    const p = params as SettingsSetParams;
    sent.push(p);
    const err = reject?.(p);
    return err === undefined ? Promise.resolve({}) : Promise.reject(err);
  });
  const deps = {
    read: (folder: string, key: SettingKey) => values.get(folder)?.get(key),
    request: request as unknown as SettingsDeps["request"],
    warn: vi.fn(),
    applied: vi.fn(),
  };
  return { values, sent, deps, sync: new SettingsSync(deps) };
}

describe("SETTING_KEYS", () => {
  it("lists the Phase 1 settings of architecture section 8", () => {
    expect([...SETTING_KEYS].sort()).toEqual(
      [
        "enabled",
        "exclude",
        "maxFileSizeMiB",
        "protectGitDir",
        "protectSecrets",
        "quotaGiB",
        "retentionDays",
        "riskyAction.minChangedMiB",
        "riskyAction.minDeletedFiles",
      ].sort(),
    );
  });
});

describe("SettingsSync", () => {
  it("sends every Phase 1 setting when a folder is registered", async () => {
    const { values, sent, sync } = setup();
    values.get(app)?.set("exclude", ["dist/", "*.log"]);
    values.get(app)?.set("riskyAction.minDeletedFiles", 5);
    values.get(app)?.set("protectSecrets", true);

    await sync.sendAll(app, "id-app");

    expect(sent).toHaveLength(SETTING_KEYS.length);
    const byKey = new Map(sent.map((p) => [p.key, p]));
    for (const key of SETTING_KEYS) {
      expect(byKey.get(key)?.workspace_id).toBe("id-app");
    }
    expect(byKey.get("exclude")?.value).toEqual(["dist/", "*.log"]);
    expect(byKey.get("riskyAction.minDeletedFiles")?.value).toBe(5);
    expect(byKey.get("protectSecrets")?.value).toBe(true);
    // A setting VS Code has no value for is sent with its default.
    expect(byKey.get("maxFileSizeMiB")?.value).toBe(32);
    expect(byKey.get("quotaGiB")?.value).toBeNull();
    expect(byKey.get("enabled")?.value).toBe(true);
  });

  it("sends a changed setting once, with its new value, to the folder's workspace", async () => {
    const { values, sent, sync } = setup();
    await sync.sendAll(app, "id-app");
    await sync.sendAll(api, "id-api");
    sent.length = 0;

    values.get(app)?.set("exclude", ["build/"]);
    await sync.changed();
    await sync.changed();

    expect(sent).toEqual([{ workspace_id: "id-app", key: "exclude", value: ["build/"] }]);
  });

  it("sends nothing for a change that leaves every value as sent", async () => {
    const { values, sent, sync } = setup();
    values.get(app)?.set("retentionDays", 7);
    await sync.sendAll(app, "id-app");
    sent.length = 0;

    values.get(app)?.set("retentionDays", 7);
    values.get(app)?.set("exclude", []);
    await sync.changed();

    expect(sent).toEqual([]);
  });

  it("sends nothing for a folder that is not registered or was forgotten", async () => {
    const { values, sent, sync } = setup();
    await sync.sendAll(app, "id-app");
    sync.forget(app);
    sent.length = 0;

    values.get(app)?.set("retentionDays", 3);
    values.get(api)?.set("retentionDays", 3);
    await sync.changed();

    expect(sent).toEqual([]);
  });

  it("sends the changes of a folder one at a time, in order", async () => {
    const { values, sent, deps, sync } = setup();
    await sync.sendAll(app, "id-app");
    sent.length = 0;
    let release: () => void = () => undefined;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    const request = deps.request;
    deps.request = (<R>(method: string, params: unknown) =>
      request<R>(method, params).then(async (r) => {
        if (sent.length === 1) await held;
        return r;
      }));

    values.get(app)?.set("exclude", ["a/"]);
    const first = sync.changed();
    await vi.waitFor(() => {
      expect(sent).toHaveLength(1);
    });
    values.get(app)?.set("exclude", ["b/"]);
    const second = sync.changed();
    await new Promise((r) => setTimeout(r, 20));
    expect(sent).toHaveLength(1); // the second waits for the answer to the first
    release();
    await Promise.all([first, second]);

    expect(sent.map((p) => p.value)).toEqual([["a/"], ["b/"]]);
  });

  it("warns once about a value the daemon refuses and does not send it again", async () => {
    const { values, sent, deps, sync } = setup((p) =>
      p.key === "maxFileSizeMiB" && p.value === 0
        ? new RpcError(ErrorCode.InvalidParams, "settings.set maxFileSizeMiB: value 0 is not a whole number from 1 to 2147483647")
        : undefined,
    );
    await sync.sendAll(app, "id-app");
    sent.length = 0;

    values.get(app)?.set("maxFileSizeMiB", 0);
    await sync.changed();
    values.get(app)?.set("retentionDays", 3);
    await sync.changed();

    expect(sent).toEqual([
      { workspace_id: "id-app", key: "maxFileSizeMiB", value: 0 },
      { workspace_id: "id-app", key: "retentionDays", value: 3 },
    ]);
    expect(deps.warn).toHaveBeenCalledTimes(1);
    expect(deps.warn).toHaveBeenCalledWith(
      "Rewindspace could not apply the setting rewindspace.maxFileSizeMiB: settings.set maxFileSizeMiB: value 0 is not a whole number from 1 to 2147483647",
    );
    expect(deps.applied).not.toHaveBeenCalledWith(app, "maxFileSizeMiB", 0);
    expect(deps.applied).toHaveBeenCalledWith(app, "retentionDays", 3);
  });

  it("sends every value again when a folder is registered again (a reconnect)", async () => {
    const { sent, sync } = setup();
    await sync.sendAll(app, "id-app");
    await sync.sendAll(app, "id-app");

    expect(sent).toHaveLength(2 * SETTING_KEYS.length);
  });

  it("does not send a refused value again at a reconnect, only once it changes (review nit 7)", async () => {
    const { values, sent, deps, sync } = setup((p) =>
      p.key === "retentionDays" && p.value === 0 ? new RpcError(ErrorCode.InvalidParams, "bad value") : undefined,
    );
    values.get(app)?.set("retentionDays", 0);
    await sync.sendAll(app, "id-app");
    sent.length = 0;

    await sync.sendAll(app, "id-app");
    expect(sent.map((p) => p.key)).not.toContain("retentionDays");
    expect(sent).toHaveLength(SETTING_KEYS.length - 1);
    expect(deps.warn).toHaveBeenCalledTimes(1);

    sent.length = 0;
    values.get(app)?.set("retentionDays", 3);
    await sync.changed();
    expect(sent).toEqual([{ workspace_id: "id-app", key: "retentionDays", value: 3 }]);
  });

  it("keeps sending after a send failed (review S1)", async () => {
    const { values, sent, deps, sync } = setup();
    await sync.sendAll(app, "id-app");
    sent.length = 0;
    const read = deps.read;
    let fail = true;
    deps.read = (folder: string, key: SettingKey) => {
      if (fail && key === "exclude") {
        fail = false;
        throw new Error("configuration unreadable");
      }
      return read(folder, key);
    };

    values.get(app)?.set("exclude", ["a/"]);
    await expect(sync.changed()).rejects.toThrow("configuration unreadable");
    await sync.changed();
    expect(sent).toEqual([{ workspace_id: "id-app", key: "exclude", value: ["a/"] }]);
  });

  it("has the defaults of architecture section 8", () => {
    expect(SETTING_DEFAULTS).toEqual({
      enabled: true,
      maxFileSizeMiB: 32,
      quotaGiB: null,
      retentionDays: 7,
      exclude: [],
      protectSecrets: null,
      protectGitDir: true,
      "riskyAction.minDeletedFiles": 20,
      "riskyAction.minChangedMiB": 50,
    });
  });
});
