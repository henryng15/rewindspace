// The extension activates in a real VS Code and starts the daemon it bundles
// (T1.7.0). runTest.ts stages the extension and points the XDG directories
// at a temporary folder, so the socket here is the test's own.
import * as assert from "node:assert/strict";
import { readlinkSync } from "node:fs";

import { describe, it } from "mocha";
import * as vscode from "vscode";

import { daemonPaths } from "../../src/daemon/paths";
import { RpcClient } from "../../src/daemon/rpc";
import { connectSocket } from "../../src/daemon/spawn";
import { Method, PROTOCOL_VERSION, type HelloResult, type StatusResult } from "../../src/protocol";

/** Asks the daemon at socket for hello and status; undefined while nobody answers. */
async function ask(socket: string): Promise<{ hello: HelloResult; status: StatusResult } | undefined> {
  const sock = await connectSocket(socket);
  if (sock === undefined) return undefined;
  const rpc = new RpcClient(sock);
  try {
    const hello = await rpc.request<HelloResult>(Method.Hello, {
      client: "vscode",
      client_version: "0.0.0-e2e",
      protocol: PROTOCOL_VERSION,
    });
    const status = await rpc.request<StatusResult>(Method.Status, {});
    return { hello, status };
  } finally {
    rpc.close();
  }
}

describe("activation", () => {
  it("activates, registers its command and starts the bundled daemon", async () => {
    const ext = vscode.extensions.getExtension("henryng15.rewindspace");
    assert.ok(ext, "the extension is installed");
    await ext.activate();
    assert.ok(ext.isActive);
    assert.ok((await vscode.commands.getCommands(true)).includes("rewindspace.purgeHistory"));

    const socket = daemonPaths(process.env).socket;
    const deadline = Date.now() + 30_000;
    let answer = await ask(socket);
    while (answer === undefined && Date.now() < deadline) {
      await new Promise((resolve) => setTimeout(resolve, 200));
      answer = await ask(socket);
    }
    assert.ok(answer, `the daemon answers on ${socket}`);
    assert.equal(answer.hello.protocol, PROTOCOL_VERSION);
    assert.equal(readlinkSync(`/proc/${String(answer.status.pid)}/exe`), process.env.RWS_E2E_DAEMON);
  });
});
