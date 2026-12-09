import { describe, expect, it } from "vitest";

import {
  type RouteChip,
  ALERT_KIND_LABEL,
  CHANNEL_TYPE_LABEL,
  DELIVERABLE_REASONS,
  DELIVERY_REASONS,
  DELIVERY_TONE_CLASS,
  NOTE_LABEL,
  PHONE_NOTES,
  QUIET_HOURS_BROKEN_TEXT,
  TRANSPORT_CLASS_LABEL,
  VOICE_LANGUAGES,
  alertKindLabel,
  alertSummary,
  canHoldPhoneChannel,
  channelRecipientLabel,
  codeAnswer,
  CODE_SEND_LIMITED,
  deliveryDetail,
  deliveryNotes,
  deliveryReasonLabel,
  deliveryReasonTone,
  deliverySecondLine,
  isPhoneChannel,
  kindLabel,
  normalizeIncidentRef,
  parseHeaderLines,
  phoneErrorMessage,
  phoneErrorReason,
  routeChip,
  sendRefusalMessage,
  shortProviderRef,
  testSmsMessage,
  type PhoneDelivery,
  type PhoneDeliveryReason,
  type RouteChannel,
} from "@/lib/phone";
import {
  CALLBACK_TONE_CLASS,
  type IncidentSnooze,
  type PhoneAction,
  callDuration,
  callbackChip,
  channelDeliveryEntries,
  deliveryAck,
  incidentActivityEntries,
  pauseLength,
  retryOutcome,
  snoozeHeaderChip,
  snoozeStrip,
} from "@/lib/phone";
import { instantClockDayLabel } from "@/lib/wallclock";

// FR-041a SPA Task 1 — the vocabulary every phone surface shares (mock 1i, 3e–3g, 4a–4b, 5d), with
// the owner's rulings of spec revision 7/8 §14: a delivery row never says "timeout", "5 s" or
// "retrying"; storm_limited names the limit from notes, never its value; one label for a monitor's
// recovery; names come from recipient_display_name and a missing name reads neutrally.

function delivery(over: Partial<PhoneDelivery> = {}): PhoneDelivery {
  return {
    id: "d1",
    channel_id: "c1",
    channel_name: "SMS — Ada",
    kind: "sms",
    alert_kind: "monitor_down",
    number_masked: "+90•••••6869",
    reason: "sent",
    notes: [],
    provider_status: 201,
    provider_code: null,
    provider_ref: null,
    segments: 1,
    attempts: 1,
    created_at: "2026-11-18T14:06:58Z",
    updated_at: "2026-11-18T14:06:58Z",
    subject: null,
    service_state: null,
    escalation_step: null,
    recipient_display_name: null,
    callback_status: null,
    duration_s: null,
    retry_at: null,
    retry_of: null,
    ack: "none",
    recipient_kind: "user",
    fallback_status: null,
    fallback_channel_name: null,
    ...over,
  };
}

const FORBIDDEN = [/timeout/i, /5\s*s\b/, /retrying/i, /within/i];

describe("delivery reasons — the closed set of §4.5, parts (a), (b) and (c)", () => {
  const table: [PhoneDeliveryReason, string, string][] = [
    ["sending", "Sending", "pending"],
    ["sent", "Sent", "ok"],
    ["provider_unreachable", "Provider unreachable", "warn"],
    ["provider_rejected", "Rejected by provider", "bad"],
    ["outcome_unknown", "Outcome unknown", "warn"],
    ["not_deliverable", "Not deliverable", "config"],
    ["voice_unsupported_by_provider", "Calls not supported", "config"],
    ["telephony_disabled", "Phone alerts off", "config"],
    ["storm_limited", "Storm limit", "warn"],
    ["incident_settled", "Incident settled", "config"],
    // FR-041c, mock c 3o / 4r: a spent quota is amber with the storm limit, quiet hours grey.
    ["quota_exceeded", "Quota spent", "warn"],
    ["quiet_hours_deferred", "Quiet hours", "config"],
  ];

  // An independent copy of the closed set — Go's `phoneReasons` (internal/domain/phone.go) and the
  // schema enum of PhoneDelivery.reason; DELIVERY_REASONS is a literal tuple in phone.ts that vue-tsc
  // holds equal to the schema enum, so a reason added to openapi breaks the type-check and this test.
  const CLOSED_SET = [
    "sending",
    "sent",
    "provider_unreachable",
    "provider_rejected",
    "outcome_unknown",
    "not_deliverable",
    "voice_unsupported_by_provider",
    "telephony_disabled",
    "storm_limited",
    "incident_settled",
    "quota_exceeded",
    "quiet_hours_deferred",
  ];

  it("covers exactly the twelve reasons of the closed set (part (b) adds incident_settled, part (c) two)", () => {
    expect([...DELIVERY_REASONS].sort()).toEqual([...CLOSED_SET].sort());
    expect(table.map((r) => r[0]).sort()).toEqual([...CLOSED_SET].sort());
  });

  it.each(table)("%s has its label, tone, a tone class and a non-empty second line", (reason, label, tone) => {
    expect(deliveryReasonLabel(reason)).toBe(label);
    expect(deliveryReasonTone(reason)).toBe(tone);
    expect(DELIVERY_TONE_CLASS[deliveryReasonTone(reason)]).toBeTruthy();
    const line = deliverySecondLine(delivery({ reason, provider_status: reason === "sent" ? 201 : null }));
    expect(line).not.toBe("");
    for (const re of FORBIDDEN) expect(line, `${reason}: ${line}`).not.toMatch(re);
  });

  it("an in-flight row is dashed, a sent row green, a rejected row red", () => {
    expect(DELIVERY_TONE_CLASS.pending).toContain("border-dashed");
    expect(DELIVERY_TONE_CLASS.ok).toContain("text-up");
    expect(DELIVERY_TONE_CLASS.bad).toContain("text-down");
    expect(DELIVERY_TONE_CLASS.warn).toContain("text-degraded");
    expect(DELIVERY_TONE_CLASS.config).not.toContain("border-dashed");
  });
});

describe("deliverySecondLine — mock 4b, with revision 7/8's rulings", () => {
  it("sent: status, segments, attempts and a shortened reference", () => {
    const d = delivery({ provider_status: 201, segments: 1, attempts: 1, provider_ref: "SM3f00000000000000000000000000a91c" });
    expect(deliverySecondLine(d)).toBe("HTTP 201 · 1 segment · 1 attempt · ref SM3f…a91c");
    const parts = deliveryDetail(d).parts;
    expect(parts.map((p) => p.style)).toEqual(["mono", "plain", "plain", "mono"]);
  });

  it("plural segments and attempts", () => {
    expect(deliverySecondLine(delivery({ segments: 2, attempts: 3 }))).toBe("HTTP 201 · 2 segments · 3 attempts");
  });

  it("a voice row never shows segments", () => {
    expect(deliverySecondLine(delivery({ kind: "voice", segments: 1, attempts: 1 }))).toBe("HTTP 201 · 1 attempt");
  });

  it("a reference of 10 characters or fewer is shown whole", () => {
    expect(shortProviderRef("SM12345678")).toBe("SM12345678");
    expect(shortProviderRef("SM123456789")).toBe("SM12…6789");
  });

  it("provider_rejected: status and code; status alone without a code; a 3xx is a redirect not followed", () => {
    expect(deliverySecondLine(delivery({ reason: "provider_rejected", provider_status: 400, provider_code: "21215" }))).toBe(
      "HTTP 400 · code 21215 · 1 attempt",
    );
    expect(deliveryDetail(delivery({ reason: "provider_rejected", provider_status: 400, provider_code: "21215" })).parts[0]).toEqual({
      text: "HTTP 400 · code 21215",
      style: "mono",
    });
    expect(deliverySecondLine(delivery({ reason: "provider_rejected", provider_status: 400 }))).toBe("HTTP 400 · 1 attempt");
    expect(deliverySecondLine(delivery({ reason: "provider_rejected", provider_status: 302 }))).toBe(
      "HTTP 302 · redirect not followed · 1 attempt",
    );
  });

  it("provider_unreachable: the status and the attempts — never 'retrying' or a transport class", () => {
    const line = deliverySecondLine(delivery({ reason: "provider_unreachable", provider_status: 503, attempts: 3 }));
    expect(line).toBe("HTTP 503 · 3 attempts");
    expect(deliverySecondLine(delivery({ reason: "provider_unreachable", provider_status: null, attempts: 2 }))).toBe("2 attempts");
    expect(deliverySecondLine(delivery({ reason: "provider_unreachable", provider_status: 429, provider_code: "20429", attempts: 1 }))).toBe(
      "HTTP 429 · code 20429 · 1 attempt",
    );
  });

  it("outcome_unknown: attempts, then the fixed sentence as the why", () => {
    const det = deliveryDetail(delivery({ reason: "outcome_unknown", provider_status: null, attempts: 1 }));
    expect(det.parts.map((p) => p.text)).toEqual(["1 attempt"]);
    expect(det.why).toBe(
      "The process sending it stopped before the provider's answer was stored. It may have arrived; cerbix did not send it again, so it is not counted as delivered.",
    );
  });

  it("not_deliverable names the person from recipient_display_name, and is neutral without one", () => {
    const named = delivery({ reason: "not_deliverable", provider_status: null, attempts: 0, number_masked: null, notes: ["no_verified_number"], recipient_display_name: "Ada Park" });
    expect(deliveryDetail(named).parts).toEqual([
      { text: "no_verified_number", style: "note" },
      { text: "Ada Park had no verified number when it was sent", style: "plain" },
    ]);
    const elig = delivery({ reason: "not_deliverable", provider_status: null, attempts: 0, notes: ["recipient_not_eligible"], recipient_display_name: "Eli Moreau" });
    expect(deliverySecondLine(elig)).toBe("recipient_not_eligible · Eli Moreau could no longer open this project when it was sent");
    const anon = delivery({ reason: "not_deliverable", provider_status: null, attempts: 0, notes: ["no_verified_number"], recipient_display_name: null });
    expect(deliverySecondLine(anon)).toBe("no_verified_number · The recipient had no verified number when it was sent");
    const anonElig = delivery({ reason: "not_deliverable", provider_status: null, attempts: 0, notes: ["recipient_not_eligible"] });
    expect(deliverySecondLine(anonElig)).toBe("recipient_not_eligible · The recipient could no longer open this project when it was sent");
  });

  it("voice_unsupported_by_provider does not blame the generic HTTP gateway alone, nor say whose provider (§6.5 Words, G31)", () => {
    const line = deliverySecondLine(delivery({ reason: "voice_unsupported_by_provider", kind: "voice", provider_status: null, attempts: 0 }));
    expect(line).toBe("The provider in use cannot place calls.");
  });

  it("telephony_disabled does not say whose switch (§6.5 Words, G31)", () => {
    expect(deliverySecondLine(delivery({ reason: "telephony_disabled", provider_status: null, attempts: 0 }))).toBe(
      "Phone alerts were switched off for this project.",
    );
  });

  it("quota_exceeded names the scope from notes and the kind from the row, never a figure (mock c 3o, 4r, G45)", () => {
    const q = (kind: PhoneDelivery["kind"], notes: string[]) =>
      deliverySecondLine(delivery({ reason: "quota_exceeded", kind, provider_status: null, attempts: 0, notes }));
    expect(q("sms", ["quota_project"])).toBe("Not phoned: this project's monthly SMS quota is spent.");
    expect(q("sms", ["quota_instance"])).toBe("Not phoned: the instance's monthly SMS quota is spent.");
    expect(q("voice", ["quota_project"])).toBe("Not phoned: this project's monthly call-minute quota is spent.");
    expect(q("voice", ["quota_instance"])).toBe("Not phoned: the instance's monthly call-minute quota is spent.");
    expect(q("sms", []), "no scope note: names none rather than guess").toBe("Not phoned: the monthly SMS quota is spent.");
    for (const s of [q("sms", ["quota_project"]), q("voice", ["quota_instance"])]) expect(s).not.toMatch(/\d/);
  });

  it("quiet_hours_deferred names no window, no zone and nobody (mock c 4r, G17)", () => {
    const d = delivery({ reason: "quiet_hours_deferred", provider_status: null, attempts: 0 });
    expect(deliveryDetail(d)).toEqual({ parts: [{ text: "Not phoned: the recipient's quiet hours.", style: "plain" }], why: null });
  });

  it("quiet_hours_broken:<rule> ends the second line in words, on a call and on an SMS (mock c 4w, §6.4)", () => {
    const call = delivery({ kind: "voice", segments: 0, provider_ref: "CA9d00000000000071e0", notes: ["quiet_hours_broken:escalation_step"] });
    expect(deliverySecondLine(call)).toBe("HTTP 201 · 1 attempt · ref CA9d…71e0 · Rang through quiet hours: an escalation step.");
    const sms = delivery({ kind: "sms", notes: ["quiet_hours_broken:critical"] });
    expect(deliverySecondLine(sms)).toBe("HTTP 201 · 1 segment · 1 attempt · Rang through quiet hours: the incident is critical.");
    expect(deliveryNotes(sms), "not repeated as a chip").toEqual([]);
    expect(QUIET_HOURS_BROKEN_TEXT).toEqual({
      "quiet_hours_broken:critical": "Rang through quiet hours: the incident is critical.",
      "quiet_hours_broken:escalation_step": "Rang through quiet hours: an escalation step.",
      "quiet_hours_broken:unknown_critical":
        "Rang through quiet hours: the service lost sight of its checks and grades an outage as critical.",
    });
  });

  it("a quiet-hours rule this SPA does not know is shown raw, never dropped (P7)", () => {
    const d = delivery({ kind: "voice", notes: ["quiet_hours_broken:something_new"] });
    expect(deliveryNotes(d)).toEqual([{ code: "quiet_hours_broken:something_new", label: "" }]);
    expect(deliverySecondLine(d)).toBe("HTTP 201 · 1 attempt");
  });

  it("storm_limited names the limit from notes and never a number", () => {
    const inc = deliverySecondLine(delivery({ reason: "storm_limited", provider_status: null, attempts: 0, notes: ["storm_per_incident"] }));
    expect(inc).toBe("too many messages to this number for this incident in the last hour");
    const num = deliverySecondLine(delivery({ reason: "storm_limited", provider_status: null, attempts: 0, notes: ["storm_per_number"] }));
    expect(num).toBe("too many messages to this number in the last hour");
    for (const s of [inc, num]) expect(s).not.toMatch(/\d/);
  });

  it("sending", () => {
    expect(deliverySecondLine(delivery({ reason: "sending", provider_status: null, attempts: 1 }))).toBe("waiting for the provider's answer");
  });
});

describe("notes", () => {
  it("every link note maps to its sentence", () => {
    expect(NOTE_LABEL).toEqual({
      no_incident_ref: "sent before the incident opened — no link",
      no_public_url: "sent without a link",
      link_omitted: "link dropped to fit the message",
    });
  });

  it("deliveryNotes returns the link notes in order with their words, an unknown note raw; causes and storm limits are the second line's", () => {
    const d = delivery({ notes: ["link_omitted", "no_verified_number", "storm_per_number", "no_incident_ref", "something_new"] });
    expect(deliveryNotes(d)).toEqual([
      { code: "link_omitted", label: "link dropped to fit the message" },
      { code: "no_incident_ref", label: "sent before the incident opened — no link" },
      { code: "something_new", label: "" },
    ]);
  });

  // The closed set of notes lives only in Go (`PhoneNote*`, internal/domain/phone.go): the schema
  // types `notes` as string[]. Every one must be either a link note with words or consumed by the
  // second line of the reason that carries it — none may vanish.
  const GO_NOTES = [
    "no_incident_ref",
    "no_public_url",
    "link_omitted",
    "no_verified_number",
    "recipient_not_eligible",
    "storm_per_incident",
    "storm_per_number",
    // FR-041c: domain.PhoneNoteQuota* and PhoneNoteQuietHoursBroken(QuietHoursRule*).
    "quota_project",
    "quota_instance",
    "quiet_hours_broken:critical",
    "quiet_hours_broken:escalation_step",
    "quiet_hours_broken:unknown_critical",
  ];

  it("PHONE_NOTES is Go's closed set of notes", () => {
    expect([...PHONE_NOTES].sort()).toEqual([...GO_NOTES].sort());
  });

  it.each(GO_NOTES)("note %s is shown — as a link note, or by the second line of its reason", (note) => {
    if (Object.hasOwn(NOTE_LABEL, note)) {
      expect(deliveryNotes(delivery({ notes: [note] }))).toEqual([{ code: note, label: NOTE_LABEL[note as keyof typeof NOTE_LABEL] }]);
      return;
    }
    expect(deliveryNotes(delivery({ notes: [note] })), "consumed notes are not repeated as chips").toEqual([]);
    const reason: PhoneDeliveryReason = note.startsWith("storm_")
      ? "storm_limited"
      : note.startsWith("quota_")
        ? "quota_exceeded"
        : note.startsWith("quiet_hours_broken:")
          ? "sent"
          : "not_deliverable";
    const without = deliverySecondLine(delivery({ reason, provider_status: null, attempts: 0, notes: [] }));
    const withNote = deliverySecondLine(delivery({ reason, provider_status: null, attempts: 0, notes: [note] }));
    expect(withNote, note).not.toBe(without);
  });
});

describe("labels", () => {
  it("channel types, kinds and phone predicate", () => {
    expect(CHANNEL_TYPE_LABEL).toEqual({ sms: "SMS", voice: "Voice call" });
    expect(kindLabel("sms")).toBe("SMS");
    expect(kindLabel("voice")).toBe("Call");
    expect(isPhoneChannel("sms")).toBe(true);
    expect(isPhoneChannel("voice")).toBe(true);
    expect(isPhoneChannel("slack")).toBe(false);
    expect(isPhoneChannel(undefined)).toBe(false);
  });

  it("alert kinds: seven labels, one for a monitor's recovery, the raw string for an unknown kind", () => {
    expect(Object.keys(ALERT_KIND_LABEL).sort()).toEqual(
      ["escalation_step", "monitor_burn", "monitor_down", "monitor_recovered", "service_burn", "service_health", "service_recovered"].sort(),
    );
    expect(alertKindLabel("monitor_recovered")).toBe("Monitor recovery");
    expect(alertKindLabel("monitor_down")).toBe("Monitor down");
    expect(alertKindLabel("service_health")).toBe("Service alert");
    expect(alertKindLabel("escalation_step")).toBe("Escalation step");
    expect(alertKindLabel("service_recovered"), "a service's recovery reads as the mock's message table").toBe("Service alert");
    expect(alertKindLabel("monitor_burn")).toBe("Budget burn");
    expect(alertKindLabel("a_kind_from_the_future")).toBe("a_kind_from_the_future");
    expect(alertKindLabel("")).toBe("");
  });

  it("alertSummary composes subject, state and step", () => {
    const mon = { kind: "monitor" as const, name: "payments-api" };
    const svc = { kind: "service" as const, name: "checkout" };
    expect(alertSummary(delivery({ alert_kind: "monitor_down", subject: mon }))).toBe("Monitor down · payments-api");
    expect(alertSummary(delivery({ alert_kind: "monitor_down", subject: mon }), { withSubject: false })).toBe("Monitor down");
    expect(alertSummary(delivery({ alert_kind: "service_health", subject: svc, service_state: "down" }))).toBe("Service alert · checkout down");
    expect(alertSummary(delivery({ alert_kind: "service_health", subject: svc, service_state: "down" }), { withSubject: false })).toBe(
      "Service alert · down",
    );
    expect(alertSummary(delivery({ alert_kind: "monitor_recovered", subject: mon }))).toBe("Monitor recovery · payments-api");
    expect(alertSummary(delivery({ alert_kind: "monitor_recovered", subject: mon }), { withSubject: false })).toBe("Monitor recovery");
    expect(alertSummary(delivery({ alert_kind: "service_recovered", subject: svc, service_state: null }))).toBe(
      "Service alert · checkout recovered",
    );
    expect(alertSummary(delivery({ alert_kind: "service_recovered", subject: svc, service_state: null }), { withSubject: false })).toBe(
      "Service alert · recovered",
    );
    expect(alertSummary(delivery({ alert_kind: "service_recovered", subject: null, service_state: null }))).toBe("Service alert · recovered");
    expect(alertSummary(delivery({ alert_kind: "monitor_burn", subject: mon }))).toBe("Budget burn · payments-api");
    expect(alertSummary(delivery({ alert_kind: "escalation_step", escalation_step: 2 }))).toBe("Escalation step 2");
    expect(alertSummary(delivery({ alert_kind: "escalation_step", escalation_step: 2, subject: mon }))).toBe("Escalation step 2 · payments-api");
    expect(alertSummary(delivery({ alert_kind: "monitor_down", subject: null }))).toBe("Monitor down");
    expect(alertSummary(delivery({ alert_kind: "weird", subject: mon }))).toBe("weird · payments-api");
  });
});

describe("routeChip — mock 3e, 3e′, 3e‴", () => {
  const base: RouteChannel = {
    type: "sms",
    recipient: "user",
    recipient_user_id: "u-bo",
    recipient_display_name: "Bo Lindqvist",
    deliverable: { route: true },
  };

  it("a route, or a non-phone channel, has no chip", () => {
    expect(routeChip(base, { selfUserId: "u-ada" })).toEqual({ kind: "none" });
    expect(routeChip({ ...base, type: "slack", deliverable: { route: false, reason: "telephony_disabled" } }, { selfUserId: null })).toEqual({
      kind: "none",
    });
  });

  it("disabled_reason wins over deliverable, with the tooltip that unlocks the toggle", () => {
    expect(
      routeChip(
        { ...base, recipient: "number", recipient_user_id: undefined, disabled_reason: "number_unverified", deliverable: { route: false, reason: "telephony_disabled" } },
        { selfUserId: null },
      ),
    ).toEqual({ kind: "disabled", text: "Disabled · number not confirmed", unlock: "Confirm the number to enable this channel" });
    expect(
      routeChip({ ...base, recipient_display_name: null, disabled_reason: "recipient_deleted", deliverable: { route: false, reason: "recipient_deleted" } }, { selfUserId: null }),
    ).toEqual({
      kind: "disabled",
      text: "Disabled · the recipient's account was deleted",
      unlock: "The recipient was deleted — pick another person or delete the channel",
    });
  });

  it("the channel's own switch (reason disabled) is no chip", () => {
    expect(routeChip({ ...base, deliverable: { route: false, reason: "disabled" } }, { selfUserId: null })).toEqual({ kind: "none" });
  });

  it("not a route: the telephony reasons, which do not say whose switch or provider (mock c 3m′, 3m″, G31)", () => {
    expect(routeChip({ ...base, deliverable: { route: false, reason: "telephony_disabled" } }, { selfUserId: null })).toEqual({
      kind: "notRoute",
      text: "Not a route · phone alerts are off for this project",
    });
    expect(routeChip({ ...base, type: "voice", deliverable: { route: false, reason: "voice_unsupported_by_provider" } }, { selfUserId: null })).toEqual({
      kind: "notRoute",
      text: "Not a route · the provider in use cannot place calls",
    });
  });

  it("not a route: the recipient, by name for another person and as 'you' for oneself", () => {
    const nv = { ...base, deliverable: { route: false, reason: "no_verified_number" as const } };
    expect(routeChip(nv, { selfUserId: "u-ada" })).toEqual({ kind: "notRoute", text: "Not a route · Bo Lindqvist has no verified number" });
    expect(routeChip(nv, { selfUserId: "u-bo" })).toEqual({ kind: "notRoute", text: "Not a route · you have no verified number — add one" });
    expect(routeChip({ ...nv, recipient_display_name: null }, { selfUserId: "u-ada" })).toEqual({
      kind: "notRoute",
      text: "Not a route · the recipient has no verified number",
    });
    const ne = { ...base, recipient_display_name: "Eli Moreau", deliverable: { route: false, reason: "recipient_not_eligible" as const } };
    expect(routeChip(ne, { selfUserId: "u-ada" })).toEqual({ kind: "notRoute", text: "Not a route · Eli Moreau can no longer open this project" });
    expect(routeChip({ ...ne, recipient_display_name: null }, { selfUserId: "u-ada" })).toEqual({
      kind: "notRoute",
      text: "Not a route · the recipient can no longer open this project",
    });
  });
});

describe("routeChip — every deliverable.reason of the closed set", () => {
  // Independent copy of the schema enum ChannelDeliverable.reason (= Go's R11 set).
  const CLOSED: [string, RouteChip["kind"], string][] = [
    ["disabled", "none", ""],
    ["telephony_disabled", "notRoute", "Not a route · phone alerts are off for this project"],
    ["voice_unsupported_by_provider", "notRoute", "Not a route · the provider in use cannot place calls"],
    ["number_unverified", "notRoute", "Not a route · number not confirmed"],
    ["no_verified_number", "notRoute", "Not a route · Bo Lindqvist has no verified number"],
    ["recipient_not_eligible", "notRoute", "Not a route · Bo Lindqvist can no longer open this project"],
    ["recipient_deleted", "notRoute", "Not a route · the recipient's account was deleted"],
  ];

  it("DELIVERABLE_REASONS is the closed set", () => {
    expect([...DELIVERABLE_REASONS].sort()).toEqual(CLOSED.map((r) => r[0]).sort());
  });

  it.each(CLOSED)("%s → %s", (reason, kind, text) => {
    const chip = routeChip(
      { type: "sms", recipient: "user", recipient_user_id: "u-bo", recipient_display_name: "Bo Lindqvist", deliverable: { route: false, reason: reason as never } },
      { selfUserId: "u-ada" },
    );
    expect(chip.kind).toBe(kind);
    if (chip.kind === "notRoute") expect(chip.text).toBe(text);
  });
});

describe("normalizeIncidentRef — domain.NormalizeIncidentRef", () => {
  it("upper-cases and maps the aliases", () => {
    expect(normalizeIncidentRef("x7k2p9qm")).toBe("X7K2P9QM");
    expect(normalizeIncidentRef("ILOoil00")).toBe("11001100");
    expect(normalizeIncidentRef("X7K2P9QM")).toBe("X7K2P9QM");
  });

  it("refuses wrong length, U, and anything outside the alphabet", () => {
    expect(normalizeIncidentRef("X7K2P9Q")).toBeNull();
    expect(normalizeIncidentRef("X7K2P9QMA")).toBeNull();
    expect(normalizeIncidentRef("X7K2P9QU")).toBeNull();
    expect(normalizeIncidentRef("X7K2P9Q-")).toBeNull();
    expect(normalizeIncidentRef(" X7K2P9Q")).toBeNull();
    expect(normalizeIncidentRef("X7K2P9Qé")).toBeNull();
    // The cases of Go's own test: non-ASCII letters that upper-case INTO the alphabet — dotless ı
    // becomes I (→ 1), long ſ becomes S. Only the non-ASCII guard refuses them.
    expect(normalizeIncidentRef("ABCDEFGı")).toBeNull();
    expect(normalizeIncidentRef("ABCDEFGſ")).toBeNull();
    expect(normalizeIncidentRef("ıııııııı")).toBeNull();
    expect(normalizeIncidentRef("")).toBeNull();
  });
});

describe("parseHeaderLines", () => {
  it("parses Name: value per non-empty line, trimming values", () => {
    expect(parseHeaderLines("Authorization: Bearer abc\n\nX-Api-Key:  k1 \n")).toEqual({
      ok: true,
      headers: { Authorization: "Bearer abc", "X-Api-Key": "k1" },
    });
  });

  it("empty text is an empty map", () => {
    expect(parseHeaderLines("")).toEqual({ ok: true, headers: {} });
    expect(parseHeaderLines("  \n \n")).toEqual({ ok: true, headers: {} });
  });

  it("a bad line reports its 1-based number", () => {
    expect(parseHeaderLines("A: 1\n\nno colon here")).toEqual({ ok: false, line: 3 });
    expect(parseHeaderLines(": value")).toEqual({ ok: false, line: 1 });
    expect(parseHeaderLines("Bad Name: v")).toEqual({ ok: false, line: 1 });
  });

  it("a value may hold a colon", () => {
    expect(parseHeaderLines("X-Url: https://a.example:8443/x")).toEqual({ ok: true, headers: { "X-Url": "https://a.example:8443/x" } });
  });
});

describe("testSmsMessage — mock 1i, revision 8 §4.1", () => {
  it("accepted", () => {
    const m = testSmsMessage({ outcome: "sent", http_status: 201, provider_code: "" }, "twilio", "");
    expect(m.tone).toBe("ok");
    expect(m.text).toBe("✓ Accepted by the provider · HTTP 201. Check your phone.");
  });

  it("rejected with a code", () => {
    const m = testSmsMessage({ outcome: "rejected", http_status: 400, provider_code: "21211" }, "twilio", "");
    expect(m.tone).toBe("bad");
    expect(m.status).toBe("HTTP 400 · code 21211");
    expect(m.text).toBe("Rejected by the provider · HTTP 400 · code 21211. Check the From number and the account.");
  });

  it("rejected by a generic gateway with no error-code field", () => {
    const m = testSmsMessage({ outcome: "rejected", http_status: 400, provider_code: "" }, "generic_http", "");
    expect(m.text).toBe("Rejected by the gateway · HTTP 400. Set “Error code field” to see the gateway's own code.");
  });

  it("rejected by a generic gateway that has an error-code field", () => {
    const m = testSmsMessage({ outcome: "rejected", http_status: 400, provider_code: "E42" }, "generic_http", "error_code");
    expect(m.text).toBe("Rejected by the gateway · HTTP 400 · code E42. Check the From number and the account.");
  });

  it("a redirect", () => {
    const m = testSmsMessage({ outcome: "rejected", http_status: 302, provider_code: "" }, "generic_http", "");
    expect(m.text).toBe("Rejected · HTTP 302. A redirect is not followed; put the final URL in the settings.");
  });

  it("unreachable shows the transport class when present, never a budget", () => {
    const m = testSmsMessage({ outcome: "unreachable", http_status: 0, provider_code: "", transport_class: "timeout" }, "twilio", "");
    expect(m.tone).toBe("warn");
    expect(m.transportClass).toBe("timeout");
    expect(m.text).toBe("No answer from the provider (timeout). The message may or may not have been sent.");
    expect(m.text).not.toMatch(/5\s*s\b|within/);

    const egress = testSmsMessage(
      { outcome: "unreachable", http_status: 0, provider_code: "", transport_class: "destination refused by the delivery egress policy" },
      "generic_http",
      "",
    );
    expect(egress.transportClass).toBe(TRANSPORT_CLASS_LABEL["destination refused by the delivery egress policy"]);

    expect(testSmsMessage({ outcome: "unreachable", http_status: 0, provider_code: "" }, "twilio", "").text).toBe(
      "No answer from the provider. The message may or may not have been sent.",
    );
    expect(testSmsMessage({ outcome: "unreachable", http_status: 503, provider_code: "" }, "twilio", "").text).toBe(
      "No usable answer from the provider · HTTP 503. The message may or may not have been sent.",
    );
  });

  it("every transport class has a short label", () => {
    for (const [k, v] of Object.entries(TRANSPORT_CLASS_LABEL)) {
      expect(v, k).toBeTruthy();
      expect(v.length, k).toBeLessThanOrEqual(k.length);
      expect(v.length, k).toBeLessThanOrEqual(24);
    }
  });
});

describe("errors", () => {
  it("phoneErrorReason reads a ReasonError's reason, or empty", () => {
    expect(phoneErrorReason({ error: "x", reason: "number_in_use" })).toBe("number_in_use");
    expect(phoneErrorReason({ error: "x" })).toBe("");
    expect(phoneErrorReason(undefined)).toBe("");
    expect(phoneErrorReason("boom")).toBe("");
    expect(phoneErrorReason({ reason: 7 })).toBe("");
  });

  it("phoneErrorMessage is the server's sentence as it is, or the fallback", () => {
    expect(phoneErrorMessage({ error: "The body template is invalid: unknown placeholder {{x}}.", reason: "template_invalid" }, "Could not save.")).toBe(
      "The body template is invalid: unknown placeholder {{x}}.",
    );
    expect(phoneErrorMessage({ error: "" }, "Could not save.")).toBe("Could not save.");
    expect(phoneErrorMessage(undefined, "Could not save.")).toBe("Could not save.");
  });
});

describe("VOICE_LANGUAGES", () => {
  it("twenty BCP-47 tags matching domain.phoneLanguageRe, en-US first, no duplicates", () => {
    expect(VOICE_LANGUAGES).toHaveLength(20);
    expect(VOICE_LANGUAGES[0]).toBe("en-US");
    expect(new Set(VOICE_LANGUAGES).size).toBe(VOICE_LANGUAGES.length);
    for (const t of VOICE_LANGUAGES) expect(t).toMatch(/^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$/);
  });
});

describe("codeAnswer — the code states of mock §2 (2c–2e), for a code by SMS or by a call (revision 9)", () => {
  it("code_incorrect points at the latest message of the way the code came, and leaves Verify usable", () => {
    expect(codeAnswer("code_incorrect", "sms")).toEqual({
      line: "That code is not right. Check the most recent SMS and try again.",
      incorrect: true,
      dead: false,
    });
    expect(codeAnswer("code_incorrect", "voice")).toEqual({
      line: "That code is not right. Check the code from the most recent call and try again.",
      incorrect: true,
      dead: false,
    });
  });

  it("code_expired and code_attempts_exhausted spend the code, whatever way it came", () => {
    for (const via of ["sms", "voice"] as const) {
      expect(codeAnswer("code_expired", via)).toEqual({
        line: "This code has expired — codes work for 10 minutes. Send a new one.",
        incorrect: false,
        dead: true,
      });
      expect(codeAnswer("code_attempts_exhausted", via)).toEqual({
        line: "Too many wrong codes — this code no longer works. Send a new one.",
        incorrect: false,
        dead: true,
      });
    }
  });

  it("a call's lines never say SMS; any other reason is not a code state", () => {
    for (const r of ["code_incorrect", "code_expired", "code_attempts_exhausted"] as const) {
      expect(codeAnswer(r, "voice")!.line).not.toMatch(/SMS/);
    }
    expect(codeAnswer("send_limited", "sms")).toBeNull();
    expect(codeAnswer("", "sms")).toBeNull();
    expect(CODE_SEND_LIMITED).toBe(
      "No code sent: too many codes were requested. You can get 3 codes an hour, and a number gets at most 10 a day. Try again later.",
    );
    expect(CODE_SEND_LIMITED).not.toMatch(/SMS/);
  });

  it("a code whose way is not known (sent before a reload, while calls are possible) names neither way", () => {
    expect(codeAnswer("code_incorrect", null)).toEqual({
      line: "That code is not right. Check the most recent code and try again.",
      incorrect: true,
      dead: false,
    });
    for (const r of ["code_incorrect", "code_expired", "code_attempts_exhausted"] as const) {
      expect(codeAnswer(r, null)!.line).not.toMatch(/SMS|call/);
    }
  });
});

describe("canHoldPhoneChannel — D28, judged against the channel as stored", () => {
  const ctx = (projectAdmin: boolean) => ({ projectAdmin, selfUserId: "u-bo" });
  it.each([
    ["admin, someone's person channel", { recipient: "user", recipient_user_id: "u-ada" }, true, true],
    ["admin, a number channel", { recipient: "number" }, true, true],
    ["editor, their own person channel", { recipient: "user", recipient_user_id: "u-bo" }, false, true],
    ["editor, someone else's person channel", { recipient: "user", recipient_user_id: "u-ada" }, false, false],
    ["editor, a deleted recipient's channel", { recipient: "user" }, false, false],
    ["editor, a number channel", { recipient: "number" }, false, false],
  ] as const)("%s", (_l, ch, admin, want) => {
    expect(canHoldPhoneChannel(ch, ctx(admin))).toBe(want);
  });

  it("an editor with no user id holds nothing", () => {
    expect(canHoldPhoneChannel({ recipient: "user" }, { projectAdmin: false, selfUserId: "" })).toBe(false);
    expect(canHoldPhoneChannel({ recipient: "user", recipient_user_id: "" }, { projectAdmin: false, selfUserId: "" })).toBe(false);
  });
});

describe("channelRecipientLabel — the row's “to …” line (mock 3e, 3e‴; §14 point 1)", () => {
  const self = { selfUserId: "u-bo" };
  it.each([
    ["a person, by name", { type: "sms", recipient: "user", recipient_user_id: "u-ada", recipient_display_name: "Ada Park" }, { text: "Ada Park", style: "plain" }],
    ["the reader themselves", { type: "voice", recipient: "user", recipient_user_id: "u-bo", recipient_display_name: "Bo Lindqvist" }, { text: "you", style: "plain" }],
    ["a deleted account (no recipient_user_id)", { type: "sms", recipient: "user", recipient_display_name: null }, { text: "a deleted account", style: "deleted" }],
    ["a living person with no name is not called deleted — the chip's wording, “the recipient”", { type: "sms", recipient: "user", recipient_user_id: "u-x", recipient_display_name: "" }, { text: "the recipient", style: "plain" }],
    ["a fixed number, by its mask", { type: "sms", recipient: "number", number_masked: "+44•••••0199" }, { text: "+44•••••0199", style: "mono" }],
  ] as const)("%s", (_l, ch, want) => {
    expect(channelRecipientLabel(ch, self)).toEqual(want);
  });

  it("is null for a text channel and for a number channel without a mask", () => {
    expect(channelRecipientLabel({ type: "slack" }, self)).toBeNull();
    expect(channelRecipientLabel({ type: "sms", recipient: "number" }, self)).toBeNull();
  });
});

// ── FR-041b (part b) ────────────────────────────────────────────────────────────────────────────
// Mock phone-alerts-b §3 (3h, 3i, "Two chips, two facts") and §4 (4h–4o); spec §4.5, §5.3–§5.5.

const clock = (iso: string) => instantClockDayLabel(iso).clock;
const T = (hms: string) => `2026-11-18T${hms}Z`;
const ms = (hms: string) => new Date(T(hms)).getTime();

describe("deliveryAck — 4h: what the incident's Phone panel says about a reply code", () => {
  it("a code that was issued: its state, never the code", () => {
    expect(deliveryAck(delivery({ ack: "open" }))).toEqual({ kind: "state", state: "open" });
    expect(deliveryAck(delivery({ ack: "closed" }))).toEqual({ kind: "state", state: "closed" });
    expect(deliveryAck(delivery({ ack: "closed", recipient_kind: "number" }))).toEqual({ kind: "state", state: "closed" });
  });

  it("an SMS to a fixed number without one says why: “no reply code: a fixed number names nobody” (4h, D13)", () => {
    expect(deliveryAck(delivery({ recipient_kind: "number", ack: "none" }))).toEqual({
      kind: "fixed",
      text: "no reply code: a fixed number names nobody",
    });
  });

  it("the phrase only where an SMS went out (reason sent, as 4h draws it) — never on a fixed number's row that sent nothing", () => {
    for (const reason of ["sending", "provider_unreachable", "provider_rejected", "outcome_unknown", "not_deliverable", "voice_unsupported_by_provider", "telephony_disabled", "storm_limited", "incident_settled"] as const) {
      expect(deliveryAck(delivery({ recipient_kind: "number", ack: "none", reason })), reason).toBeNull();
    }
    expect(deliveryAck(delivery({ recipient_kind: "number", ack: "none", reason: "sent" }))?.kind).toBe("fixed");
  });

  it("nothing about a code on a person's SMS without one, nor on any call", () => {
    expect(deliveryAck(delivery({ recipient_kind: "user", ack: "none" }))).toBeNull();
    expect(deliveryAck(delivery({ kind: "voice", recipient_kind: "number", ack: "none" }))).toBeNull();
    expect(deliveryAck(delivery({ kind: "voice", recipient_kind: "user", ack: "none" }))).toBeNull();
  });
});

describe("callbackChip — 4o: the provider's final report, outlined after the reason", () => {
  it.each([
    [{ kind: "voice", callback_status: "completed", duration_s: 41 }, "Answered", "0:41", "ok"],
    [{ kind: "sms", callback_status: "delivered" }, "Delivered", null, "ok"],
    [{ kind: "voice", callback_status: "no-answer" }, "No answer", null, "warn"],
    [{ kind: "voice", callback_status: "busy" }, "Busy", null, "warn"],
    [{ kind: "voice", callback_status: "failed", provider_code: "13224" }, "Failed · code 13224", null, "bad"],
    [{ kind: "sms", callback_status: "failed", provider_code: "30006" }, "Failed · code 30006", null, "bad"],
    [{ kind: "sms", callback_status: "undelivered", provider_code: "30003" }, "Undelivered · code 30003", null, "bad"],
    [{ kind: "voice", callback_status: "canceled" }, "Canceled", null, "cfg"],
  ] as [Partial<PhoneDelivery>, string, string | null, string][])("%o → %s", (over, text, duration, tone) => {
    expect(callbackChip(delivery(over))).toEqual({ text, duration, tone });
  });

  it("a failure without a code reads its word alone", () => {
    expect(callbackChip(delivery({ callback_status: "failed" }))?.text).toBe("Failed");
    expect(callbackChip(delivery({ callback_status: "undelivered" }))?.text).toBe("Undelivered");
  });

  it("an answered call whose duration the read leaves null reads “Answered” alone", () => {
    expect(callbackChip(delivery({ kind: "voice", callback_status: "completed", duration_s: null }))).toEqual({
      text: "Answered",
      duration: null,
      tone: "ok",
    });
  });

  it("nothing until a final report — none, or one on the way (queued, sent, ringing…)", () => {
    for (const s of [null, "queued", "sending", "sent", "ringing", "in-progress", "initiated", "accepted", "scheduled"]) {
      expect(callbackChip(delivery({ callback_status: s })), String(s)).toBeNull();
    }
  });

  it("anything else is shown as stored, never dropped (P7)", () => {
    expect(callbackChip(delivery({ callback_status: "partially_delivered" }))).toEqual({
      text: "partially_delivered",
      duration: null,
      tone: "cfg",
    });
  });

  it("is outlined in the reason chip's hues, never filled", () => {
    for (const cls of Object.values(CALLBACK_TONE_CLASS)) {
      expect(cls).toContain("border-current");
      expect(cls).toContain("bg-transparent");
    }
    expect(CALLBACK_TONE_CLASS.ok).toContain("text-up");
    expect(CALLBACK_TONE_CLASS.warn).toContain("text-degraded");
    expect(CALLBACK_TONE_CLASS.bad).toContain("text-down");
    expect(CALLBACK_TONE_CLASS.cfg).toContain("text-ink-3");
  });

  it("callDuration is m:ss", () => {
    expect(callDuration(41)).toBe("0:41");
    expect(callDuration(0)).toBe("0:00");
    expect(callDuration(125)).toBe("2:05");
    expect(callDuration(3700)).toBe("61:40");
  });
});

describe("incident_settled — 4n: the retry closed because the incident settled first", () => {
  it("has its chip, grey, and the why sentence under the line", () => {
    const d = delivery({ kind: "voice", reason: "incident_settled", provider_status: null, attempts: 0, segments: 0 });
    expect(deliveryReasonLabel("incident_settled")).toBe("Incident settled");
    expect(deliveryReasonTone("incident_settled")).toBe("config");
    expect(deliveryDetail(d)).toEqual({
      parts: [],
      why: "The incident was acknowledged or resolved before the call was due again.",
    });
  });
});

describe("retryOutcome — 4n: “Called again” when the provider was asked, else “Not called again”", () => {
  it.each([
    ["sending", "Called again"],
    ["sent", "Called again"],
    ["provider_rejected", "Called again"],
    ["provider_unreachable", "Called again"],
    ["outcome_unknown", "Called again"],
    ["incident_settled", "Not called again"],
    ["storm_limited", "Not called again"],
    ["not_deliverable", "Not called again"],
    ["telephony_disabled", "Not called again"],
    ["voice_unsupported_by_provider", "Not called again"],
    // FR-041c, mock c 4r / 4v: a retry closed by quiet hours or a spent quota was not placed.
    ["quota_exceeded", "Not called again"],
    ["quiet_hours_deferred", "Not called again"],
  ] as [PhoneDeliveryReason, string][])("%s → %s", (reason, want) => {
    expect(retryOutcome(reason)).toBe(want);
  });
});

describe("channelDeliveryEntries — 3h, 3i: newest first, a retry under the call it repeats", () => {
  const call = (id: string, hms: string, over: Partial<PhoneDelivery> = {}) =>
    delivery({ id, kind: "voice", created_at: T(hms), ...over });

  it("moves each retry under its call and names the call's time", () => {
    const list = [
      call("r1", "14:50:00", { retry_of: "c1" }),
      call("c1", "14:47:58", { callback_status: "no-answer" }),
      call("r2", "13:04:41", { retry_of: "c2", reason: "incident_settled" }),
      call("c2", "13:02:40"),
      call("c3", "09:12:55"),
    ];
    const got = channelDeliveryEntries(list);
    expect(got.map((e) => e.delivery.id)).toEqual(["c1", "r1", "c2", "r2", "c3"]);
    expect(got.map((e) => e.child)).toEqual([false, true, false, true, false]);
    expect(got[1].retryOfClock).toBe(clock(T("14:47:58")));
    expect(got[3].retryOfClock).toBe(clock(T("13:02:40")));
    expect(got[0].retryOfClock).toBeNull();
  });

  it("3i: “calling again at …” while retry_at is set and the retry row is not there yet", () => {
    const got = channelDeliveryEntries([call("c1", "14:47:58", { callback_status: "no-answer", retry_at: T("14:50:00") })]);
    expect(got[0].retryAtClock).toBe(clock(T("14:50:00")));
    // Once the retry row exists the line goes, even if a stale retry_at were left on the call.
    const both = channelDeliveryEntries([
      call("r1", "14:50:00", { retry_of: "c1" }),
      call("c1", "14:47:58", { retry_at: T("14:50:00") }),
    ]);
    expect(both[0].retryAtClock).toBeNull();
  });

  it("a retry whose call is not in the list stays in its place, still a retry, with no time to name", () => {
    const got = channelDeliveryEntries([call("r9", "14:50:00", { retry_of: "gone" }), call("c5", "14:00:00")]);
    expect(got.map((e) => e.delivery.id)).toEqual(["r9", "c5"]);
    expect(got[0].child).toBe(true);
    expect(got[0].retryOfClock).toBeNull();
  });
});

function action(over: Partial<PhoneAction> = {}): PhoneAction {
  return {
    id: "a1",
    action: "snooze",
    via: "sms",
    minutes: 35,
    created_at: T("14:08:12"),
    user_display_name: "Chen Li",
    delivery_id: "d-sms",
    ...over,
  };
}

function snooze(over: Partial<IncidentSnooze> = {}): IncidentSnooze {
  return {
    snoozed_at: T("14:50:31"),
    snoozed_until: T("15:20:31"),
    active: true,
    paused_seconds: 35 * 60 + 329, // 35 settled + 5:29 of the running one at 14:56:00
    granted_seconds: 65 * 60, // 35 settled + the whole 30-minute window
    cap_seconds: 14400,
    ...over,
  };
}

describe("incidentActivityEntries — 4h, 4i: one list, oldest first, actions between deliveries", () => {
  // Mock 4h: two SMS at 14:06:58, Chen's SMS snooze at 14:08:12, Ada's call at 14:47:58, its retry
  // at 14:50:00, Ada's keypress snooze at 14:50:31.
  const D = [
    delivery({ id: "d-sms", created_at: T("14:06:58"), ack: "closed" }),
    delivery({ id: "d-noc", created_at: T("14:06:58"), channel_name: "NOC duty phone" }),
    delivery({ id: "d-call", kind: "voice", created_at: T("14:47:58"), callback_status: "no-answer" }),
    delivery({ id: "d-retry", kind: "voice", created_at: T("14:50:00"), retry_of: "d-call", callback_status: "completed", duration_s: 41 }),
  ];
  const A = [
    action(),
    action({ id: "a2", via: "voice", minutes: 30, created_at: T("14:50:31"), user_display_name: "Ada Park", delivery_id: "d-retry" }),
  ];

  it("merges by time, keeping each list's own order", () => {
    const got = incidentActivityEntries(D, A, snooze());
    expect(got.map((e) => (e.type === "delivery" ? e.entry.delivery.id : e.action.action.id))).toEqual([
      "d-sms",
      "d-noc",
      "a1",
      "d-call",
      "d-retry",
      "a2",
    ]);
  });

  it("4i: an action between a call and its retry stays between them — the list is by time", () => {
    const d = [
      delivery({ id: "s", created_at: T("13:01:12") }),
      delivery({ id: "c", kind: "voice", created_at: T("13:02:40") }),
      delivery({ id: "r", kind: "voice", created_at: T("13:04:41"), retry_of: "c", reason: "incident_settled" }),
    ];
    const a = [action({ id: "ack", action: "ack", minutes: null, created_at: T("13:03:55"), delivery_id: "s" })];
    const got = incidentActivityEntries(d, a, null);
    expect(got.map((e) => (e.type === "delivery" ? e.entry.delivery.id : e.action.action.id))).toEqual(["s", "c", "ack", "r"]);
    const r = got[3];
    expect(r.type === "delivery" && r.entry.child).toBe(true);
    expect(r.type === "delivery" && r.entry.retryOfClock).toBe(clock(T("13:02:40")));
    const ack = got[2];
    expect(ack.type === "action" && ack.action).toMatchObject({
      chip: "Acknowledged",
      tone: "act",
      who: "Chen Li",
      via: "SMS reply",
      answered: `answered the ${clock(T("13:01:12"))} SMS`,
      after: null,
    });
  });

  it("words each action: chip, person, how, what it answered and until when", () => {
    const got = incidentActivityEntries(D, A, snooze()).filter((e) => e.type === "action");
    const [chen, ada] = got.map((e) => (e.type === "action" ? e.action : null));
    expect(chen).toMatchObject({
      chip: "Snoozed 35 min",
      tone: "snz",
      who: "Chen Li",
      via: "SMS reply",
      viaKind: "sms",
      answered: `answered the ${clock(T("14:06:58"))} SMS`,
      after: `escalation paused until ${clock(T("14:43:12"))}`,
    });
    expect(ada).toMatchObject({
      chip: "Snoozed 30 min",
      who: "Ada Park",
      via: "key 2 on a call",
      viaKind: "voice",
      answered: `answered the ${clock(T("14:50:00"))} call`,
      after: `escalation paused until ${clock(T("15:20:31"))}`,
    });
  });

  it("an acknowledgement by a key is “key 1 on a call”", () => {
    const got = incidentActivityEntries(D, [action({ action: "ack", via: "voice", minutes: null, delivery_id: "d-retry" })], null);
    const a = got.find((e) => e.type === "action");
    expect(a?.type === "action" && a.action.via).toBe("key 1 on a call");
    expect(a?.type === "action" && a.action.answered).toBe(`answered the ${clock(T("14:50:00"))} call`);
  });

  it("4k: the snooze that reached the 4 h limit says so instead of its end", () => {
    const a = [action({ id: "k", minutes: 12, created_at: T("17:41:09") })];
    const s = snooze({ snoozed_at: T("17:41:09"), snoozed_until: T("17:53:09"), paused_seconds: 228 * 60 + 120, granted_seconds: 240 * 60 });
    const got = incidentActivityEntries([], a, s);
    expect(got[0].type === "action" && got[0].action.after).toBe("the 4 h limit is now reached");
  });

  it("no answered-line when the delivery is gone (purged, or not in the read); no name when the person is", () => {
    const got = incidentActivityEntries([], [action({ delivery_id: null, user_display_name: null })], null);
    expect(got[0].type === "action" && got[0].action).toMatchObject({ answered: null, who: null });
    const missing = incidentActivityEntries([], [action({ delivery_id: "elsewhere" })], null);
    expect(missing[0].type === "action" && missing[0].action.answered).toBeNull();
  });
});

describe("pauseLength — the snooze strip's lengths (4h, 4k, 4l, 4m)", () => {
  it.each([
    [65, "65 min"],
    [175, "2 h 55 min"],
    [240, "4 h"],
    [228, "3 h 48 min"],
    [12, "12 min"],
    [0, "0 min"],
    [60, "1 h"],
    [125, "2 h 5 min"],
  ])("%i → %s", (m, want) => expect(pauseLength(m)).toBe(want));
});

describe("snoozeStrip and snoozeHeaderChip — 4j–4m", () => {
  const now = ms("14:56:00");

  it("4j / 4h running: until, minutes left, by whom, and the cap bar", () => {
    const actions = [
      action(),
      action({ id: "a2", via: "voice", minutes: 30, created_at: T("14:50:31"), user_display_name: "Ada Park", delivery_id: "x" }),
    ];
    const s = snoozeStrip(snooze(), actions, { now, settled: false });
    expect(s).toEqual({
      state: "running",
      until: instantClockDayLabel(T("15:20:31")),
      leftMin: 24,
      by: "by Ada Park, key 2 on a call",
      cap: { endedPct: 14.6, runningPct: 12.5, granted: "65 min", detail: "(35 ended, 30 running)", left: "2 h 55 min", cap: "4 h" },
    });
    expect(snoozeHeaderChip(snooze(), { now, settled: false })).toBe(
      `⏸ escalation snoozed until ${clock(T("15:20:31")).slice(0, 5)} · 24m left`,
    );
  });

  it("the first snooze has nothing ended, and says nothing about it", () => {
    const s = snoozeStrip(snooze({ paused_seconds: 329, granted_seconds: 30 * 60 }), [], { now, settled: false });
    expect(s?.state === "running" && s.cap).toEqual({ endedPct: 0, runningPct: 12.5, granted: "30 min", detail: null, left: "3 h 30 min", cap: "4 h" });
    expect(s?.state === "running" && s.by).toBeNull();
  });

  it("“left” counts down with the clock; the granted total does not move", () => {
    const later = ms("15:10:00");
    const s = snoozeStrip(snooze(), [], { now: later, settled: false });
    expect(s?.state === "running" && s.leftMin).toBe(10);
    expect(s?.state === "running" && s.cap.granted).toBe("65 min");
    expect(snoozeHeaderChip(snooze(), { now: later, settled: false })).toMatch(/· 10m left$/);
  });

  it("4k: shortened by the limit — granted 4 h, none left", () => {
    const s = snooze({ snoozed_at: T("17:41:09"), snoozed_until: T("17:53:09"), paused_seconds: 228 * 60 + 120, granted_seconds: 240 * 60 });
    const at = ms("17:43:09");
    const got = snoozeStrip(s, [], { now: at, settled: false });
    expect(got?.state === "running" && got.cap).toEqual({
      endedPct: 95,
      runningPct: 5,
      granted: "4 h",
      detail: "(3 h 48 min ended, 12 min running)",
      left: null,
      cap: "4 h",
    });
  });

  it("less than a whole minute of the limit left is none left (the door grants whole minutes)", () => {
    const s = snooze({ snoozed_at: T("17:41:39"), snoozed_until: T("17:53:39"), paused_seconds: 228 * 60 - 30 + 90, granted_seconds: 228 * 60 - 30 + 12 * 60 });
    const at = ms("17:43:09");
    const got = snoozeStrip(s, [], { now: at, settled: false });
    expect(got?.state === "running" && got.cap.left).toBeNull();
  });

  it("4l: ended — when, and the limit used; no header chip", () => {
    const at = ms("15:30:00");
    const s = snooze({ active: false, paused_seconds: 65 * 60, granted_seconds: 65 * 60 });
    expect(snoozeStrip(s, [], { now: at, settled: false })).toEqual({
      state: "ended",
      until: instantClockDayLabel(T("15:20:31")),
      cap: { endedPct: 27.1, runningPct: 0, granted: "65 min", detail: null, left: "2 h 55 min", cap: "4 h" },
    });
    expect(snoozeHeaderChip(s, { now: at, settled: false })).toBeNull();
  });

  it("a running snooze whose end passes on the page turns into 4l without a new read", () => {
    const after = ms("15:21:00");
    expect(snoozeStrip(snooze(), [], { now: after, settled: false })?.state).toBe("ended");
    expect(snoozeHeaderChip(snooze(), { now: after, settled: false })).toBeNull();
  });

  it("4m: no snooze left after the end", () => {
    const at = ms("19:00:00");
    const s = snooze({ active: false, snoozed_until: T("17:53:09"), paused_seconds: 14400, granted_seconds: 14400 });
    expect(snoozeStrip(s, [], { now: at, settled: false })).toEqual({ state: "limit", granted: "4 h", cap: "4 h" });
  });

  it("4m: acknowledged or resolved — no strip and no chip; never snoozed — nothing", () => {
    expect(snoozeStrip(snooze(), [], { now, settled: true })).toBeNull();
    expect(snoozeHeaderChip(snooze(), { now, settled: true })).toBeNull();
    expect(snoozeStrip(null, [], { now, settled: false })).toBeNull();
    expect(snoozeHeaderChip(null, { now, settled: false })).toBeNull();
  });

  it("a snooze by a person whose name is gone is told by how alone", () => {
    const s = snoozeStrip(snooze(), [action({ user_display_name: null })], { now, settled: false });
    expect(s?.state === "running" && s.by).toBe("by SMS reply");
  });
});

// §5.5 (revision 14), the external review of the SPA (P2): the limit — granted, left, the "(N ended, M
// running)" split, the bar and "the 4 h limit is now reached" — comes from granted_seconds,
// cap_seconds and the two instants alone. The reader's clock (`now`) only decides when the strip passes
// from running to ended, and the window's own countdown. Each case is read on a browser clock behind or
// ahead of the server's by 200 ms, 3 s and 5 min.
describe("the snooze limit never comes from the reader's clock (§5.5, P2)", () => {
  const SKEWS: Array<[string, number]> = [
    ["200 ms behind", -200],
    ["200 ms ahead", 200],
    ["3 s behind", -3000],
    ["3 s ahead", 3000],
    ["5 min behind", -300_000],
    ["5 min ahead", 300_000],
  ];
  const first = () => snooze({ paused_seconds: 0, granted_seconds: 30 * 60 });
  const firstAction = [action({ id: "f", via: "voice", minutes: 30, created_at: T("14:50:31"), delivery_id: null })];

  it.each(SKEWS)("(a) a first 30-minute snooze, the browser %s: 30 min granted, nothing ended, 3 h 30 min left", (_, skew) => {
    const at = ms("14:50:31") + skew;
    const s = snoozeStrip(first(), firstAction, { now: at, settled: false });
    expect(s?.state).toBe("running");
    expect(s?.state === "running" && s.cap).toEqual({
      endedPct: 0,
      runningPct: 12.5,
      granted: "30 min",
      detail: null,
      left: "3 h 30 min",
      cap: "4 h",
    });
    const line = incidentActivityEntries([], firstAction, first())[0];
    expect(line.type === "action" && line.action.after).toBe(`escalation paused until ${clock(T("15:20:31"))}`);
  });

  it.each(SKEWS)("(b) 239 minutes granted, the browser %s: 1 min left, and the limit is not reached", (_, skew) => {
    const s = snooze({ snoozed_at: T("17:41:09"), snoozed_until: T("18:11:09"), paused_seconds: 209 * 60, granted_seconds: 239 * 60 });
    const acts = [action({ id: "b", via: "voice", minutes: 30, created_at: T("17:41:09"), delivery_id: null })];
    const at = ms("17:41:09") + skew;
    const got = snoozeStrip(s, acts, { now: at, settled: false });
    expect(got?.state === "running" && got.cap).toEqual({
      endedPct: 87.1,
      runningPct: 12.5,
      granted: "3 h 59 min",
      detail: "(3 h 29 min ended, 30 min running)",
      left: "1 min",
      cap: "4 h",
    });
    const line = incidentActivityEntries([], acts, s)[0];
    expect(line.type === "action" && line.action.after).toBe(`escalation paused until ${clock(T("18:11:09"))}`);
  });

  it.each(SKEWS)("(c) an ended snooze (active: false), the browser %s: the window is not added again", (_, skew) => {
    const s = snooze({ active: false, paused_seconds: 30 * 60, granted_seconds: 30 * 60 });
    const at = ms("15:20:32") + skew;
    expect(snoozeStrip(s, firstAction, { now: at, settled: false })).toEqual({
      state: "ended",
      until: instantClockDayLabel(T("15:20:31")),
      cap: { endedPct: 12.5, runningPct: 0, granted: "30 min", detail: null, left: "3 h 30 min", cap: "4 h" },
    });
    expect(snoozeHeaderChip(s, { now: at, settled: false })).toBeNull();
    const line = incidentActivityEntries([], firstAction, s)[0];
    expect(line.type === "action" && line.action.after).toBe(`escalation paused until ${clock(T("15:20:31"))}`);
  });

  it.each(SKEWS)("running → ended on the page, the browser %s: the label changes, the numbers do not", (_, skew) => {
    // 35 settled and a 30-minute snooze to 15:20:31, read at 15:10:00 on the server's clock. The page's
    // clock ticks from its own reading of that moment (15:10:00 + skew) every second for 20 minutes:
    // whatever second it sees the end at, the strip turns from running to ended exactly once, and the
    // limit's numbers are the same on every tick.
    const s = snooze({ paused_seconds: 35 * 60 + 19 * 60 + 29 });
    const ticks = Array.from({ length: 20 * 60 + 1 }, (_, i) => ms("15:10:00") + skew + i * 1000);
    const strips = ticks.map((now) => snoozeStrip(s, [], { now, settled: false }));
    const states = strips.map((x) => x?.state);
    const flip = states.indexOf("ended");
    expect(flip).toBeGreaterThan(-1);
    expect(states.slice(0, flip).every((x) => x === "running")).toBe(true);
    expect(states.slice(flip).every((x) => x === "ended")).toBe(true);
    expect(ticks[flip]).toBeGreaterThanOrEqual(ms("15:20:31"));
    expect(ticks[flip] - 1000).toBeLessThan(ms("15:20:31"));
    // Every tick in one comparison each — the same claim as an assertion per tick, without 2 402 of
    // them (iter-0232 round 5, open defect 11).
    expect(strips.map((x) => x?.state !== "limit" && x?.cap.granted)).toEqual(ticks.map(() => "65 min"));
    expect(strips.map((x) => x?.state !== "limit" && x?.cap.left)).toEqual(ticks.map(() => "2 h 55 min"));
    const before = strips[flip - 1];
    const after = strips[flip];
    if (before?.state !== "running" || after?.state !== "ended") throw new Error("no transition");
    expect(before.cap).toMatchObject({ detail: "(35 ended, 30 running)", endedPct: 14.6, runningPct: 12.5 });
    expect(after.cap).toMatchObject({ detail: null, endedPct: 27.1, runningPct: 0 });
    // The bar's whole width does not jump at the transition.
    expect(Math.round((before.cap.endedPct + before.cap.runningPct) * 10) / 10).toBe(after.cap.endedPct);
    // The header chip goes with the running strip, on the same tick.
    expect(snoozeHeaderChip(s, { now: ticks[flip - 1], settled: false })).toMatch(/· 0m left$/);
    expect(snoozeHeaderChip(s, { now: ticks[flip], settled: false })).toBeNull();
  });

  it.each(SKEWS)("a browser past the end while the server still says active, %s: ended early, the same numbers", (_, skew) => {
    // Read 20 s before the end on the server's clock; a browser 3 s or 5 min ahead is already past it.
    const at = ms("15:20:11") + skew;
    const got = snoozeStrip(snooze({ paused_seconds: 35 * 60 + 29 * 60 + 40 }), [], { now: at, settled: false });
    expect(got?.state).toBe(skew > 20_000 ? "ended" : "running");
    expect(got?.state !== "limit" && got?.cap.granted).toBe("65 min");
    expect(got?.state !== "limit" && got?.cap.left).toBe("2 h 55 min");
  });

  it("4k under skew: a window shortened by the cap says “the 4 h limit is now reached” on any clock", () => {
    const s = snooze({ snoozed_at: T("17:41:09"), snoozed_until: T("17:53:09"), paused_seconds: 228 * 60, granted_seconds: 240 * 60 });
    const acts = [action({ id: "k", minutes: 12, created_at: T("17:41:09"), delivery_id: null })];
    for (const [, skew] of SKEWS) {
      const at = ms("17:41:09") + skew;
      const line = incidentActivityEntries([], acts, s)[0];
      expect(line.type === "action" && line.action.after).toBe("the 4 h limit is now reached");
      const got = snoozeStrip(s, acts, { now: at, settled: false });
      expect(got?.state === "running" && got.cap.left).toBeNull();
    }
  });
});

describe("routeChip — a route through the channel's live fallback (FR-041c mock 3m′, 3m″)", () => {
  const off: RouteChannel = {
    type: "sms",
    recipient: "user",
    recipient_user_id: "u-ada",
    recipient_display_name: "Ada Park",
    deliverable: { route: true, via: "fallback", reason: "telephony_disabled" },
  };

  it("reads `via` from the server and names the fallback the view looked up", () => {
    expect(routeChip(off, { selfUserId: null, fallbackName: "oncall-slack" })).toEqual({
      kind: "via",
      text: "Route via fallback · phone alerts are off — alerts go to oncall-slack",
    });
    expect(
      routeChip(
        { ...off, type: "voice", deliverable: { route: true, via: "fallback", reason: "voice_unsupported_by_provider" } },
        { selfUserId: null, fallbackName: "oncall-slack" },
      ),
    ).toEqual({ kind: "via", text: "Route via fallback · the provider cannot place calls — alerts go to oncall-slack" });
  });

  it("without the fallback's name (not in the list) says where in general, never a guess", () => {
    expect(routeChip(off, { selfUserId: null })).toEqual({
      kind: "via",
      text: "Route via fallback · phone alerts are off — alerts go to its fallback channel",
    });
  });

  it("a route without `via` stays chip-less: a fallback is never inferred from `fallback_channel_id`", () => {
    expect(routeChip({ ...off, deliverable: { route: true } }, { selfUserId: null, fallbackName: "oncall-slack" })).toEqual({ kind: "none" });
  });

  it("a disabled reason still wins", () => {
    expect(routeChip({ ...off, disabled_reason: "recipient_deleted" }, { selfUserId: null, fallbackName: "x" }).kind).toBe("disabled");
  });
});

describe("sendRefusalMessage — a code refused by a monthly quota (FR-041c mock 2v, 3q)", () => {
  const instance = "this instance's monthly SMS limit is reached. Codes can be texted again from 1 December, 00:00 UTC, or once an administrator raises the limit.";
  it("leads the server's lower-case sentence with “Not sent:”, or “Not called:” for a spoken code", () => {
    expect(sendRefusalMessage({ reason: "quota_exceeded", error: instance }, "No code sent.")).toBe(`Not sent: ${instance}`);
    expect(sendRefusalMessage({ reason: "quota_exceeded", error: "this instance's monthly call-minute limit is reached." }, "No code sent.", "voice")).toBe(
      "Not called: this instance's monthly call-minute limit is reached.",
    );
  });
  it("leaves every other refusal, and an answer with no sentence, as phoneErrorMessage reads it", () => {
    expect(sendRefusalMessage({ reason: "send_limited", error: "too many codes" }, "No code sent.")).toBe("too many codes");
    expect(sendRefusalMessage({ reason: "quota_exceeded" }, "No code sent.")).toBe("No code sent.");
    expect(sendRefusalMessage(undefined, "No code sent.")).toBe("No code sent.");
  });
});
