import { describe, expect, it, vi } from "vitest";

import { StatusBar, statusPresentation } from "./statusBar";

interface FakeItem {
  text: string;
  tooltip?: string;
  name?: string;
  accessibilityInformation?: { label: string; role?: string };
  show: ReturnType<typeof vi.fn>;
  dispose: ReturnType<typeof vi.fn>;
}
const items: FakeItem[] = [];

// The real `vscode` module exists only inside the extension host.
vi.mock("vscode", () => ({
  StatusBarAlignment: { Left: 1, Right: 2 },
  window: {
    createStatusBarItem: vi.fn((id: string, alignment: number) => {
      const item: FakeItem = { text: "", show: vi.fn(), dispose: vi.fn() };
      items.push(Object.assign(item, { id, alignment }));
      return item;
    }),
  },
}));

const cases = [
  ["connected", "Rewindspace: connected", "Rewindspace is connected to its background service."],
  ["starting", "Rewindspace: starting", "Rewindspace is starting its background service."],
  ["not running", "Rewindspace: not running", "Rewindspace background service is not running."],
] as const;

describe("statusPresentation (P0-FR-07)", () => {
  it.each(cases)("maps %s to its exact text and a full-sentence label", (state, text, label) => {
    expect(statusPresentation(state)).toEqual({ text, label });
  });
});

describe("StatusBar", () => {
  it("creates one left item that shows each state with accessibilityInformation", () => {
    const bar = new StatusBar();
    expect(items).toHaveLength(1);
    const item = items[0] as FakeItem & { id: string; alignment: number };
    expect(item).toMatchObject({ id: "rewindspace.status", alignment: 1, name: "Rewindspace" });
    expect(item.show).not.toHaveBeenCalled();

    for (const [state, text, label] of cases) {
      bar.set(state);
      expect(item.text).toBe(text);
      expect(item.tooltip).toBe(label);
      expect(item.accessibilityInformation).toEqual({ label });
    }
    expect(item.show).toHaveBeenCalled();

    bar.dispose();
    expect(item.dispose).toHaveBeenCalledOnce();
  });
});
