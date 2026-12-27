import { describe, expect, it, vi } from "vitest";

import { Method } from "./protocol";
import { purgeHistory, type PurgeDeps } from "./purge";

const app = { name: "app", path: "/home/dev/app" };
const prepared = {
  confirm_token: "tok",
  workspaces: [{ workspace_id: "id1", root: "/home/dev/app" }],
  bytes: 1288490189,
};

function deps(confirmed: boolean, folders = [app]) {
  const request = vi.fn((method: string) => Promise.resolve(method === Method.HistoryPurgePrepare ? prepared : {}));
  const d = {
    folders: () => folders,
    pick: vi.fn(() => Promise.resolve(folders[folders.length - 1])),
    request: request as unknown as PurgeDeps["request"],
    confirm: vi.fn(() => Promise.resolve(confirmed)),
    info: vi.fn(),
    error: vi.fn(),
    purged: vi.fn(),
  };
  return { d, request };
}

describe("purgeHistory", () => {
  it("asks with the modal copy, then purges with the token", async () => {
    const { d, request } = deps(true);
    await purgeHistory(d);

    expect(request).toHaveBeenNthCalledWith(1, Method.HistoryPurgePrepare, { root: "/home/dev/app" }, expect.any(Number));
    expect(d.confirm).toHaveBeenCalledWith(
      "Delete all history for app?",
      "1.2 GiB of versions will be deleted. This cannot be undone.",
      "Delete history",
    );
    expect(request).toHaveBeenNthCalledWith(
      2,
      Method.HistoryPurge,
      { workspace_id: "id1", confirm_token: "tok" },
      expect.any(Number),
    );
    expect(d.info).toHaveBeenCalledWith("Deleted all history for app. Files in the folder were not changed.");
  });

  it("tells the extension which workspace it purged, so its restore rows go (T1.7.4 review S2)", async () => {
    const { d } = deps(true);
    await purgeHistory(d);
    expect(d.purged).toHaveBeenCalledWith("id1");
    const none = deps(false);
    await purgeHistory(none.d);
    expect(none.d.purged).not.toHaveBeenCalled();
  });

  it("deletes nothing when the user does not confirm", async () => {
    const { d, request } = deps(false);
    await purgeHistory(d);
    expect(request).toHaveBeenCalledTimes(1);
    expect(d.info).not.toHaveBeenCalled();
  });

  it("asks which folder when there are several, and does nothing without a folder", async () => {
    const other = { name: "lib", path: "/home/dev/lib" };
    const several = deps(false, [app, other]);
    await purgeHistory(several.d);
    expect(several.d.pick).toHaveBeenCalled();
    expect(several.request).toHaveBeenCalledWith(Method.HistoryPurgePrepare, { root: "/home/dev/lib" }, expect.any(Number));

    const none = deps(true, []);
    await purgeHistory(none.d);
    expect(none.request).not.toHaveBeenCalled();
    expect(none.d.error).toHaveBeenCalledWith("Open a folder to delete its history.");
  });

  it("reports a failure and never says the history is deleted", async () => {
    const { d } = deps(true);
    d.request = vi.fn((method: string) =>
      method === Method.HistoryPurgePrepare ? Promise.resolve(prepared) : Promise.reject(new Error("disk error")),
    ) as unknown as PurgeDeps["request"];
    await purgeHistory(d);
    expect(d.error).toHaveBeenCalledWith("Rewindspace could not delete history: disk error");
    expect(d.info).not.toHaveBeenCalled();
  });
});
