// The activation time of P1-NFR-12, with the daemon running. A separate entry
// (`npm run test:e2e -- activationTime`), so VS Code is fresh: runTest.ts
// starts the bundled daemon first and stages the extension without
// activationEvents, so the call timed here is what activates it (loading
// dist/extension.js and activate()). The call waits SETTLE_MS first, because
// the released extension activates on onStartupFinished, not while VS Code and
// its built-in extensions are still starting.
import * as assert from "node:assert/strict";
import { readlinkSync } from "node:fs";
import { performance } from "node:perf_hooks";

import * as vscode from "vscode";

import { daemonPaths } from "../../src/daemon/paths";
import { RpcClient } from "../../src/daemon/rpc";
import { connectSocket } from "../../src/daemon/spawn";
import { Method, PROTOCOL_VERSION, type StatusResult } from "../../src/protocol";

const LIMIT_MS = 200;
const SETTLE_MS = 10_000;

/** Checks that the daemon answering on the test's socket is the staged one. */
async function checkDaemon(): Promise<void> {
  const sock = await connectSocket(daemonPaths(process.env).socket);
  assert.ok(sock, "the daemon is running");
  const rpc = new RpcClient(sock);
  try {
    await rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0-e2e", protocol: PROTOCOL_VERSION });
    const { pid } = await rpc.request<StatusResult>(Method.Status, {});
    assert.equal(readlinkSync(`/proc/${String(pid)}/exe`), process.env.RWS_E2E_DAEMON);
  } finally {
    rpc.close();
  }
}

export async function run(): Promise<void> {
  const ext = vscode.extensions.getExtension("henryng15.rewindspace");
  assert.ok(ext, "the extension is installed");
  await checkDaemon();
  await new Promise((resolve) => setTimeout(resolve, SETTLE_MS));
  assert.ok(!ext.isActive, "nothing activated the extension before the measurement");
  const start = performance.now();
  await ext.activate();
  const ms = performance.now() - start;
  console.log(`P1-NFR-12 activate_ms=${ms.toFixed(1)} limit_ms=${String(LIMIT_MS)}`);
  // activate() returns nothing on its early error paths, which must not pass as a time.
  assert.ok(ext.exports !== undefined, "activate() ran to the end");
  assert.ok(ms < LIMIT_MS, `activation took ${ms.toFixed(1)} ms`);
}
