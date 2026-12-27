// Create Checkpoint in a real VS Code with the real daemon (T1.7.9): on the
// registered folder, the command asks for a label, the daemon stores the
// checkpoint, the message names its level, and the Timeline shows the
// checkpoint row as soon as the command resolves, with no refresh of its own.
//
// runTest.ts stages this file inside the extension, so `vscode` here is the
// extension's own API object: the window functions replaced in before()
// answer the extension's prompts and record its messages, and after() puts
// back the ones it found.
import * as assert from "node:assert/strict";

import { after, before, describe, it } from "mocha";
import * as vscode from "vscode";

import type { ExtensionApi } from "../../src/extension";
import { SECRET_PROMPT } from "../../src/register";

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

const LABEL = "e2e checkpoint";
const CREATED = `Created checkpoint "${LABEL}" for `;

describe("Create Checkpoint (T1.7.9)", function () {
  this.timeout(120_000);
  const shown = { infos: [] as string[], warnings: [] as string[], errors: [] as string[], inputs: [] as string[] };
  const win = vscode.window as unknown as Record<string, unknown>;
  const saved = new Map<string, unknown>();
  const replace = (name: string, f: unknown) => {
    saved.set(name, win[name]);
    win[name] = f;
  };
  let api: ExtensionApi;

  before(async () => {
    replace("showInformationMessage", (message: string) => {
      shown.infos.push(message);
      if (message.startsWith("Protect this folder?") || message.startsWith("Protect the folder ")) {
        return Promise.resolve("Protect");
      }
      return Promise.resolve(message === SECRET_PROMPT ? "No" : undefined);
    });
    replace("showWarningMessage", (message: string) => {
      shown.warnings.push(message);
      return Promise.resolve(undefined);
    });
    replace("showErrorMessage", (message: string) => {
      shown.errors.push(message);
      return Promise.resolve(undefined);
    });
    replace("showInputBox", (options?: vscode.InputBoxOptions) => {
      shown.inputs.push(options?.prompt ?? "");
      return Promise.resolve(LABEL);
    });
    const ext = vscode.extensions.getExtension<ExtensionApi | undefined>("henryng15.rewindspace");
    assert.ok(ext);
    const exported = await ext.activate();
    assert.ok(exported, "activate returns the extension API");
    api = exported;
  });

  after(() => {
    for (const [name, f] of saved) win[name] = f;
  });

  it("creates a labelled checkpoint of the registered folder and shows its row in the Timeline at once", async () => {
    const folder = vscode.workspace.workspaceFolders?.[0];
    assert.ok(folder, "the window has a folder");
    // Until the extension is connected and has registered the folder the
    // command says so and creates nothing: run it again until it creates
    // the checkpoint, keeping only the messages of the last run. A "Protect
    // this folder?" shown before before() replaced the window functions is
    // answered with its first button, Protect.
    const deadline = Date.now() + 60_000;
    let prompted = false;
    for (;;) {
      prompted ||= shown.infos.some((m) => m.startsWith("Protect"));
      for (const list of Object.values(shown)) list.length = 0;
      // Loaded before the command, so the row below comes from the
      // command's own refresh and not from a first load.
      await api.timeline.getChildren();
      await vscode.commands.executeCommand("rewindspace.createCheckpoint");
      if (shown.infos.some((m) => m.startsWith(CREATED)) || shown.warnings.some((m) => m.startsWith(CREATED))) break;
      assert.ok(Date.now() < deadline, `no checkpoint created: ${JSON.stringify(shown)}`);
      if (!prompted) await vscode.commands.executeCommand("notification.acceptPrimaryAction");
      await sleep(250);
    }
    assert.deepEqual(shown.errors, []);
    assert.ok(shown.inputs.includes(`Label of the checkpoint of ${folder.name} (optional)`), JSON.stringify(shown.inputs));
    // A healthy folder on a supported filesystem: the barrier holds.
    assert.ok(shown.infos.includes(`${CREATED}${folder.name}. Level: checkpoint.`), JSON.stringify(shown));

    const labels: string[] = [];
    for (const n of (await api.timeline.getChildren()) ?? []) {
      const item = await api.timeline.getTreeItem(n);
      const label = typeof item.label === "string" ? item.label : (item.label?.label ?? "");
      labels.push(`${label} | ${String(item.description)}`);
    }
    assert.ok(
      labels.some((l) => /^\d\d:\d\d {2}Checkpoint {2}e2e checkpoint \| checkpoint$/.test(l)),
      `no checkpoint row in ${JSON.stringify(labels)}`,
    );
  });
});
