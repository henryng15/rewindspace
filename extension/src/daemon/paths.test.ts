import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";
import { afterEach, describe, expect, it } from "vitest";

import { daemonPaths, locateDaemon } from "./paths";

describe("daemonPaths (same rules as internal/daemon DefaultPaths)", () => {
  it("uses XDG_RUNTIME_DIR for the socket and XDG_STATE_HOME for logs", () => {
    expect(daemonPaths({ HOME: "/home/u", XDG_RUNTIME_DIR: "/run/user/1000", XDG_STATE_HOME: "/xdg/state" })).toEqual({
      stateDir: "/run/user/1000/rewindspace",
      socket: "/run/user/1000/rewindspace/daemon.sock",
      logDir: "/xdg/state/rewindspace/logs",
    });
  });

  it("falls back to HOME and ignores relative XDG values", () => {
    expect(daemonPaths({ HOME: "/home/u", XDG_RUNTIME_DIR: "run", XDG_STATE_HOME: "" })).toEqual({
      stateDir: "/home/u/.local/state/rewindspace/run",
      socket: "/home/u/.local/state/rewindspace/run/daemon.sock",
      logDir: "/home/u/.local/state/rewindspace/logs",
    });
  });

  it("fails without HOME or XDG directories", () => {
    expect(() => daemonPaths({ XDG_RUNTIME_DIR: "/run/user/1000" })).toThrow(/cannot find the state directory/);
  });
});

describe("locateDaemon (phase-0 section 4.3)", () => {
  let root = "";
  afterEach(() => {
    if (root !== "") rmSync(root, { recursive: true, force: true });
  });

  function extensionWith(target: string): string {
    root = mkdtempSync(path.join(tmpdir(), "rws-ext-"));
    mkdirSync(path.join(root, "bin", target), { recursive: true });
    const bin = path.join(root, "bin", target, "rewindspaced");
    writeFileSync(bin, "#!/bin/sh\n");
    chmodSync(bin, 0o755);
    return bin;
  }

  it("finds bin/<platform>-<arch>/rewindspaced", () => {
    const bin = extensionWith("linux-x64");
    expect(locateDaemon(root, "linux", "x64")).toBe(bin);
  });

  it("returns undefined for a platform or arch without a binary", () => {
    extensionWith("linux-x64");
    expect(locateDaemon(root, "linux", "arm64")).toBeUndefined();
    expect(locateDaemon(root, "darwin", "x64")).toBeUndefined();
  });

  it("returns undefined when the path is a directory", () => {
    root = mkdtempSync(path.join(tmpdir(), "rws-ext-"));
    mkdirSync(path.join(root, "bin", "linux-x64", "rewindspaced"), { recursive: true });
    expect(locateDaemon(root, "linux", "x64")).toBeUndefined();
  });
});
