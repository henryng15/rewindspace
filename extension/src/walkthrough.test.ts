// The first-run walkthrough (T1.7.7): a `walkthroughs` contribution of
// package.json with markdown media under media/walkthrough/. VS Code opens it
// on first install and from Help > Welcome, so no extension code is involved.
import { existsSync, readFileSync } from "node:fs";
import * as path from "node:path";
import { describe, expect, it } from "vitest";

interface Step {
  id: string;
  title: string;
  description: string;
  media: { markdown?: string; image?: string; svg?: string; altText?: string };
}
interface Walkthrough {
  id: string;
  title: string;
  description: string;
  steps: Step[];
}
interface Pkg {
  contributes: {
    commands?: { command: string }[];
    viewsContainers?: { activitybar?: { id: string }[] };
    views?: Record<string, { id: string }[]>;
    walkthroughs?: Walkthrough[];
  };
}

const root = path.join(import.meta.dirname, "..");
const pkg = JSON.parse(readFileSync(path.join(root, "package.json"), "utf8")) as Pkg;
const walkthrough = pkg.contributes.walkthroughs?.[0];
const steps = walkthrough?.steps ?? [];

/** Built-in VS Code commands a step may link to (the e2e test checks they exist). */
const BUILTIN = ["vscode.openFolder", "workbench.action.openSettings"];

/** The command ids of the `command:` links in a step description, without their arguments. */
function linkedCommands(markdown: string): string[] {
  return [...markdown.matchAll(/\]\(command:([^)?\s]+)(?:\?[^)\s]*)?\)/g)].map((m) => m[1] ?? "");
}

function mediaFile(step: Step): string {
  return step.media.markdown ?? step.media.svg ?? step.media.image ?? "";
}

describe("walkthrough (T1.7.7)", () => {
  it("declares one walkthrough with the steps in order", () => {
    expect(pkg.contributes.walkthroughs).toHaveLength(1);
    expect(walkthrough).toMatchObject({ id: "start", title: "Get Started with Rewindspace" });
    expect(walkthrough?.description).not.toBe("");
    expect(steps.map((s) => s.id)).toEqual(["protect", "status", "timeline", "undo", "pause", "limits"]);
    for (const s of steps) {
      expect(s.title, s.id).not.toBe("");
      expect(s.description, s.id).not.toBe("");
    }
  });

  it("gives every step a media file under media/walkthrough/ that exists", () => {
    for (const s of steps) {
      const file = mediaFile(s);
      expect(file, s.id).toMatch(/^media\/walkthrough\/[a-z-]+\.(md|svg|png)$/);
      expect(existsSync(path.join(root, file)), file).toBe(true);
      if (s.media.image !== undefined) expect(s.media.altText, s.id).toBeTruthy();
    }
  });

  it("ships the walkthrough media in the VSIX", () => {
    const ignore = readFileSync(path.join(root, ".vscodeignore"), "utf8").split("\n");
    expect(ignore).toContain("!media/walkthrough/**");
  });

  it("links only to commands that are contributed or built in", () => {
    const contributed = new Set((pkg.contributes.commands ?? []).map((c) => c.command));
    for (const c of pkg.contributes.viewsContainers?.activitybar ?? []) contributed.add(`workbench.view.extension.${c.id}`);
    for (const views of Object.values(pkg.contributes.views ?? {})) {
      for (const v of views) contributed.add(`${v.id}.focus`);
    }
    for (const b of BUILTIN) contributed.add(b);
    const linked = steps.flatMap((s) => linkedCommands(s.description));
    expect(linked).toEqual(
      expect.arrayContaining([
        "rewindspace.showReport",
        "workbench.view.extension.rewindspace",
        "rewindspace.pauseProtection",
        "rewindspace.resumeProtection",
        "rewindspace.tryRestoreDemo",
      ]),
    );
    for (const id of linked) expect(contributed.has(id), id).toBe(true);
  });

  it("follows the EXPERIENCE voice: no banned words, exclamation marks or dashes as punctuation", () => {
    const texts = [walkthrough?.title ?? "", walkthrough?.description ?? ""];
    for (const s of steps) {
      texts.push(s.title, s.description);
      const file = path.join(root, mediaFile(s));
      if (file.endsWith(".md") && existsSync(file)) texts.push(readFileSync(file, "utf8"));
    }
    expect(texts.join("").length).toBeGreaterThan(0);
    for (const t of texts) {
      expect(t).not.toMatch(/\b(safe|safely|fully protected|backed up|guaranteed|don't worry|oops)\b/i);
      expect(t).not.toMatch(/!(?!\[)/);
      expect(t).not.toMatch(/\u2014|\u2013| -- /);
    }
  });

  it("parses command links with and without arguments", () => {
    expect(
      linkedCommands("[A](command:a.b)\n[B](command:c.d?%5B%22x%22%5D) [C](https://example.com)"),
    ).toEqual(["a.b", "c.d"]);
  });

  it("keeps to the spec in the Pause, Undo and limits copy (T1.7.7 review S3, S4, nit 5)", () => {
    expect(steps.find((s) => s.id === "pause")?.description).toContain("New changes are not captured until you resume.");
    const media = (id: string) => readFileSync(path.join(root, mediaFile(steps.find((s) => s.id === id) as Step)), "utf8");
    expect(media("undo")).toContain(
      "The current state is saved first, except files the preview lists as not covered, so you can undo the restore",
    );
    // The restore preview is built (T1.7.4): the media no longer calls it coming.
    expect(media("undo")).toContain("`Restore 198 files` opens the restore preview before anything is written.");
    expect(media("undo")).not.toMatch(/coming|not available yet/);
    expect(media("pause")).toContain("marked `not copied`");
    expect(media("pause")).not.toContain("not shown on the Timeline");
    expect(media("timeline")).toContain("`Undo this action`");
    expect(media("limits")).toContain("5 GiB or 10% of the free space at registration, whichever is smaller");
  });
});
