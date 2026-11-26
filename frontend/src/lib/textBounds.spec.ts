import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";

import {
  BODY_MAX,
  NAME_MAX,
  TITLE_MAX,
  boundState,
  checkBound,
  oldLongHint,
  overLimitSentence,
  textLength,
} from "./textBounds";

// FR-044 / NFR-037 I10 (func-alert-text-bounds.md §3 D1–D3, §8): the SPA's limits, counted and judged
// the way the server's doors count and judge them.

const EMOJI = "🙂"; // one code point, two UTF-16 units, four bytes

describe("textBounds limits", () => {
  it("are D1's numbers", () => {
    expect(NAME_MAX).toBe(120);
    expect(TITLE_MAX).toBe(200);
    expect(BODY_MAX).toBe(10000);
  });

  it("are written in the one form the server's Go test parses", () => {
    // internal/… parses these three lines and compares them with the server's constants; a reformat
    // that moved or rewrote one would make that test read nothing.
    const src = readFileSync(resolve(__dirname, "textBounds.ts"), "utf8").split("\n");
    expect(src).toContain("export const NAME_MAX = 120");
    expect(src).toContain("export const TITLE_MAX = 200");
    expect(src).toContain("export const BODY_MAX = 10000");
  });
});

describe("textLength", () => {
  it("counts code points, not UTF-16 units or bytes, as the server does", () => {
    expect(textLength("a".repeat(120))).toBe(120);
    expect(textLength("я".repeat(120))).toBe(120); // 240 bytes
    expect(textLength(EMOJI.repeat(120))).toBe(120); // 240 UTF-16 units, 480 bytes
    expect(EMOJI.repeat(120).length, "the naive .length would refuse a legal name").toBe(240);
  });
});

describe("the sentences", () => {
  it("is D2's refusal with a capital first letter", () => {
    expect(overLimitSentence("name", NAME_MAX)).toBe("Name must be at most 120 characters");
    expect(overLimitSentence("title", TITLE_MAX)).toBe("Title must be at most 200 characters");
    expect(overLimitSentence("body", BODY_MAX)).toBe("Body must be at most 10000 characters");
  });

  it("is §8's old-value hint, worded per field", () => {
    expect(oldLongHint("name", NAME_MAX)).toBe("This name is longer than 120 characters. Shorten it to change it.");
    expect(oldLongHint("title", NAME_MAX)).toBe("This title is longer than 120 characters. Shorten it to change it.");
  });
});

describe("boundState (D3)", () => {
  const long = "x".repeat(NAME_MAX + 5);

  it("accepts a value within the limit, an emoji name of exactly the limit included (rule 1)", () => {
    expect(boundState(EMOJI.repeat(NAME_MAX), NAME_MAX)).toBe("ok");
    expect(boundState("short", NAME_MAX, long), "a shortened old long name").toBe("ok");
  });

  it("blocks one code point over on a new value", () => {
    expect(boundState(EMOJI.repeat(NAME_MAX + 1), NAME_MAX)).toBe("blocked");
    expect(boundState(EMOJI.repeat(NAME_MAX + 1), NAME_MAX, null)).toBe("blocked");
  });

  it("allows an old over-long value sent back as loaded, also with other white space at its ends (rule 2)", () => {
    expect(boundState(long, NAME_MAX, long)).toBe("allowed-old-long");
    expect(boundState(`  ${long} `, NAME_MAX, long)).toBe("allowed-old-long");
    expect(boundState(long, NAME_MAX, ` ${long}  `)).toBe("allowed-old-long");
  });

  it("blocks an old over-long value changed to another over-long one (rule 3)", () => {
    expect(boundState(`${long}y`, NAME_MAX, long)).toBe("blocked");
  });

  it("blocks a short stored value sent back padded past the limit (rule 3)", () => {
    const short = "api";
    const padded = `${short}${" ".repeat(NAME_MAX)}`;
    expect(boundState(padded, NAME_MAX, short)).toBe("blocked");
  });

  it("does not take a stored value long only by its outer spaces for an old long name", () => {
    const body = "x".repeat(NAME_MAX - 1);
    const stored = `  ${body}  `; // over the limit as stored, within it trimmed
    expect(boundState(body, NAME_MAX, stored), "sent trimmed: a value within the limit").toBe("ok");
  });
});

describe("checkBound", () => {
  it("gives the sentence when blocked and the hint when an old long name is kept", () => {
    const long = "x".repeat(NAME_MAX + 1);
    expect(checkBound("name", NAME_MAX, long)).toEqual({ state: "blocked", error: "Name must be at most 120 characters", hint: "" });
    expect(checkBound("name", NAME_MAX, long, long)).toEqual({
      state: "allowed-old-long",
      error: "",
      hint: "This name is longer than 120 characters. Shorten it to change it.",
    });
    expect(checkBound("title", NAME_MAX, "ok", long)).toEqual({ state: "ok", error: "", hint: "" });
  });
});
