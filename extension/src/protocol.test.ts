import { readdirSync, readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";

import {
  ErrorCode,
  Method,
  PROTOCOL_VERSION,
  type HelloParams,
  type HelloResult,
  type ProtocolMismatchData,
  type ShutdownParams,
  type ShutdownResult,
  type StatusParams,
  type StatusResult,
} from "./protocol";

// Shared with the Go tests (internal/proto/proto_test.go).
const goldenDir = new URL("../../testdata/protocol/", import.meta.url);

// Makes every property required, also in nested objects and array elements,
// so a typed sample has to spell out optional fields too.
type DeepRequired<T> = T extends readonly (infer U)[]
  ? DeepRequired<U>[]
  : T extends object
    ? { [K in keyof T]-?: DeepRequired<T[K]> }
    : T;

// One typed sample per golden file. `satisfies` makes tsc reject a missing
// field, an extra field or a value outside a literal type; the test below
// makes vitest reject any difference from the golden file.
const samples: Record<string, unknown> = {
  [`${Method.Hello}.params.json`]: {
    client: "vscode",
    client_version: "0.1.0",
    protocol: 1,
  } satisfies DeepRequired<HelloParams>,
  [`${Method.Hello}.result.json`]: {
    daemon_version: "0.1.0",
    protocol: 1,
    capabilities: [],
  } satisfies DeepRequired<HelloResult>,
  [`${Method.Status}.params.json`]: {} satisfies DeepRequired<StatusParams>,
  [`${Method.Status}.result.json`]: {
    daemon_version: "0.1.0",
    protocol: 1,
    uptime_ms: 86400000,
    pid: 4242,
  } satisfies DeepRequired<StatusResult>,
  [`${Method.Shutdown}.params.json`]: {
    reason: "upgrade",
  } satisfies DeepRequired<ShutdownParams>,
  [`${Method.Shutdown}.result.json`]: {} satisfies DeepRequired<ShutdownResult>,
  "error.protocol_mismatch.data.json": {
    daemon_protocol: 1,
    client_protocol: 2,
  } satisfies DeepRequired<ProtocolMismatchData>,
};

function readGolden(file: string): unknown {
  return JSON.parse(readFileSync(new URL(file, goldenDir), "utf8"));
}

describe("protocol golden files", () => {
  it.each(Object.keys(samples))("%s equals its typed sample", (file) => {
    expect(samples[file]).toStrictEqual(readGolden(file));
  });

  it("has a typed sample for every golden file", () => {
    const onDisk = readdirSync(goldenDir)
      .filter((f) => f.endsWith(".json"))
      .sort();
    expect(Object.keys(samples).sort()).toStrictEqual(onDisk);
  });

  it("fails when the golden file lacks a field of the sample", () => {
    const golden = readGolden(`${Method.Hello}.params.json`) as Record<string, unknown>;
    delete golden.client_version;
    expect(samples[`${Method.Hello}.params.json`]).not.toStrictEqual(golden);
  });

  it("fails when the golden file has a field the sample lacks", () => {
    const golden = readGolden(`${Method.Hello}.params.json`) as Record<string, unknown>;
    golden.extra = true;
    expect(samples[`${Method.Hello}.params.json`]).not.toStrictEqual(golden);
  });

  it("makes tsc reject a sample with a missing field or a wrong literal", () => {
    // The checks are the @ts-expect-error lines: `npm run build` (tsc) fails
    // if either sample compiles.
    // @ts-expect-error: client_version is missing
    const missing = { client: "vscode", protocol: 1 } satisfies DeepRequired<HelloParams>;
    // @ts-expect-error: "reboot" is not a shutdown reason
    const wrongLiteral = { reason: "reboot" } satisfies DeepRequired<ShutdownParams>;
    // @ts-expect-error: an optional field is still required in a sample
    const optionalLeftOut = {} satisfies DeepRequired<ShutdownParams>;
    expect([missing, wrongLiteral, optionalLeftOut]).toHaveLength(3);
  });
});

describe("protocol constants", () => {
  it("uses protocol major version 1", () => {
    expect(PROTOCOL_VERSION).toBe(1);
  });

  it("pins every error code number", () => {
    expect(ErrorCode).toStrictEqual({
      ParseError: -32700,
      InvalidRequest: -32600,
      MethodNotFound: -32601,
      InvalidParams: -32602,
      ProtocolMismatch: -32001,
    });
  });

  it("keeps custom error codes in -32099..-32000", () => {
    const standard: readonly number[] = [-32700, -32600, -32601, -32602, -32603];
    for (const code of Object.values(ErrorCode) as number[]) {
      if (!standard.includes(code)) {
        expect(code).toBeGreaterThanOrEqual(-32099);
        expect(code).toBeLessThanOrEqual(-32000);
      }
    }
  });
});
