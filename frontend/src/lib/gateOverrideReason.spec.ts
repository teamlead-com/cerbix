import { describe, expect, it } from "vitest";

import { OVERRIDE_REASON_MAX, validateOverride } from "./gate";

// FR-046 §4.2 / §4.3: a gate override's reason is counted in code points, as the server counts it —
// not in UTF-16 units, which stopped a reason written with emoji at half the server's limit.

const EMOJI = "🙂"; // one code point, two UTF-16 units
const until = (now: Date) => new Date(now.getTime() + 3600_000).toISOString().slice(0, 16);

describe("validateOverride — the reason's length", () => {
  const now = new Date("2026-11-26T10:00:00Z");

  it("accepts 500 emoji (1,000 UTF-16 units)", () => {
    const reason = EMOJI.repeat(OVERRIDE_REASON_MAX);
    expect(reason.length).toBe(1000);
    expect(validateOverride(reason, until(now), now).reason).toBeUndefined();
  });

  it("refuses 501 emoji", () => {
    expect(validateOverride(EMOJI.repeat(OVERRIDE_REASON_MAX + 1), until(now), now).reason).toBe("At most 500 characters.");
  });

  it("counts the trimmed reason it sends", () => {
    expect(validateOverride(`  ${"r".repeat(OVERRIDE_REASON_MAX)}  `, until(now), now).reason).toBeUndefined();
  });
});
