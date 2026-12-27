import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { EVENTS_MAX_LINE_BYTES, Method, type EventsIngestParams } from "../protocol";
import { gitAPI, watchGit, type GitAPI, type GitExtension, type Repository } from "./git";
import { startEventSources } from "./index";
import { relativeTo, truncateUtf8 } from "./paths";
import type { EventSink, SourceEvent } from "./queue";
import { QUEUE_DEFAULTS } from "./queue";
import { watchSaves } from "./saves";
import { watchTerminal } from "./terminal";

// A minimal event emitter, as vscode.EventEmitter behaves.
interface Emitter<T> {
  event: (listener: (e: T) => void) => { dispose(): void };
  fire(e: T): void;
  listeners(): number;
}

// The real `vscode` module exists only inside the extension host; the
// mock gives the events the sources listen to.
const fake = vi.hoisted(() => {
  function emitter<T>(): Emitter<T> {
    const ls = new Set<(e: T) => void>();
    return {
      event: (l) => {
        ls.add(l);
        return {
          dispose: () => {
            ls.delete(l);
          },
        };
      },
      fire: (e) => {
        for (const l of [...ls]) l(e);
      },
      listeners: () => ls.size,
    };
  }
  const state: { folders: { uri: { scheme: string; fsPath: string } }[]; gitExtension: unknown } = {
    folders: [],
    gitExtension: undefined,
  };
  return Object.assign(state, {
    emitter,
    save: emitter<unknown>(),
    start: emitter<unknown>(),
    end: emitter<unknown>(),
  });
});

vi.mock("vscode", () => ({
  workspace: {
    onDidSaveTextDocument: fake.save.event,
    get workspaceFolders() {
      return fake.folders;
    },
  },
  window: {
    onDidStartTerminalShellExecution: fake.start.event,
    onDidEndTerminalShellExecution: fake.end.event,
  },
  extensions: {
    getExtension: (id: string) => (id === "vscode.git" ? fake.gitExtension : undefined),
  },
}));

const file = (fsPath: string) => ({ scheme: "file", fsPath });

/** A sink that records what the sources push. */
function recorder(): EventSink & { got: [string, SourceEvent][] } {
  const got: [string, SourceEvent][] = [];
  return {
    got,
    push: (root, ev) => {
      got.push([root, structuredClone(ev)]);
    },
  };
}

const disposables: { dispose(): void }[] = [];
afterEach(() => {
  for (const d of disposables.splice(0)) d.dispose();
  fake.folders = [];
  fake.gitExtension = undefined;
});

describe("relativeTo", () => {
  it.each([
    ["/w", "/w/a.go", "a.go"],
    ["/w", "/w/src/a.go", "src/a.go"],
    ["/w", "/w", "."],
    ["/w/", "/w/x/../y", "y"],
    ["/w", "/w/..a", "..a"],
    ["/w", "/other/a.go", undefined],
    ["/w", "/w2/a.go", undefined],
    ["/w", "/", undefined],
  ])("relativeTo(%s, %s) = %s", (root, abs, want) => {
    expect(relativeTo(root, abs)).toBe(want);
  });
});

describe("truncateUtf8", () => {
  it("keeps a string that fits", () => {
    expect(truncateUtf8("héllo", 6)).toBe("héllo");
  });
  it("cuts at a byte limit, never inside a character", () => {
    expect(truncateUtf8("abcdef", 3)).toBe("abc");
    expect(truncateUtf8("aé", 2)).toBe("a"); // é is 2 bytes
    expect(truncateUtf8("a😀b", 4)).toBe("a"); // 😀 is 4 bytes
    expect(truncateUtf8("a😀b", 5)).toBe("a😀");
  });
});

describe("watchSaves", () => {
  it("sends a save to every folder that holds the file, with its relative path", () => {
    const sink = recorder();
    disposables.push(watchSaves(sink, () => ["/w", "/w/sub", "/other"], () => 42));
    fake.save.fire({ uri: file("/w/sub/a.go") });
    expect(sink.got).toStrictEqual([
      ["/w", { kind: "save", event: { at_ms: 42, path: "sub/a.go" } }],
      ["/w/sub", { kind: "save", event: { at_ms: 42, path: "a.go" } }],
    ]);
  });

  it("ignores documents outside the folders and documents that are not files", () => {
    const sink = recorder();
    disposables.push(watchSaves(sink, () => ["/w"], () => 42));
    fake.save.fire({ uri: file("/elsewhere/a.go") });
    fake.save.fire({ uri: { scheme: "untitled", fsPath: "/w/Untitled-1" } });
    fake.save.fire({ uri: { scheme: "vscode-userdata", fsPath: "/w/settings.json" } });
    expect(sink.got).toStrictEqual([]);
  });

  it("stops listening on dispose", () => {
    const d = watchSaves(recorder(), () => ["/w"], () => 42);
    expect(fake.save.listeners()).toBe(1);
    d.dispose();
    expect(fake.save.listeners()).toBe(0);
  });
});

describe("watchTerminal", () => {
  function execution(line: string, cwd?: string) {
    return { commandLine: { value: line, isTrusted: true, confidence: 2 }, cwd: cwd === undefined ? undefined : file(cwd) };
  }

  it("sends the start and the end of a command to every folder, with one id and the cwd relative to each", () => {
    const sink = recorder();
    let now = 1000;
    let n = 0;
    disposables.push(
      watchTerminal(sink, () => ["/w", "/v"], () => now, () => `id-${String(++n)}`),
    );
    const exec = execution("rm -rf dist", "/w/src");
    fake.start.fire({ execution: exec });
    now = 1500;
    fake.end.fire({ execution: exec, exitCode: 1 });
    expect(sink.got).toStrictEqual([
      ["/w", { kind: "command", event: { id: "id-1", line: "rm -rf dist", cwd: "src", start_ms: 1000 } }],
      ["/v", { kind: "command", event: { id: "id-1", line: "rm -rf dist", cwd: "", start_ms: 1000 } }],
      ["/w", { kind: "command", event: { id: "id-1", line: "rm -rf dist", cwd: "src", start_ms: 1000, end_ms: 1500, exit_code: 1 } }],
      ["/v", { kind: "command", event: { id: "id-1", line: "rm -rf dist", cwd: "", start_ms: 1000, end_ms: 1500, exit_code: 1 } }],
    ]);
  });

  it("takes the line and cwd known at the end, and leaves out an unknown exit code", () => {
    const sink = recorder();
    disposables.push(watchTerminal(sink, () => ["/w"], () => 7, () => "id"));
    const start = execution("gi");
    fake.start.fire({ execution: start });
    // VS Code may report a more accurate line at the end, on the same execution.
    const end = Object.assign(start, execution("git status", "/w"));
    fake.end.fire({ execution: end, exitCode: undefined });
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([
      { id: "id", line: "gi", cwd: "", start_ms: 7 },
      { id: "id", line: "git status", cwd: ".", start_ms: 7, end_ms: 7 },
    ]);
  });

  it("never sends an end before its start when the clock steps back (review of T1.3.1)", () => {
    const sink = recorder();
    let now = 5000;
    disposables.push(watchTerminal(sink, () => ["/w"], () => now, () => "id"));
    const exec = execution("make", "/w");
    fake.start.fire({ execution: exec });
    now = 3000; // the wall clock stepped back 2 s
    fake.end.fire({ execution: exec, exitCode: 0 });
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([
      { id: "id", line: "make", cwd: ".", start_ms: 5000 },
      { id: "id", line: "make", cwd: ".", start_ms: 5000, end_ms: 5000, exit_code: 0 },
    ]);
  });

  it("gives an end without a start a new id, starting at its end", () => {
    const sink = recorder();
    disposables.push(watchTerminal(sink, () => ["/w"], () => 9, () => "fresh"));
    fake.end.fire({ execution: execution("make", "/w"), exitCode: 0 });
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([
      { id: "fresh", line: "make", cwd: ".", start_ms: 9, end_ms: 9, exit_code: 0 },
    ]);
  });

  it("cuts a long command line to EVENTS_MAX_LINE_BYTES and ignores a cwd that is not a file path", () => {
    const sink = recorder();
    disposables.push(watchTerminal(sink, () => ["/w"], () => 1, () => "id"));
    const exec = { commandLine: { value: "é".repeat(EVENTS_MAX_LINE_BYTES), isTrusted: false, confidence: 0 }, cwd: { scheme: "vscode-remote", fsPath: "/w" } };
    fake.start.fire({ execution: exec });
    const ev = sink.got[0]?.[1];
    expect(ev?.kind).toBe("command");
    if (ev?.kind !== "command") return;
    expect(Buffer.byteLength(ev.event.line)).toBe(EVENTS_MAX_LINE_BYTES);
    expect(ev.event.cwd).toBe("");
  });

  it("repeats the start's line at an end with an empty line, as fish reports it (T1.3.10)", () => {
    const sink = recorder();
    let now = 100;
    disposables.push(watchTerminal(sink, () => ["/w"], () => now, () => "id"));
    const exec = execution("npm test", "/w");
    fake.start.fire({ execution: exec });
    exec.commandLine.value = "";
    now = 200;
    fake.end.fire({ execution: exec, exitCode: 0 });
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([
      { id: "id", line: "npm test", cwd: ".", start_ms: 100 },
      { id: "id", line: "npm test", cwd: ".", start_ms: 100, end_ms: 200, exit_code: 0 },
    ]);
  });

  it("sends nothing for an empty Enter: an empty line at the start and at the end, and no exit code (T1.3.10)", () => {
    const sink = recorder();
    disposables.push(watchTerminal(sink, () => ["/w"], () => 1, () => "id"));
    const exec = execution("", "/w");
    fake.start.fire({ execution: exec });
    expect(sink.got).toStrictEqual([]);
    fake.end.fire({ execution: exec, exitCode: undefined });
    // The same holds for an end whose start came before the extension did.
    fake.end.fire({ execution: execution("", "/w"), exitCode: undefined });
    expect(sink.got).toStrictEqual([]);
  });

  it("holds back the start of an empty line and sends only its end, with its start time, when it has an exit code (T1.3.10)", () => {
    const sink = recorder();
    let now = 300;
    disposables.push(watchTerminal(sink, () => ["/w"], () => now, () => "id"));
    // A nested `sh` in zsh: an empty line, but an exit code at its end.
    const exec = execution("", "/w");
    fake.start.fire({ execution: exec });
    expect(sink.got).toStrictEqual([]);
    now = 900;
    fake.end.fire({ execution: exec, exitCode: 0 });
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([
      { id: "id", line: "", cwd: ".", start_ms: 300, end_ms: 900, exit_code: 0 },
    ]);
  });

  it("holds back the start of an empty line and sends its end, with its start time, when the end has a line (T1.3.10)", () => {
    const sink = recorder();
    let now = 300;
    disposables.push(watchTerminal(sink, () => ["/w"], () => now, () => "id"));
    const exec = execution("", "/w");
    fake.start.fire({ execution: exec });
    exec.commandLine.value = "make";
    now = 400;
    fake.end.fire({ execution: exec, exitCode: undefined });
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([
      { id: "id", line: "make", cwd: ".", start_ms: 300, end_ms: 400 },
    ]);
  });

  it("sends an end without a start that has an empty line but an exit code, starting at its end (review of T1.3.10)", () => {
    const sink = recorder();
    disposables.push(watchTerminal(sink, () => ["/w"], () => 9, () => "fresh"));
    fake.end.fire({ execution: execution("", "/w"), exitCode: 2 });
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([
      { id: "fresh", line: "", cwd: ".", start_ms: 9, end_ms: 9, exit_code: 2 },
    ]);
  });

  it("drops an empty line whose exit code is not a safe integer, as one without an exit code (review of T1.3.10)", () => {
    const sink = recorder();
    disposables.push(watchTerminal(sink, () => ["/w"], () => 1, () => "id"));
    const exec = execution("", "/w");
    fake.start.fire({ execution: exec });
    fake.end.fire({ execution: exec, exitCode: 2 ** 53 });
    fake.end.fire({ execution: execution("", "/w"), exitCode: 1.5 });
    expect(sink.got).toStrictEqual([]);
  });

  it("stops listening on dispose", () => {
    const d = watchTerminal(recorder(), () => ["/w"], () => 1, () => "id");
    d.dispose();
    expect([fake.start.listeners(), fake.end.listeners()]).toStrictEqual([0, 0]);
  });
});

describe("watchGit", () => {
  type Head = { name?: string | undefined; commit?: string | undefined } | undefined;
  function repo(root: string, head?: Head) {
    const change = fake.emitter<undefined>();
    const r = {
      rootUri: file(root),
      state: { HEAD: head, onDidChange: change.event },
      move(next?: Head) {
        r.state.HEAD = next;
        change.fire(undefined);
      },
      listeners: () => change.listeners(),
    };
    return r;
  }
  function api(repos: ReturnType<typeof repo>[]) {
    const open = fake.emitter<Repository>();
    const close = fake.emitter<Repository>();
    const a: GitAPI = { repositories: repos, onDidOpenRepository: open.event, onDidCloseRepository: close.event };
    return Object.assign(a, { open, close });
  }
  const c1 = "a".repeat(40);
  const c2 = "b".repeat(40);

  it("sends a HEAD change to the folders the repository holds or is inside, not the state it starts with", () => {
    const sink = recorder();
    const top = repo("/w", { name: "main", commit: c1 });
    const nested = repo("/w/libs/x", { name: "main", commit: c1 });
    const a = api([top, nested]);
    disposables.push(watchGit(a, sink, () => ["/w", "/w/libs/x/src", "/other"], () => 5));
    expect(sink.got).toStrictEqual([]);
    top.move({ name: "fix", commit: c2 });
    nested.move({ name: undefined, commit: c2 }); // detached
    expect(sink.got).toStrictEqual([
      ["/w", { kind: "git", event: { at_ms: 5, repo: ".", branch: "fix", commit: c2 } }],
      // The folder is inside both repositories.
      ["/w/libs/x/src", { kind: "git", event: { at_ms: 5, repo: "", branch: "fix", commit: c2 } }],
      ["/w", { kind: "git", event: { at_ms: 5, repo: "libs/x", branch: "", commit: c2 } }],
      ["/w/libs/x/src", { kind: "git", event: { at_ms: 5, repo: "", branch: "", commit: c2 } }],
    ]);
  });

  it("sends nothing when the state changes but HEAD does not, or when HEAD becomes known for the first time", () => {
    const sink = recorder();
    const r = repo("/w");
    disposables.push(watchGit(api([r]), sink, () => ["/w"], () => 5));
    r.move({ name: "main", commit: c1 }); // first known HEAD
    r.move({ name: "main", commit: c1 }); // a status refresh
    expect(sink.got).toStrictEqual([]);
    r.move({ name: "main", commit: c2 }); // a commit
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([{ at_ms: 5, repo: ".", branch: "main", commit: c2 }]);
  });

  it("watches repositories opened later and stops watching closed ones", () => {
    const sink = recorder();
    const a = api([]);
    disposables.push(watchGit(a, sink, () => ["/w"], () => 5));
    const r = repo("/w", { name: "main", commit: c1 });
    a.open.fire(r);
    r.move({ name: "dev", commit: c1 });
    expect(sink.got).toHaveLength(1);
    a.close.fire(r);
    expect(r.listeners()).toBe(0);
  });

  it("sends an empty commit for one that is not a hex id", () => {
    const sink = recorder();
    const r = repo("/w", { name: "main", commit: c1 });
    disposables.push(watchGit(api([r]), sink, () => ["/w"], () => 5));
    r.move({ name: "main", commit: "HEAD~1" });
    expect(sink.got.map(([, ev]) => ev.event)).toStrictEqual([{ at_ms: 5, repo: ".", branch: "main", commit: "" }]);
  });

  it("stops listening on dispose", () => {
    const r = repo("/w", { name: "main", commit: c1 });
    const a = api([r]);
    watchGit(a, recorder(), () => ["/w"], () => 5).dispose();
    expect(r.listeners()).toBe(0);
  });
});

describe("gitAPI", () => {
  it("is undefined without the Git extension or when it is disabled", async () => {
    expect(await gitAPI()).toBeUndefined();
    fake.gitExtension = { isActive: true, exports: { enabled: false, getAPI: () => ({}) } };
    expect(await gitAPI()).toBeUndefined();
  });

  it("activates the Git extension and asks for API version 1", async () => {
    const theAPI = { repositories: [] };
    const getAPI = vi.fn(() => theAPI);
    const exports: GitExtension = { enabled: true, getAPI: getAPI as unknown as GitExtension["getAPI"] };
    fake.gitExtension = { isActive: false, activate: () => Promise.resolve(exports) };
    expect(await gitAPI()).toBe(theAPI);
    expect(getAPI).toHaveBeenCalledWith(1);
  });
});

describe("startEventSources", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("sends the events of each workspace folder with events.ingest", async () => {
    fake.folders = [{ uri: file("/w") }, { uri: { scheme: "vscode-vfs", fsPath: "/remote" } }];
    const request = vi.fn((_method: string, _params: unknown) => Promise.resolve({}));
    disposables.push(startEventSources(request));
    fake.save.fire({ uri: file("/w/a.go") });
    fake.save.fire({ uri: file("/remote/b.go") });
    const exec = { commandLine: { value: "ls", isTrusted: true, confidence: 2 }, cwd: file("/w") };
    fake.start.fire({ execution: exec });
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    expect(request).toHaveBeenCalledTimes(1);
    const [method, params] = request.mock.calls[0] ?? [];
    expect(method).toBe(Method.EventsIngest);
    const p = params as EventsIngestParams;
    expect(p.root).toBe("/w");
    expect(p.saves?.map((s) => s.path)).toStrictEqual(["a.go"]);
    expect(p.commands?.map((c) => [c.line, c.cwd, c.end_ms])).toStrictEqual([["ls", ".", undefined]]);
    expect(p.commands?.[0]?.id).toMatch(/^[0-9a-f]{8}-1$/);
  });

  it("stops every source on dispose", () => {
    const d = startEventSources(() => Promise.resolve({}));
    d.dispose();
    expect([fake.save.listeners(), fake.start.listeners(), fake.end.listeners()]).toStrictEqual([0, 0, 0]);
  });
});
