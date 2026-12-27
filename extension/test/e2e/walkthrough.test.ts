// The first-run walkthrough (T1.7.7) in a real VS Code: it opens with
// `workbench.action.openWalkthrough`, its media files are staged with the
// extension, every command a step links to exists, and the restore demo of
// its Undo step runs against the real daemon.
import * as assert from "node:assert/strict";
import { existsSync, readdirSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";

import { describe, it } from "mocha";
import * as vscode from "vscode";

interface Step {
  id: string;
  description: string;
  media: { markdown?: string; svg?: string; image?: string };
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

describe("walkthrough (T1.7.7)", () => {
  const ext = vscode.extensions.getExtension("henryng15.rewindspace");
  const pkg = ext?.packageJSON as { contributes?: { walkthroughs?: { id: string; steps: Step[] }[] } } | undefined;
  const walkthrough = pkg?.contributes?.walkthroughs?.[0];

  // VS Code gives the extension no way to read which walkthrough the Welcome
  // editor shows (its tab reads `Welcome` for any id), so this proves that the
  // command runs and the editor opens; the unit test checks the contribution.
  it("opens the walkthrough in the Welcome editor", async () => {
    assert.ok(ext && walkthrough, "the extension declares a walkthrough");
    await vscode.commands.executeCommand("workbench.action.closeAllEditors");
    await vscode.commands.executeCommand("workbench.action.openWalkthrough", `${ext.id}#${walkthrough.id}`, false);
    let label = "";
    for (let i = 0; i < 100 && label === ""; i++) {
      label = vscode.window.tabGroups.activeTabGroup.activeTab?.label ?? "";
      if (label === "") await sleep(100);
    }
    assert.equal(label, "Welcome");
    await vscode.commands.executeCommand("workbench.action.closeAllEditors");
  });

  it("stages every step's media with the extension", () => {
    assert.ok(ext && walkthrough);
    for (const s of walkthrough.steps) {
      const file = s.media.markdown ?? s.media.svg ?? s.media.image ?? "";
      assert.ok(existsSync(path.join(ext.extensionPath, file)), `${s.id}: ${file}`);
    }
  });

  it("links only to commands that exist", async () => {
    assert.ok(ext && walkthrough);
    await ext.activate();
    const all = new Set(await vscode.commands.getCommands(false));
    const linked = walkthrough.steps.flatMap((s) =>
      [...s.description.matchAll(/\]\(command:([^)?\s]+)/g)].map((m) => m[1] ?? ""),
    );
    assert.ok(linked.length > 0);
    for (const id of linked) assert.ok(all.has(id), id);
  });

  it("runs the restore demo, which removes its temporary folder", async () => {
    assert.ok(ext);
    await ext.activate();
    const demoFolders = () => readdirSync(tmpdir()).filter((n) => n.startsWith("rewindspace-demo-"));
    const earlier = demoFolders();
    // Records the demo's messages; other suites replaced these functions
    // when they loaded, so this wraps theirs for the length of the test.
    const win = vscode.window as unknown as Record<string, unknown>;
    const before = { info: win.showInformationMessage, error: win.showErrorMessage };
    const infos: string[] = [];
    const errors: string[] = [];
    win.showInformationMessage = (m: string) => {
      infos.push(m);
      return Promise.resolve(undefined);
    };
    win.showErrorMessage = (m: string) => {
      errors.push(m);
      return Promise.resolve(undefined);
    };
    try {
      // The daemon may still be connecting after activation.
      for (let i = 0; i < 3; i++) {
        infos.length = 0;
        errors.length = 0;
        await vscode.commands.executeCommand("rewindspace.tryRestoreDemo");
        if (!errors.some((e) => e.includes("cannot reach its background service"))) break;
        await sleep(1000);
      }
    } finally {
      win.showInformationMessage = before.info;
      win.showErrorMessage = before.error;
    }
    assert.deepEqual(errors, []);
    assert.deepEqual(infos, [
      "Restore demo done: demo.txt was saved, deleted, then restored with the same text. The temporary demo folder was removed.",
    ]);
    const left = demoFolders().filter((n) => !earlier.includes(n));
    assert.deepEqual(left, []);
  });
});
