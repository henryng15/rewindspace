import { describe, expect, it } from "vitest";

import { type TimelineAction } from "./protocol";
import { protectionBadge } from "./timeline";

const action: TimelineAction = {
  action_id: 7,
  kind: "git_op",
  label: "checkout: moving from main to fix",
  started_seq: 10,
  ended_seq: 12,
  started_at_ms: 1000,
  ended_at_ms: 1100,
  files: 3,
  created: 1,
  modified: 2,
  deleted: 0,
  bytes_changed: 300,
  paused: false,
  risky: false,
};

describe("protectionBadge", () => {
  it("shows no badge while the summary is not known yet", () => {
    expect(protectionBadge(action)).toBeUndefined();
  });

  it("counts the restorable files out of the action's files", () => {
    expect(protectionBadge({ ...action, restorable: 2 })).toBe("2/3");
    expect(protectionBadge({ ...action, restorable: 0 })).toBe("0/3");
  });
});
