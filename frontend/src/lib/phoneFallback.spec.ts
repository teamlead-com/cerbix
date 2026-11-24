import { describe, expect, it } from "vitest";

import type { PhoneDelivery } from "@/lib/phone";
import { deliveryDetail } from "@/lib/phone";
import {
  FALLBACK_FAILED_RETRY_WHY,
  FALLBACK_FAILED_WHY,
  FALLBACK_NONE_WHY,
  FALLBACK_STATUSES,
  FALLBACK_UNAVAILABLE_WHY,
  FALLBACK_WORD_CLASS,
  OUTCOME_UNKNOWN_DELIVERED_WHY,
  deliveryWhy,
  fallbackMark,
  fallbackMarkText,
  fallbackWhy,
} from "@/lib/phoneFallback";

// FR-041c §6.3 / §4.5 (revision 15), mock phone-alerts-c 3o, 4s, 4u-2, 4v-2: the fallback mark of a
// delivery row and its why sentence.

function delivery(over: Partial<PhoneDelivery> = {}): PhoneDelivery {
  return {
    id: "d1",
    channel_id: "c1",
    channel_name: "SMS — Ada",
    kind: "sms",
    alert_kind: "monitor_down",
    number_masked: "+90•••••6869",
    reason: "quota_exceeded",
    notes: ["quota_project"],
    provider_status: null,
    provider_code: null,
    provider_ref: null,
    segments: 0,
    attempts: 0,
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

const HANDED: PhoneDelivery["reason"][] = [
  "telephony_disabled",
  "voice_unsupported_by_provider",
  "storm_limited",
  "quota_exceeded",
  "quiet_hours_deferred",
  "provider_rejected",
  "outcome_unknown",
];

describe("fallbackMark — drawn iff the row carries an outcome", () => {
  it("knows the four outcomes of the schema, in §6.3's order", () => {
    expect([...FALLBACK_STATUSES]).toEqual(["none", "delivered", "failed", "unavailable"]);
  });

  it("is null when fallback_status is null — a phoned row, a reason not handed over, or a handed row not judged yet", () => {
    expect(fallbackMark(delivery({ reason: "sent", fallback_status: null }))).toBeNull();
    for (const reason of HANDED) expect(fallbackMark(delivery({ reason, fallback_status: null })), reason).toBeNull();
  });

  it("is null when the read carries no field at all — never inferred from the reason", () => {
    const d = delivery({ reason: "quota_exceeded" }) as Partial<PhoneDelivery>;
    delete d.fallback_status;
    delete d.fallback_channel_name;
    expect(fallbackMark(d as PhoneDelivery)).toBeNull();
    expect(fallbackMarkText(d as PhoneDelivery)).toBeNull();
  });

  it("gives the word and its hue: delivered green, failed red, unavailable and none grey", () => {
    expect(fallbackMark(delivery({ fallback_status: "delivered" }))).toMatchObject({ word: "delivered", tone: "ok" });
    expect(fallbackMark(delivery({ fallback_status: "failed" }))).toMatchObject({ word: "failed", tone: "bad" });
    expect(fallbackMark(delivery({ fallback_status: "unavailable" }))).toMatchObject({ word: "unavailable", tone: "cfg" });
    expect(fallbackMark(delivery({ fallback_status: "none" }))).toMatchObject({ word: "none", tone: "cfg" });
    expect(FALLBACK_WORD_CLASS).toEqual({ ok: "text-up", bad: "text-down", cfg: "text-ink-3" });
  });

  it("names the channel on delivered only, and none when fallback_channel_name is null (G44)", () => {
    expect(fallbackMarkText(delivery({ fallback_status: "delivered", fallback_channel_name: "oncall-slack" }))).toBe(
      "Fallback · delivered · oncall-slack",
    );
    expect(fallbackMarkText(delivery({ fallback_status: "delivered", fallback_channel_name: null }))).toBe("Fallback · delivered");
    // The server never sends one on a failed row; the mark would ignore it anyway.
    expect(fallbackMarkText(delivery({ fallback_status: "failed", fallback_channel_name: "oncall-slack" }))).toBe("Fallback · failed");
    expect(fallbackMarkText(delivery({ fallback_status: "unavailable" }))).toBe("Fallback · unavailable");
    expect(fallbackMarkText(delivery({ fallback_status: "none" }))).toBe("Fallback · none");
  });
});

describe("fallbackWhy — one sentence per outcome (4s, 4v-2)", () => {
  it("delivered has none; failed, unavailable and none have §6.3's", () => {
    expect(fallbackWhy(delivery({ fallback_status: "delivered" }))).toBeNull();
    expect(fallbackWhy(delivery({ fallback_status: "failed" }))).toBe(
      "The fallback's own delivery failed. Nothing says whether it will be tried again; if it is and the fallback takes it, this row changes to “delivered”, and the phone is not rung again.",
    );
    expect(fallbackWhy(delivery({ fallback_status: "unavailable" }))).toBe(
      "Its fallback channel was disabled, deleted or is itself a phone channel, so the alert went nowhere.",
    );
    expect(fallbackWhy(delivery({ fallback_status: "none" }))).toBe("The channel names no fallback. Recorded, and nothing else.");
    expect(fallbackWhy(delivery({ fallback_status: null }))).toBeNull();
  });

  it("a retry row's failed fallback is final (known by retry_of)", () => {
    expect(fallbackWhy(delivery({ kind: "voice", fallback_status: "failed", retry_of: "d0" }))).toBe(
      "The fallback's own delivery failed, and that is final: a retry is not an outbox event, so nothing tries its fallback again.",
    );
    expect(fallbackWhy(delivery({ fallback_status: "unavailable", retry_of: "d0" }))).toBe(FALLBACK_UNAVAILABLE_WHY);
  });

  it("never prints a spec reference, “retrying” or “timeout”", () => {
    for (const s of [FALLBACK_FAILED_WHY, FALLBACK_FAILED_RETRY_WHY, FALLBACK_UNAVAILABLE_WHY, FALLBACK_NONE_WHY, OUTCOME_UNKNOWN_DELIVERED_WHY]) {
      expect(s).not.toMatch(/§|retrying|timeout/i);
    }
  });
});

describe("deliveryWhy — the row's own why, then the mark's", () => {
  const own = (d: PhoneDelivery) => deliveryWhy(d, deliveryDetail(d).why);
  const OU = deliveryDetail(delivery({ reason: "outcome_unknown" })).why!;

  it("outcome_unknown + delivered replaces “not counted as delivered” (4u-2, D20)", () => {
    const d = delivery({ reason: "outcome_unknown", attempts: 1, fallback_status: "delivered", fallback_channel_name: "oncall-slack" });
    expect(own(d)).toBe(
      "The process sending it stopped before the provider's answer was stored. It may have arrived; cerbix did not send it again. It was handed to the fallback, which accepted it.",
    );
    expect(own(d)).not.toContain("not counted as delivered");
  });

  it("outcome_unknown with failed / unavailable / none: its own why, then the mark's", () => {
    expect(own(delivery({ reason: "outcome_unknown", fallback_status: "failed" }))).toBe(`${OU} ${FALLBACK_FAILED_WHY}`);
    expect(own(delivery({ reason: "outcome_unknown", fallback_status: "unavailable" }))).toBe(`${OU} ${FALLBACK_UNAVAILABLE_WHY}`);
    expect(own(delivery({ reason: "outcome_unknown", fallback_status: "none" }))).toBe(`${OU} ${FALLBACK_NONE_WHY}`);
  });

  it("outcome_unknown not judged yet keeps its own why alone", () => {
    expect(own(delivery({ reason: "outcome_unknown", fallback_status: null }))).toBe(OU);
  });

  it("a reason with no why of its own: the mark's alone, or nothing", () => {
    expect(own(delivery({ reason: "quota_exceeded", fallback_status: "none" }))).toBe(FALLBACK_NONE_WHY);
    expect(own(delivery({ reason: "quiet_hours_deferred", fallback_status: "delivered" }))).toBeNull();
    expect(own(delivery({ reason: "sent", provider_status: 201, fallback_status: null }))).toBeNull();
  });
});
