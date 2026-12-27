import { beforeEach, describe, expect, it } from "vitest";

import type { WorkspaceStatusResult } from "../protocol";
import { reportHtml, type ReportOptions } from "./report";
import { summarize } from "./text";

const GiB = 1024 ** 3;
const NOW = new Date(2026, 11, 27, 15, 30, 0);
const opts: ReportOptions = { nonce: "n0nce", retentionDays: () => 7, maxFileMiB: () => 32 };

function st(over: Partial<WorkspaceStatusResult> = {}): WorkspaceStatusResult {
  return {
    state: "protected",
    reasons: [],
    lag_ms_p99: 300,
    queue_depth: 0,
    store_bytes: 1.2 * GiB,
    quota_bytes: 5 * GiB,
    unprotected: { excluded: 0, oversize: 0, unwatched_dirs: 0 },
    gaps_recent: 0,
    ...over,
  };
}

/** The text of the page without tags, spaces collapsed. */
const text = (html: string) =>
  html
    .replace(/<style[\s\S]*?<\/style>/g, "")
    .replace(/<[^>]+>/g, " ")
    .replace(/\s+/g, " ")
    .trim();

describe("reportHtml (DESIGN report webview, P1-FR-92)", () => {
  const degraded = st({
    state: "degraded",
    reasons: [
      { cause: "unsupported_subtree", count: 1, items: [{ path: "data", detail: "tmpfs" }] },
      { cause: "unwatched_dirs", count: 12 },
      { cause: "user_excluded", count: 2 },
    ],
    unprotected: { excluded: 2, oversize: 3, unwatched_dirs: 12 },
    gaps_recent: 4,
  });
  let html = "";
  beforeEach(() => {
    html = reportHtml([summarize({ name: "app", path: "/home/dev/app", status: degraded }, true, NOW)], opts);
  });

  it("has a strict CSP, no script and one style element with the nonce", () => {
    expect(html).toMatch(/^<!DOCTYPE html>/);
    expect(html).toContain(
      `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'nonce-n0nce';">`,
    );
    expect(html).not.toMatch(/<script/i);
    expect(html.match(/<style/g)).toHaveLength(1);
    expect(html).toContain(`<style nonce="n0nce">`);
  });

  it("opened at a section, allows one script with the nonce that scrolls to it, and nothing else (T1.7.6)", () => {
    for (const section of ["status", "coverage", "storage"] as const) {
      const page = reportHtml([summarize({ name: "app", path: "/home/dev/app", status: degraded }, true, NOW)], {
        ...opts,
        section,
      });
      expect(page).toContain(
        `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'nonce-n0nce'; script-src 'nonce-n0nce';">`,
      );
      expect(page.match(/<script/g)).toHaveLength(1);
      expect(page).toContain(`<script nonce="n0nce">document.getElementById("${section}").scrollIntoView();</script>`);
    }
  });

  it("has the sections Status, Coverage, Gaps and Storage in order, with ids for links", () => {
    const ids = [...html.matchAll(/<h2 id="([a-z]+)">([^<]+)<\/h2>/g)].map((m) => [m[1], m[2]]);
    expect(ids).toEqual([
      ["status", "Status"],
      ["coverage", "Coverage"],
      ["gaps", "Gaps"],
      ["storage", "Storage"],
    ]);
  });

  it("states the status with its reason in a polite live region and lists the other causes", () => {
    expect(html).toContain(
      `<p aria-live="polite">Rewindspace: Degraded. 1 folder is on a filesystem Rewindspace does not support and is not protected: data (tmpfs).</p>`,
    );
    const t = text(html);
    expect(t).toContain("12 folders have no live watch and are checked every 30 s.");
    expect(t).toContain("2 folders are excluded by your rules and are not protected.");
  });

  it("gives coverage, gap and storage numbers in tables with header cells", () => {
    expect(html.match(/<table>/g)).toHaveLength(4);
    const t = text(html);
    expect(t).toContain(
      "Folder Excluded by rule (folders) Over 32 MiB (files) Unwatched folders Unsupported filesystem (folders) app 2 3 12 1",
    );
    expect(t).toContain("Folder Gaps in the last 24 h app 4");
    expect(t).toContain("Folder Used Quota Retention app 1.2 GiB 5.0 GiB 7 days");
    expect(html).toContain(`<th scope="col">Folder</th>`);
  });

  it("escapes folder names and paths", () => {
    const evil = st({ state: "degraded", reasons: [{ cause: "unsupported_subtree", count: 1, items: [{ path: "<b>x</b>", detail: "tmpfs" }] }] });
    const page = reportHtml([summarize({ name: "a&<i>", path: "/w/a", status: evil }, true, NOW)], opts);
    expect(page).not.toContain("<b>x</b>");
    expect(page).not.toContain("a&<i>");
    expect(page).toContain("&lt;b&gt;x&lt;/b&gt;");
    expect(page).toContain("a&amp;&lt;i&gt;");
  });

  it("shows a shortened retention, and says when no folder of the window is protected", () => {
    const short = st({ reasons: [{ cause: "retention_shortened", count: 3 }] });
    const t = text(reportHtml([summarize({ name: "app", path: "/w/app", status: short }, true, NOW)], opts));
    expect(t).toContain("app 1.2 GiB 5.0 GiB 3 days, shortened to stay under the quota");

    const none = text(reportHtml([summarize({ name: "app", path: "/w/app" }, true, NOW)], opts));
    expect(none).toContain("Rewindspace: Unprotected. This folder is not protected.");
    expect(none).toContain("No folder of this window is protected.");
    expect(none).not.toContain("Excluded by rule");

    const gone = text(reportHtml([summarize({ name: "app", path: "/w/app", status: st() }, false, NOW)], opts));
    expect(gone).toContain("Rewindspace: Unprotected. Background service not reachable.");
  });

  it("names each folder of a multi-root window in the Status table", () => {
    const page = reportHtml(
      [
        summarize({ name: "app", path: "/w/app", status: st() }, true, NOW),
        summarize({ name: "lib", path: "/w/lib", status: st({ state: "paused", paused_at: new Date(2026, 11, 27, 15, 2).getTime() }) }, true, NOW),
      ],
      opts,
    );
    const t = text(page);
    expect(t).toContain("Folder State Details");
    expect(t).toContain("app Protected Changes become durable in about 0.3 s (p99).");
    expect(t).toContain("lib Paused Paused at 15:02. New changes are not captured until you run Resume Protection.");
    // The live line is the worst folder's.
    expect(page).toContain(`<p aria-live="polite">Rewindspace: Paused at 15:02.`);
  });
});
