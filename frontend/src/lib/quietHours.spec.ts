import { describe, expect, it } from "vitest";

import {
  QUIET_HOURS_NO_ANSWER,
  crossesMidnight,
  quietHoursRefusal,
  quietHoursSaveError,
  quietWindowLabel,
  timeZoneChoices,
} from "@/lib/quietHours";

// FR-041c §6.4, mock c 2m–2q. Arithmetic on the two typed wall-clock values only: nothing here reads
// a clock. The SPA refuses what it can foresee before sending (spec revision 15), by the server's own
// rule; what it cannot — a zone the server cannot load — is the server's sentence (2q).

describe("crossesMidnight — 2n", () => {
  it("is true when Until is earlier than From, and never reorders or refuses", () => {
    expect(crossesMidnight("23:00", "07:00")).toBe(true);
    expect(crossesMidnight("00:30", "06:30")).toBe(false);
    expect(crossesMidnight("07:00", "07:00"), "start = end is refused on Save, not by the hint").toBe(false);
    expect(crossesMidnight("09:00", "08:30")).toBe(true);
  });
  it("is false while either value is not a time yet", () => {
    expect(crossesMidnight("23:00", "")).toBe(false);
    expect(crossesMidnight("23", "07:00")).toBe(false);
    expect(crossesMidnight("25:00", "07:00")).toBe(false);
    expect(crossesMidnight("9:00", "8:30"), "one-digit hours are refused by the server, so no hint").toBe(false);
    expect(crossesMidnight("23:00", "7:00")).toBe(false);
  });
});

describe("quietWindowLabel — 2o", () => {
  it("prints the window as saved, with “the next morning” when it crosses midnight", () => {
    expect(quietWindowLabel({ start: "23:00", end: "07:00" })).toBe("23:00 – 07:00 the next morning");
    expect(quietWindowLabel({ start: "00:30", end: "06:30" })).toBe("00:30 – 06:30");
  });
});

describe("timeZoneChoices — 2m", () => {
  it("lists the IANA names this browser knows, sorted, with UTC", () => {
    const z = timeZoneChoices();
    expect(z).toContain("UTC");
    expect(z).toContain("Europe/Berlin");
    expect([...z].sort((a, b) => a.localeCompare(b))).toEqual(z);
    expect(new Set(z).size).toBe(z.length);
  });
  it("keeps a stored or browser zone the list lacks, so the select can show it", () => {
    expect(timeZoneChoices("Mars/Olympus_Mons", null, undefined, "")).toContain("Mars/Olympus_Mons");
  });
});

describe("quietHoursSaveError — 2q", () => {
  it("is “Not saved:” and the server's sentence for a 400", () => {
    expect(quietHoursSaveError({ error: "quiet_hours.start and quiet_hours.end must differ" })).toBe(
      "Not saved: quiet_hours.start and quiet_hours.end must differ",
    );
    expect(quietHoursSaveError({ error: "quiet_hours.tz must be an IANA time zone name such as Europe/Berlin" })).toBe(
      "Not saved: quiet_hours.tz must be an IANA time zone name such as Europe/Berlin",
    );
  });
  it("is the SPA's own line only when the answer carries no sentence (5xx, no answer)", () => {
    expect(quietHoursSaveError(undefined)).toBe(QUIET_HOURS_NO_ANSWER);
    expect(quietHoursSaveError({})).toBe("Not saved: the server did not answer. Your quiet hours are unchanged.");
  });
});

describe("quietHoursRefusal — 2q, refused before sending (spec revision 15)", () => {
  const zones = ["Europe/Berlin", "UTC"];
  const q = (over: Partial<{ tz: string; start: string; end: string }> = {}) => ({ tz: "Europe/Berlin", start: "23:00", end: "07:00", ...over });

  it("a window the server accepts is not refused", () => {
    expect(quietHoursRefusal(q(), zones)).toBeNull();
    expect(quietHoursRefusal(q({ start: "00:00", end: "23:59" }), zones)).toBeNull();
    expect(quietHoursRefusal(q({ start: " 09:00 ", end: "17:30" }), zones), "judged as sent: trimmed").toBeNull();
  });
  it("start = end, in the mock's words", () => {
    expect(quietHoursRefusal(q({ start: "07:00", end: "07:00" }), zones)).toBe("Not saved: quiet hours cannot start and end at the same time.");
  });
  it("a time outside the server's ^([01][0-9]|2[0-3]):[0-5][0-9]$, From first", () => {
    for (const bad of ["", "7:00", "07:0", "24:00", "23:60", "2300", "07:00:00", "ab:cd", "-1:00"]) {
      expect(quietHoursRefusal(q({ start: bad }), zones), bad).toBe("Not saved: “From” must be a time from 00:00 to 23:59, written HH:MM.");
      expect(quietHoursRefusal(q({ end: bad }), zones), bad).toBe("Not saved: “Until” must be a time from 00:00 to 23:59, written HH:MM.");
    }
    expect(quietHoursRefusal(q({ start: "x", end: "y" }), zones)).toBe("Not saved: “From” must be a time from 00:00 to 23:59, written HH:MM.");
  });
  it("an empty zone, or one outside the browser's list, before the times", () => {
    expect(quietHoursRefusal(q({ tz: "", start: "07:00", end: "07:00" }), zones)).toBe("Not saved: choose a time zone for your quiet hours.");
    expect(quietHoursRefusal({ tz: undefined, start: "23:00", end: "07:00" }, zones)).toBe("Not saved: choose a time zone for your quiet hours.");
    expect(quietHoursRefusal(q({ tz: "Mars/Olympus_Mons" }), zones)).toBe(
      "Not saved: this browser does not know the time zone Mars/Olympus_Mons. Choose one from the list.",
    );
    expect(quietHoursRefusal(q({ tz: "Europe/Berlin; DROP" }), [...zones, "Europe/Berlin; DROP"]), "not of the server's shape").toBe(
      "Not saved: this browser does not know the time zone Europe/Berlin; DROP. Choose one from the list.",
    );
  });
});
