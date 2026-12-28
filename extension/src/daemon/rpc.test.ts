import { Duplex } from "node:stream";
import { afterEach, describe, expect, it, vi } from "vitest";

import { ErrorCode, Method } from "../protocol";
import { MAX_INCOMING_LINE_BYTES, MAX_LINE_BYTES, RpcClient, RpcError, NotSentError } from "./rpc";

// A fake socket: what the client writes is recorded, what the test pushes is
// what the client reads.
function fakeSocket() {
  const written: string[] = [];
  const socket = new Duplex({
    read() {
      // Data arrives through reply().
    },
    write(chunk: Buffer, _encoding, callback) {
      written.push(chunk.toString("utf8"));
      callback();
    },
  });
  const reply = (data: string | Buffer) => socket.push(data);
  const requests = () =>
    written
      .join("")
      .split("\n")
      .filter((l) => l !== "")
      .map((l) => JSON.parse(l) as { jsonrpc: string; id: number; method: string; params: unknown });
  return { socket, written, reply, requests };
}

const result = (id: number, value: unknown) => JSON.stringify({ jsonrpc: "2.0", id, result: value }) + "\n";

afterEach(() => {
  vi.useRealTimers();
});

describe("RpcClient framing", () => {
  it("writes one JSON-RPC 2.0 line per request with increasing ids", async () => {
    const { socket, written, reply, requests } = fakeSocket();
    const rpc = new RpcClient(socket);

    const a = rpc.request(Method.Status, {});
    const b = rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0", protocol: 1 });
    const reqs = requests();
    expect(written.every((w) => w.endsWith("\n") && w.indexOf("\n") === w.length - 1)).toBe(true);
    expect(reqs).toEqual([
      { jsonrpc: "2.0", id: 1, method: Method.Status, params: {} },
      { jsonrpc: "2.0", id: 2, method: Method.Hello, params: { client: "vscode", client_version: "0.0.0", protocol: 1 } },
    ]);

    reply(result(1, { pid: 7 }) + result(2, { protocol: 1 }));
    await expect(a).resolves.toEqual({ pid: 7 });
    await expect(b).resolves.toEqual({ protocol: 1 });
    rpc.close();
  });

  it("joins a response split over several chunks, also inside a UTF-8 character", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request<{ v: string }>(Method.Status, {});

    const line = Buffer.from(result(1, { v: "héllo ✓" }), "utf8");
    const cut = line.indexOf(Buffer.from("✓", "utf8")) + 1; // inside the 3-byte character
    reply(line.subarray(0, 5));
    reply(line.subarray(5, cut));
    reply(line.subarray(cut));
    await expect(p).resolves.toEqual({ v: "héllo ✓" });
    rpc.close();
  });

  it("splits several responses in one chunk and matches them by id, in any order", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p1 = rpc.request(Method.Status, {});
    const p2 = rpc.request(Method.Status, {});
    const p3 = rpc.request(Method.Status, {});

    reply(result(3, "c") + "\n" + result(1, "a") + result(2, "b").slice(0, 10));
    await expect(p3).resolves.toBe("c");
    await expect(p1).resolves.toBe("a");
    reply(result(2, "b").slice(10));
    await expect(p2).resolves.toBe("b");
    rpc.close();
  });

  it("accepts a response line of exactly 1 MiB", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request<string>(Method.Status, {});

    const head = '{"jsonrpc":"2.0","id":1,"result":"';
    const tail = '"}';
    const line = head + "x".repeat(MAX_LINE_BYTES - head.length - tail.length) + tail;
    expect(Buffer.byteLength(line)).toBe(MAX_LINE_BYTES);
    reply(line + "\n");
    await expect(p).resolves.toHaveLength(MAX_LINE_BYTES - head.length - tail.length);
    rpc.close();
  });

  it("accepts a response line over 1 MiB, as a restore plan of 20k files gives (T1.7.4 review B1)", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request<string>(Method.Status, {});
    const big = "x".repeat(2 * MAX_LINE_BYTES);
    // In chunks, as a socket delivers it.
    const line = result(1, big);
    for (let i = 0; i < line.length; i += 65536) reply(line.slice(i, i + 65536));
    await expect(p).resolves.toHaveLength(big.length);
    expect(socket.destroyed).toBe(false);
    rpc.close();
  });

  it("closes the connection when a response line grows past 64 MiB", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request(Method.Status, {});

    expect(MAX_INCOMING_LINE_BYTES).toBe(64 * MAX_LINE_BYTES);
    const chunk = "x".repeat(MAX_LINE_BYTES);
    for (let i = 0; i < 64; i++) reply(chunk);
    reply("y"); // one byte over, still no newline
    await expect(p).rejects.toThrow(/longer than 64 MiB/);
    await rpc.closed;
    expect(socket.destroyed).toBe(true);
  });

  it("refuses to send a request line over 1 MiB", async () => {
    const { socket, written } = fakeSocket();
    const rpc = new RpcClient(socket);

    await expect(rpc.request(Method.Status, { pad: "x".repeat(MAX_LINE_BYTES) })).rejects.toThrow(/longer than 1 MiB/);
    expect(written).toHaveLength(0);
    expect(socket.destroyed).toBe(false);
    rpc.close();
  });

  it("closes the connection on a response that is not JSON", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request(Method.Status, {});

    reply("not json\n");
    await expect(p).rejects.toThrow(/not valid JSON/);
    await rpc.closed;
    expect(socket.destroyed).toBe(true);
  });

  it("passes notifications to the callback", async () => {
    const { socket, reply } = fakeSocket();
    const got: [string, unknown][] = [];
    const rpc = new RpcClient(socket, (method, params) => got.push([method, params]));
    reply(JSON.stringify({ jsonrpc: "2.0", method: "action.risky", params: { files: 3 } }) + "\n");
    reply(JSON.stringify({ jsonrpc: "2.0", id: 99, result: {} }) + "\n");
    await new Promise((resolve) => setImmediate(resolve));
    expect(got).toEqual([["action.risky", { files: 3 }]]);
    rpc.close();
  });

  it("ignores notifications and responses to unknown ids", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request(Method.Status, {});

    reply(JSON.stringify({ jsonrpc: "2.0", method: "status.changed", params: {} }) + "\n");
    reply(result(99, "stray"));
    reply(result(1, "ok"));
    await expect(p).resolves.toBe("ok");
    rpc.close();
  });
});

describe("RpcClient errors", () => {
  it("rejects with RpcError carrying code, message and data", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request("daemon.nope", {});

    reply(JSON.stringify({ jsonrpc: "2.0", id: 1, error: { code: ErrorCode.MethodNotFound, message: "Method not found" } }) + "\n");
    const err = await p.catch((e: unknown) => e);
    expect(err).toBeInstanceOf(RpcError);
    expect(err).toMatchObject({ code: ErrorCode.MethodNotFound, message: "Method not found" });
    rpc.close();
  });

  it("explains a -32001 protocol mismatch with both versions", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0", protocol: 1 });

    const data = { daemon_protocol: 2, client_protocol: 1 };
    reply(JSON.stringify({ jsonrpc: "2.0", id: 1, error: { code: ErrorCode.ProtocolMismatch, message: "protocol_mismatch", data } }) + "\n");
    const err = await p.catch((e: unknown) => e);
    expect(err).toBeInstanceOf(RpcError);
    expect(err).toMatchObject({ code: ErrorCode.ProtocolMismatch, data });
    expect((err as Error).message).toBe("protocol mismatch: the background service speaks protocol 2, this extension speaks protocol 1");
    rpc.close();
  });

  it("gives an error with a null id to the oldest pending request", async () => {
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p1 = rpc.request(Method.Status, {});
    const p2 = rpc.request(Method.Status, {});

    reply(JSON.stringify({ jsonrpc: "2.0", id: null, error: { code: ErrorCode.ParseError, message: "Parse error" } }) + "\n");
    await expect(p1).rejects.toMatchObject({ code: ErrorCode.ParseError });
    reply(result(2, "ok"));
    await expect(p2).resolves.toBe("ok");
    rpc.close();
  });

  it("times out a request, ignores its late reply and keeps the connection", async () => {
    vi.useFakeTimers();
    const { socket, reply } = fakeSocket();
    const rpc = new RpcClient(socket);

    const p = rpc.request(Method.Status, {}, 50);
    const settled = p.catch((e: unknown) => e);
    await vi.advanceTimersByTimeAsync(49);
    reply(""); // nothing yet
    await vi.advanceTimersByTimeAsync(1);
    expect(await settled).toMatchObject({ message: "daemon.status timed out after 50 ms" });

    reply(result(1, "late"));
    const next = rpc.request(Method.Status, {});
    reply(result(2, "ok"));
    await expect(next).resolves.toBe("ok");
    expect(socket.destroyed).toBe(false);
    rpc.close();
  });

  it("rejects pending and later requests once the socket closes", async () => {
    const { socket } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request(Method.Status, {});

    socket.destroy();
    await expect(p).rejects.toThrow("connection to the background service closed");
    await expect(p).rejects.not.toBeInstanceOf(NotSentError);
    await rpc.closed;
    await expect(rpc.request(Method.Status, {})).rejects.toThrow("connection to the background service closed");
    // Only the later one was never written.
    await expect(rpc.request(Method.Status, {})).rejects.toBeInstanceOf(NotSentError);
  });

  it("rejects pending requests on close() and resolves closed", async () => {
    const { socket } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request(Method.Status, {});

    rpc.close();
    await expect(p).rejects.toThrow("connection to the background service closed");
    await rpc.closed;
    expect(socket.destroyed).toBe(true);
  });

  it("treats a socket error like a close", async () => {
    const { socket } = fakeSocket();
    const rpc = new RpcClient(socket);
    const p = rpc.request(Method.Status, {});

    socket.destroy(new Error("ECONNRESET"));
    await expect(p).rejects.toThrow("connection to the background service closed");
    await rpc.closed;
  });
});
