// Spike S5 probe (docs/spikes/S5.md): how faithfully VS Code shell
// integration reports terminal commands. Not part of the e2e suite; run it
// with `xvfb-run -a npm run test:e2e -- s5Probe`. RWS_S5_SHELLS lists shell
// paths separated by ":" (default "bash"); RWS_S5_OUT names a JSON file for
// the results. Each shell runs with an empty HOME (no user rc files), and
// bash also once with the real HOME; HISTFILE always points into a temporary
// folder, so the user's shell history is never written, and that folder is
// deleted at the end.
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";

import * as vscode from "vscode";

interface Seen {
  kind: "start" | "end";
  atMs: number;
  line: string;
  confidence: string;
  trusted: boolean;
  cwd: string | undefined;
  exitCode?: number | undefined;
}

interface CaseResult {
  name: string;
  sent: string;
  /** Event times are milliseconds after this. */
  t0: number;
  events: Seen[];
}

interface ShellResult {
  shell: string;
  home: string;
  integrationMs: number | undefined;
  cases: CaseResult[];
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

const confidenceName = (c: vscode.TerminalShellExecutionCommandLineConfidence) =>
  ({ 0: "low", 1: "medium", 2: "high" })[c];

/** home undefined keeps the real HOME and its rc files. */
async function probe(shellPath: string, home: string | undefined, histfile: string, workspace: string): Promise<ShellResult> {
  const fish = path.basename(shellPath) === "fish";
  const terminal = vscode.window.createTerminal({
    name: `s5 ${path.basename(shellPath)}`,
    shellPath,
    cwd: workspace,
    env: home === undefined ? { HISTFILE: histfile } : { HOME: home, HISTFILE: histfile },
  });
  const result: ShellResult = { shell: shellPath, home: home ?? "real", integrationMs: undefined, cases: [] };
  let current: CaseResult | undefined;
  const record = (kind: "start" | "end", e: vscode.TerminalShellExecution, exitCode?: number) => {
    if (current === undefined) return;
    current.events.push({
      kind,
      atMs: Date.now() - current.t0,
      line: e.commandLine.value,
      confidence: confidenceName(e.commandLine.confidence),
      trusted: e.commandLine.isTrusted,
      cwd: e.cwd?.fsPath,
      ...(kind === "end" ? { exitCode } : {}),
    });
  };
  const subs = [
    vscode.window.onDidStartTerminalShellExecution((e) => {
      if (e.terminal === terminal) record("start", e.execution);
    }),
    vscode.window.onDidEndTerminalShellExecution((e) => {
      if (e.terminal === terminal) record("end", e.execution, e.exitCode);
    }),
  ];
  const ends = () => current?.events.filter((e) => e.kind === "end").length ?? 0;
  const waitEnds = async (want: number, waitMs: number) => {
    const t0 = Date.now();
    while (ends() < want && Date.now() - t0 < waitMs) await sleep(50);
    await sleep(300);
  };
  /** Sends text as typed input; waits for `wantEnds` end events (or the timeout), then 300 ms. */
  const step = async (name: string, text: string, opts: { wantEnds?: number; waitMs?: number; enter?: boolean } = {}) => {
    const t0 = Date.now();
    const sent = text.length > 80 ? `${text.slice(0, 40)}... (${String(text.length)} chars)` : text;
    current = { name, sent, t0, events: [] };
    result.cases.push(current);
    terminal.sendText(text, opts.enter ?? true);
    await waitEnds(opts.wantEnds ?? 1, opts.waitMs ?? 10_000);
  };

  try {
    const t0 = Date.now();
    // Typed before shell integration is up: is it still seen?
    await step("typed before activation", "echo early", { waitMs: 15_000 });
    while (terminal.shellIntegration === undefined && Date.now() - t0 < 20_000) await sleep(50);
    if (terminal.shellIntegration !== undefined) result.integrationMs = Date.now() - t0;
    await step("exit 0", "true");
    await step("exit 1", "false");
    await step("exit 42", "sh -c 'exit 42'");
    await step("not found", "rws_no_such_command");
    await step("unicode and quotes", `echo héllo ✓ "two words" 'single'`);
    await step("compound line", "echo a; echo b");
    await step("alias", "alias rwsll='ls -a'; rwsll >/dev/null");
    await step("alias use", "rwsll >/dev/null");
    await step("cd into folder with space", `cd "sub dir"`);
    await step("command after cd", "pwd");
    await step("cd back", "cd ..");
    await step("sleep 2", "sleep 2");
    await step("long line (5000 chars)", `echo ${"x".repeat(5000)} >/dev/null`);
    await step("backspace edit", "echo abcd\x7f\x7fxy");
    await step("history recall (up arrow)", "\x1b[A", { enter: false, waitMs: 1500, wantEnds: 0 });
    terminal.sendText("", true);
    await sleep(1500);
    await step("multi-line", fish ? "if true\necho multi\nend" : "if true; then\necho multi\nfi");
    await step("background job", "sleep 1 &");
    await step("empty enter", "", { waitMs: 1500, wantEnds: 0 });
    // Ctrl-C while a command runs.
    await step("interrupted (Ctrl-C)", "sleep 30", { waitMs: 800, wantEnds: 0 });
    terminal.sendText("\x03", false);
    await waitEnds(1, 5000);
    // A nested shell without shell integration: are its commands seen?
    await step("nested sh", "sh", { waitMs: 1500, wantEnds: 0 });
    terminal.sendText("echo inner-1", true);
    await sleep(800);
    terminal.sendText("touch inner-file", true);
    await sleep(800);
    terminal.sendText("exit", true);
    await waitEnds(1, 5000);
    await step("after nested sh", "echo back");
    // How agents such as Copilot run commands: the API, not typed input.
    const t3 = Date.now();
    current = { name: "executeCommand API", sent: "echo via-api", t0: t3, events: [] };
    result.cases.push(current);
    terminal.shellIntegration?.executeCommand("echo via-api");
    await waitEnds(1, 10_000);
    // The terminal is closed while a command runs: does the end come?
    await step("terminal closed while running", "sleep 30", { waitMs: 800, wantEnds: 0 });
    terminal.dispose();
    await waitEnds(1, 3000);
  } finally {
    current = undefined;
    for (const s of subs) s.dispose();
    terminal.dispose();
  }
  return result;
}

export async function run(): Promise<void> {
  const folder = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
  if (folder === undefined) throw new Error("no workspace folder");
  mkdirSync(path.join(folder, "sub dir"), { recursive: true });
  const shells = (process.env.RWS_S5_SHELLS ?? "bash").split(":").filter((s) => s !== "");
  const results: ShellResult[] = [];
  const scratch = mkdtempSync(path.join(tmpdir(), "rws-s5-"));
  try {
    for (const [i, shell] of shells.entries()) {
      const home = path.join(scratch, `home-${String(i)}`);
      mkdirSync(home);
      results.push(await probe(shell, home, path.join(home, "history"), folder));
      if (path.basename(shell) === "bash") results.push(await probe(shell, undefined, path.join(scratch, "history"), folder));
    }
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
  const report = { vscode: vscode.version, workspace: folder, results };
  const text = JSON.stringify(report, null, 2);
  if (process.env.RWS_S5_OUT !== undefined) writeFileSync(process.env.RWS_S5_OUT, text);
  console.log(text);
}
