import { describe, expect, it } from "vitest";

import {
  QUOTA_LIMIT_INVALID,
  parseQuotaLimit,
  quotaBarPercent,
  quotaBelowUseHint,
  quotaCompactText,
  quotaCountParts,
  quotaCountText,
  quotaLimitError,
  quotaLimitLine,
  quotaLimitText,
  quotaMinutesHint,
  quotaMonthLabel,
  quotaNumber,
  quotaRefusal,
  quotaResetLabel,
  quotaSpentKinds,
  quotaTone,
  quotaWarnings,
} from "./phoneQuota";

// FR-041c §4.1, §6.1, mock 1o–1u and 10j: the read-out's words come from the server's numbers only,
// a count is never capped, the month is UTC, and a limit field never turns text it cannot read into
// "no limit".

const c = (used: number, limit: number | null, warned: 80 | 100 | null = null) => ({ used, limit, warned });
const usage = (sms: ReturnType<typeof c>, min: ReturnType<typeof c>) => ({
  month: "2026-11",
  resets_at: "2026-12-01T00:00:00Z",
  sms_segments: sms,
  call_minutes: min,
});

describe("numbers", () => {
  it("groups thousands as the mock prints them", () => {
    expect(quotaNumber(0)).toBe("0");
    expect(quotaNumber(412)).toBe("412");
    expect(quotaNumber(1000)).toBe("1,000");
    expect(quotaNumber(1_000_000_000)).toBe("1,000,000,000");
  });
});

describe("a counter's tone and bar", () => {
  it("is dashed (none) without a limit, whatever the use (1s)", () => {
    expect(quotaTone(c(412, null))).toBe("none");
    expect(quotaBarPercent(c(412, null))).toBeNull();
    expect(quotaTone(c(0, null))).toBe("none");
  });
  it("is the accent under 80 % (1o)", () => {
    expect(quotaTone(c(412, 1000))).toBe("ok");
    expect(quotaBarPercent(c(412, 1000))).toBe(41.2);
    expect(quotaTone(c(799, 1000))).toBe("ok");
    expect(quotaBarPercent(c(0, 1000))).toBe(0);
  });
  it("turns degraded at exactly 80 % (1p)", () => {
    expect(quotaTone(c(800, 1000))).toBe("warn");
    expect(quotaTone(c(830, 1000))).toBe("warn");
    expect(quotaBarPercent(c(830, 1000))).toBe(83);
    expect(quotaTone(c(999, 1000))).toBe("warn");
  });
  it("is down and full at and over the limit (1q)", () => {
    expect(quotaTone(c(1000, 1000))).toBe("spent");
    expect(quotaBarPercent(c(1000, 1000))).toBe(100);
    expect(quotaTone(c(112, 100))).toBe("spent");
    expect(quotaBarPercent(c(112, 100))).toBe(100);
  });
  it("judges the hue by the numbers, not by the warning mailed", () => {
    // A raised limit clears `warned` (§6.1); a stale 100 does not paint a bar with room red.
    expect(quotaTone(c(100, 1000, 100))).toBe("ok");
    expect(quotaTone(c(900, 1000, null))).toBe("warn");
  });
});

describe("the count beside a bar", () => {
  it("says of, limit reached, over the limit, or used · no limit — never capped", () => {
    expect(quotaCountText(c(412, 1000))).toBe("412 of 1,000");
    expect(quotaCountText(c(1000, 1000))).toBe("1,000 of 1,000 · limit reached");
    expect(quotaCountText(c(112, 100))).toBe("112 of 100 · over the limit");
    expect(quotaCountText(c(412, 300))).toBe("412 of 300 · over the limit");
    expect(quotaCountText(c(412, null))).toBe("412 used · no limit");
    expect(quotaCountText(c(0, null))).toBe("0 used · no limit");
    expect(quotaCountParts(c(830, 1000))).toEqual({ used: "830", rest: " of 1,000" });
  });
  it("is compact in the own-provider table", () => {
    expect(quotaCompactText(c(500, 500))).toBe("500 of 500");
    expect(quotaCompactText(c(63, 60))).toBe("63 of 60");
    expect(quotaCompactText(c(12, null))).toBe("12 used · no limit");
  });
});

describe("the line under a kind's label", () => {
  it("names the scope and the limit (1o, 1s)", () => {
    expect(quotaLimitLine(c(1, 1000), "this instance")).toBe("this instance · limit 1,000");
    expect(quotaLimitLine(c(1, null), "this instance")).toBe("this instance · no limit");
  });
  it("adds who set a limit, and nothing to no limit (10a, 10b)", () => {
    const note = "set for each project by the instance's administrator";
    expect(quotaLimitLine(c(41, 200), "", note)).toBe(`limit 200 · ${note}`);
    expect(quotaLimitLine(c(6, null), "", note)).toBe("no limit");
    expect(quotaLimitLine(c(41, 200))).toBe("limit 200");
  });
});

describe("the month, in UTC", () => {
  it("names the month from the server's key and the reset from its instant", () => {
    expect(quotaMonthLabel("2026-11")).toBe("November 2026");
    expect(quotaMonthLabel("garbage")).toBe("—");
    expect(quotaResetLabel("2026-12-01T00:00:00Z")).toBe("1 December, 00:00 UTC");
  });
});

describe("the warnings in the footer", () => {
  it("says none, a kind's 80 %, or both at 100 % (1o, 1p, 1q)", () => {
    expect(quotaWarnings(usage(c(412, 1000), c(37, 120)))).toEqual({ label: "warnings this month", value: "none" });
    expect(quotaWarnings(usage(c(830, 1000, 80), c(54, 120)))).toEqual({ label: "warnings this month", value: "SMS 80 %" });
    expect(quotaWarnings(usage(c(1000, 1000, 100), c(112, 100, 100)))).toEqual({
      label: "warnings this month",
      value: "SMS 100 %, minutes 100 %",
    });
    expect(quotaWarnings(usage(c(1, 10), c(9, 10, 80)))).toEqual({ label: "warnings this month", value: "minutes 80 %" });
  });
  it("says none without a limit when neither kind has one (1s)", () => {
    expect(quotaWarnings(usage(c(412, null), c(37, null)))).toEqual({ label: "warnings", value: "none without a limit" });
    expect(quotaWarnings(usage(c(412, null), c(37, 120)))).toEqual({ label: "warnings this month", value: "none" });
  });
});

describe("the refuse box", () => {
  it("is absent while nothing is spent, a lowered-but-unreached or no limit included", () => {
    expect(quotaRefusal(usage(c(999, 1000), c(0, null)), "instance")).toBeNull();
    expect(quotaSpentKinds(usage(c(999, 1000), c(0, null)))).toEqual([]);
  });
  it("speaks of limits when both kinds are spent (1q)", () => {
    const r = quotaRefusal(usage(c(1000, 1000), c(112, 100)), "instance");
    expect(r?.lead).toBe("Monthly limits reached.");
    expect(r?.rest).toBe(
      "Until 1 December, 00:00 UTC or a higher limit, nothing is texted or called through this instance's provider — alerts, codes for people's own numbers and the test SMS alike. Each alert that would have been phoned is recorded as “Quota spent” and goes to its channel's fallback, if it has one. A reply to an SMS that arrives on this instance's address is not sent either; the acknowledgement or snooze it would have confirmed is still made.",
    );
  });
  it("names only the kind that is spent", () => {
    const sms = quotaRefusal(usage(c(412, 300), c(1, 100)), "instance");
    expect(sms?.lead).toBe("Monthly SMS limit reached.");
    expect(sms?.rest).toContain("nothing is texted through this instance's provider");
    const min = quotaRefusal(usage(c(1, 300), c(100, 100)), "instance");
    expect(min?.lead).toBe("Monthly call-minute limit reached.");
    expect(min?.rest).toContain("nothing is called through this instance's provider — alerts and codes spoken by a call alike.");
    expect(min?.rest).not.toContain("reply");
  });
  it("speaks for the project on a project's read (10j-2)", () => {
    const r = quotaRefusal(usage(c(500, 500), c(63, 60)), "project");
    expect(r?.lead).toBe("This project's monthly limits are reached.");
    expect(r?.rest).toBe(
      "Until 1 December, 00:00 UTC or a higher limit, nothing is texted or called for this project; each alert is recorded as “Quota spent” and goes to its channel's fallback, if it has one. Other projects are not affected.",
    );
    expect(quotaRefusal(usage(c(500, 500), c(1, 60)), "project")?.lead).toBe("This project's monthly SMS limit is reached.");
  });
});

describe("a limit field's text", () => {
  it("reads empty as no limit and a whole number from 1 to 1,000,000,000 as itself", () => {
    expect(parseQuotaLimit("")).toEqual({ ok: true, value: null });
    expect(parseQuotaLimit("   ")).toEqual({ ok: true, value: null });
    expect(parseQuotaLimit("1")).toEqual({ ok: true, value: 1 });
    expect(parseQuotaLimit(" 1000 ")).toEqual({ ok: true, value: 1000 });
    expect(parseQuotaLimit("1,000")).toEqual({ ok: true, value: 1000 });
    expect(parseQuotaLimit("1 000 000")).toEqual({ ok: true, value: 1_000_000 });
    expect(parseQuotaLimit("1000000000")).toEqual({ ok: true, value: 1_000_000_000 });
  });
  it("refuses 0, a negative, a fraction, a word and anything above the maximum (1t-1)", () => {
    for (const t of ["0", "00", "-5", "2.5", "ten", "1e3", "1000000001", "99999999999", "1,00", "+5", "0x10"]) {
      expect(parseQuotaLimit(t), t).toEqual({ ok: false });
      expect(quotaLimitError(t), t).toBe(QUOTA_LIMIT_INVALID);
    }
    expect(quotaLimitError("")).toBe("");
    expect(quotaLimitError("120")).toBe("");
  });
  it("shows a stored null as the empty field", () => {
    expect(quotaLimitText(null)).toBe("");
    expect(quotaLimitText(undefined)).toBe("");
    expect(quotaLimitText(1000)).toBe("1000");
  });
});

describe("a limit typed below this month's use (1r)", () => {
  const resets = "2026-12-01T00:00:00Z";
  it("warns from the typed value and the last read", () => {
    expect(quotaBelowUseHint("sms_segments", "300", 412, resets, "instance")).toBe(
      "Below this month's use (412 segments): SMS on this instance's provider stops as soon as you save, until 1 December, 00:00 UTC.",
    );
    expect(quotaBelowUseHint("call_minutes", "30", 37, resets, "instance")).toBe(
      "Below this month's use (37 minutes): calls on this instance's provider stop as soon as you save, until 1 December, 00:00 UTC.",
    );
    expect(quotaBelowUseHint("sms_segments", "10", 41, resets, "project")).toBe(
      "Below this month's use (41 segments): SMS for this project stops as soon as you save, until 1 December, 00:00 UTC.",
    );
  });
  it("says nothing for the limit already stored, and speaks for a new one below the use", () => {
    // 112 of 100 minutes after §6.1's unconditional adjustment, or right after saving 100.
    expect(quotaBelowUseHint("call_minutes", "100", 112, resets, "instance", 100)).toBe("");
    expect(quotaBelowUseHint("call_minutes", "90", 112, resets, "instance", 100)).toBe(
      "Below this month's use (112 minutes): calls on this instance's provider stop as soon as you save, until 1 December, 00:00 UTC.",
    );
    // a stored "no limit" and a typed limit below the use: a new limit
    expect(quotaBelowUseHint("sms_segments", "300", 412, resets, "instance", null)).not.toBe("");
    // left out: the typed value alone decides (backward compatible)
    expect(quotaBelowUseHint("call_minutes", "100", 112, resets, "instance")).not.toBe("");
  });
  it("says nothing while the use is unknown, at or above the use, without a limit, or for a bad text", () => {
    expect(quotaBelowUseHint("sms_segments", "300", null, resets, "instance")).toBe("");
    expect(quotaBelowUseHint("sms_segments", "300", undefined, resets, "instance")).toBe("");
    expect(quotaBelowUseHint("sms_segments", "412", 412, resets, "instance")).toBe("");
    expect(quotaBelowUseHint("sms_segments", "1000", 412, resets, "instance")).toBe("");
    expect(quotaBelowUseHint("sms_segments", "", 412, resets, "instance")).toBe("");
    expect(quotaBelowUseHint("sms_segments", "0", 412, resets, "instance")).toBe("");
  });
});

describe("the call-minute hint by inbound state (1o′)", () => {
  it("has one sentence per state and none without one", () => {
    expect(quotaMinutesHint("active")).toMatch(/^A call reserves one minute when it is placed;/);
    expect(quotaMinutesHint("no_public_url")).toBe(
      "Every call counts one minute, answered or not and however long it lasted: without a Public base URL on this card the provider cannot report a call's length to cerbix.",
    );
    expect(quotaMinutesHint("no_public_url", "project")).toContain("without the instance's Public base URL");
    expect(quotaMinutesHint("unsupported_by_provider")).toBe(
      "A generic HTTP gateway places no calls. The limit is kept, and counts nothing while this provider is in use.",
    );
    expect(quotaMinutesHint("telephony_disabled")).toBe("Phone alerts are off: nothing is texted or called, and nothing is counted.");
    expect(quotaMinutesHint(undefined)).toBe("");
  });
});
