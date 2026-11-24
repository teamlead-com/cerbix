import { describe, expect, it } from "vitest";

import {
  PROJECT_TEST_NOTE,
  STORM_LIMIT_INVALID,
  STORM_LIMIT_NOT_SAVED,
  adminPill,
  editorPill,
  effectiveStatusLine,
  groupServices,
  instanceOn,
  instanceProviderText,
  isMessagingService,
  parseStormLimit,
  projectTestState,
  removalUsedText,
  saveCause,
  stormFromView,
  stormLimitError,
  unroutableWords,
  warningsSuffix,
} from "./projectTelephony";

// FR-041c §6.5, mock §10: the words of Project → Telephony come from the server's read — `effective`
// for an editor, `own` for an admin, `/me` for the instance's switch where `effective` cannot tell —
// and the instance's switch is the master switch.

type Eff = Parameters<typeof editorPill>[0];
const eff = (over: Partial<Eff> = {}): Eff => ({
  enabled: true,
  can_call: true,
  inbound_state: "active",
  own_block: false,
  encryption_key_configured: true,
  ...over,
});
// eslint-disable-next-line @typescript-eslint/no-explicit-any
const own = (over: Record<string, unknown> = {}): any => ({
  encryption_key_configured: true,
  enabled: true,
  provider: "twilio",
  twilio: { account_sid: "AC" + "0142", auth_token_set: true, from: "+15550142" },
  generic_http: {},
  voice_language: "en-US",
  sms_encoding: "transliterate",
  sms_max_segments: 2,
  storm: { per_incident_per_hour: 5, per_number_per_hour: 20 },
  quota_sms_segments: null,
  quota_call_minutes: null,
  inbound: { state: "active", sms_url: null, gather_url: null, status_url: null },
  ...over,
});
const c = (used: number, limit: number | null, warned: 80 | 100 | null = null) => ({ used, limit, warned });

describe("stormFromView — §6.5: an empty storm limit of a block is the instance's", () => {
  it("opens a limit the block leaves empty (0, missing, no storm at all) as an empty field — not 5 or 20", () => {
    expect(stormFromView(null)).toEqual({ per_incident_per_hour: "", per_number_per_hour: "" });
    expect(stormFromView(undefined)).toEqual({ per_incident_per_hour: "", per_number_per_hour: "" });
    expect(stormFromView({})).toEqual({ per_incident_per_hour: "", per_number_per_hour: "" });
    expect(stormFromView({ per_incident_per_hour: 0, per_number_per_hour: 0 })).toEqual({ per_incident_per_hour: "", per_number_per_hour: "" });
  });
  it("opens a stored limit as its number, each on its own", () => {
    expect(stormFromView({ per_incident_per_hour: 7, per_number_per_hour: 0 })).toEqual({ per_incident_per_hour: "7", per_number_per_hour: "" });
    expect(stormFromView({ per_incident_per_hour: 3, per_number_per_hour: 9 })).toEqual({ per_incident_per_hour: "3", per_number_per_hour: "9" });
    // the old defaults are stored values like any other, not a sign of "empty"
    expect(stormFromView({ per_incident_per_hour: 5, per_number_per_hour: 20 })).toEqual({ per_incident_per_hour: "5", per_number_per_hour: "20" });
  });
});

describe("parseStormLimit — empty is 0 (the instance's), a whole number from 1 is itself", () => {
  it("empty or blanks is 0", () => {
    expect(parseStormLimit("")).toEqual({ ok: true, value: 0 });
    expect(parseStormLimit("   ")).toEqual({ ok: true, value: 0 });
    expect(parseStormLimit(null)).toEqual({ ok: true, value: 0 });
    expect(stormLimitError("")).toBe("");
  });
  it("a whole number from 1", () => {
    expect(parseStormLimit("1")).toEqual({ ok: true, value: 1 });
    expect(parseStormLimit(" 7 ")).toEqual({ ok: true, value: 7 });
    expect(parseStormLimit("250")).toEqual({ ok: true, value: 250 });
  });
  it("refuses 0, negatives, fractions, words and numbers past what a request can carry — never as “empty”", () => {
    for (const bad of ["0", "00", "-1", "2.5", "1e3", "ten", "+5", "1,000", "1234567890123456"]) {
      expect(parseStormLimit(bad), bad).toEqual({ ok: false });
      expect(stormLimitError(bad), bad).toBe(STORM_LIMIT_INVALID);
    }
  });
  it("the words under the field and under Save", () => {
    expect(STORM_LIMIT_INVALID).toBe("A storm limit is a whole number from 1. Leave it empty for the instance's limit.");
    expect(STORM_LIMIT_NOT_SAVED).toBe("Not saved: a storm limit is a whole number from 1; leave it empty for the instance's limit.");
  });
});

describe("instanceOn — the master switch", () => {
  it("without a block, effective is the instance's", () => {
    expect(instanceOn({ own: null, effective: eff({ enabled: true }) }, false)).toBe(true);
    expect(instanceOn({ own: null, effective: eff({ enabled: false }) }, true)).toBe(false);
  });
  it("with a block switched on, effective.enabled is the instance's switch", () => {
    expect(instanceOn({ own: own({ enabled: true }), effective: eff({ enabled: false, own_block: true }) }, true)).toBe(false);
    expect(instanceOn({ own: own({ enabled: true }), effective: eff({ enabled: true, own_block: true }) }, false)).toBe(true);
  });
  it("with a block switched off, /me says", () => {
    expect(instanceOn({ own: own({ enabled: false }), effective: eff({ enabled: false, own_block: true }) }, true)).toBe(true);
    expect(instanceOn({ own: own({ enabled: false }), effective: eff({ enabled: false, own_block: true }) }, false)).toBe(false);
  });
});

describe("adminPill", () => {
  const o = { formOpen: false, meTelephonyEnabled: true };
  it("10a / 10a-2: the instance's provider, on or off", () => {
    expect(adminPill({ own: null, effective: eff() }, o)).toEqual({ text: "On · instance's provider", on: true });
    expect(adminPill({ own: null, effective: eff({ enabled: false }) }, o)).toEqual({ text: "Off · instance's provider", on: false });
  });
  it("10c / 10h: a first block's form is not saved", () => {
    expect(adminPill({ own: null, effective: eff() }, { ...o, formOpen: true })).toEqual({ text: "Not saved", on: false });
  });
  it("10d: on, with the block's provider", () => {
    const e = eff({ own_block: true });
    expect(adminPill({ own: own(), effective: e }, o)).toEqual({ text: "On · Twilio · this project's account", on: true });
    expect(adminPill({ own: own({ provider: "generic_http" }), effective: e }, o).text).toBe("On · Generic HTTP · this project's account");
  });
  it("10e: off here; 10f: on here, off for the instance", () => {
    expect(adminPill({ own: own({ enabled: false }), effective: eff({ enabled: false, own_block: true }) }, o)).toEqual({ text: "Off · this project", on: false });
    expect(adminPill({ own: own(), effective: eff({ enabled: false, own_block: true }) }, o)).toEqual({ text: "On here · off for the instance", on: false });
  });
});

describe("editor's pill and status line (10b)", () => {
  it("names whose account, never the provider", () => {
    expect(editorPill(eff())).toEqual({ text: "On · instance's provider", on: true });
    expect(editorPill(eff({ own_block: true }))).toEqual({ text: "On · this project's account", on: true });
    expect(editorPill(eff({ enabled: false }))).toEqual({ text: "Off · instance's provider", on: false });
  });
  it("says whether calls can be placed and whether replies are active", () => {
    expect(effectiveStatusLine(eff())).toBe("calls can be placed · replies active");
    expect(effectiveStatusLine(eff({ can_call: false, inbound_state: "unsupported_by_provider" }))).toBe("SMS only · no replies");
    expect(effectiveStatusLine(eff({ inbound_state: "no_public_url" }))).toBe("calls can be placed · no replies without a public URL");
    expect(effectiveStatusLine(eff({ enabled: false, can_call: false, inbound_state: "telephony_disabled" }))).toBe("nothing is texted or called");
  });
});

describe("instanceProviderText (10a, 10a-3)", () => {
  it("says calls can be placed only when they can, and nothing while the instance is off", () => {
    expect(instanceProviderText(eff())).toBe(
      "This project's SMS and calls go through the instance's provider account, set up by a global admin. Phone alerts are on for the instance, and calls can be placed. You can give this project its own provider account instead: its own credentials and sender, and its own monthly limits.",
    );
    expect(instanceProviderText(eff({ can_call: false }))).not.toContain("calls can be placed");
    expect(instanceProviderText(eff({ enabled: false }))).toBeNull();
  });
});

describe("projectTestState (10i) — in the order of the mock's table", () => {
  const base = { sending: false, verified: true, instanceOn: true, dirty: false, ownEnabled: true };
  it("each state and its precedence", () => {
    expect(projectTestState(base)).toBe("ready");
    expect(projectTestState({ ...base, sending: true, verified: false })).toBe("sending");
    expect(projectTestState({ ...base, verified: false, instanceOn: false })).toBe("no_number");
    expect(projectTestState({ ...base, instanceOn: false, dirty: true })).toBe("instance_off");
    expect(projectTestState({ ...base, dirty: true, ownEnabled: false })).toBe("unsaved");
    expect(projectTestState({ ...base, ownEnabled: false })).toBe("project_off");
  });
  it("words of the mock", () => {
    expect(PROJECT_TEST_NOTE.ready).toBe(
      "Sends a fixed text to your own verified number through this project's account, with its saved settings. It counts one segment against this project's SMS limit.",
    );
    expect(PROJECT_TEST_NOTE.instance_off).toBe("Phone alerts are off for the instance; nothing is sent through this project's account until they are on.");
    expect(PROJECT_TEST_NOTE.project_off).toBe("Turn this project's phone alerts on and save to send a test.");
  });
});

describe("saveCause (10g-1)", () => {
  const MG = "MG" + "ab12".repeat(8);
  it("switching off dominates; a first block saved off while the instance is on is switching off", () => {
    expect(saveCause({ own: own(), instanceEnabled: false }, { enabled: false, provider: "generic_http", twilioFrom: "" })).toBe("off");
    expect(saveCause({ own: null, instanceEnabled: true }, { enabled: false, provider: "twilio", twilioFrom: "" })).toBe("off");
    expect(saveCause({ own: null, instanceEnabled: false }, { enabled: false, provider: "twilio", twilioFrom: "" })).toBe("other");
  });
  it("a switch to the gateway, or to a Messaging Service", () => {
    expect(saveCause({ own: own(), instanceEnabled: true }, { enabled: true, provider: "generic_http", twilioFrom: "" })).toBe("gateway");
    expect(isMessagingService(MG)).toBe(true);
    expect(saveCause({ own: own(), instanceEnabled: true }, { enabled: true, provider: "twilio", twilioFrom: MG })).toBe("messaging");
    expect(saveCause({ own: own({ twilio: { from: MG } }), instanceEnabled: true }, { enabled: true, provider: "twilio", twilioFrom: MG })).toBe("other");
  });
});

describe("unroutableWords", () => {
  it("10g-1: the gateway's card, counted for this project", () => {
    const w = unroutableWords("save", "gateway", 1, "ignored");
    expect(w.head).toBe("Not saved yet — 1 service of this project would be left with no route.");
    expect(w.text).toBe(
      "The generic HTTP gateway cannot place calls: this project's Voice call channels stay, but they would not be called; one that names a fallback channel sends its alerts there and stays a route, one without stops counting as a route. SMS channels are not affected.",
    );
    expect([w.confirm, w.keep, w.danger]).toEqual(["Switch anyway", "Keep Twilio", false]);
  });
  it("10g-2: the removal's card", () => {
    const w = unroutableWords("remove", "other", 3, "");
    expect(w.head).toBe("Not removed yet — 3 services of this project would be left with no route.");
    expect([w.confirm, w.keep, w.danger]).toEqual(["Remove anyway", "Keep this project's provider", true]);
  });
  it("a Messaging Service on a first block offers Cancel: there is no stored From to keep", () => {
    expect(unroutableWords("save", "messaging", 1, "").keep).toBe("Keep the From number");
    expect(unroutableWords("save", "messaging", 1, "", true).keep).toBe("Cancel");
  });
  it("a cause the form cannot tell reads the server's sentence", () => {
    expect(unroutableWords("save", "other", 2, "the server's words").head).toBe("the server's words");
    expect(unroutableWords("save", "off", 2, "").confirm).toBe("Turn off anyway");
  });
});

describe("groupServices", () => {
  it("keeps the server's order, in runs of one project", () => {
    const s = (project: string, slug: string) => ({ project, service: slug, slug });
    expect(groupServices([s("prod", "a"), s("prod", "b"), s("staging", "c")]).map((g) => [g.project, g.services.length])).toEqual([
      ["prod", 2],
      ["staging", 1],
    ]);
  });
});

describe("removalUsedText and warningsSuffix", () => {
  it("(41 SMS segments so far) from the usage read; nothing while unknown", () => {
    expect(removalUsedText({ sms_segments: c(41, 200) })).toBe("(41 SMS segments so far)");
    expect(removalUsedText({ sms_segments: c(1, null) })).toBe("(1 SMS segment so far)");
    expect(removalUsedText({ sms_segments: c(1200, null) })).toBe("(1,200 SMS segments so far)");
    expect(removalUsedText(null)).toBe("");
  });
  it("names the project's admins only once a warning was mailed (10j-1)", () => {
    expect(warningsSuffix({ sms_segments: c(172, 200, 80), call_minutes: c(6, null) })).toBe(", to this project's admins");
    expect(warningsSuffix({ sms_segments: c(41, 200), call_minutes: c(6, null) })).toBe("");
    expect(warningsSuffix(null)).toBe("");
  });
});
