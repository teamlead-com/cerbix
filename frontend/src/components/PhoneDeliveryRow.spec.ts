import { type VueWrapper, mount } from "@vue/test-utils";
import { afterEach, describe, expect, it } from "vitest";

import PhoneDeliveryRow from "@/components/PhoneDeliveryRow.vue";
import type { PhoneDelivery, PhoneDeliveryReason } from "@/lib/phone";
import { deliveryDetail } from "@/lib/phone";
import {
  FALLBACK_FAILED_RETRY_WHY,
  FALLBACK_FAILED_WHY,
  FALLBACK_NONE_WHY,
  FALLBACK_UNAVAILABLE_WHY,
  OUTCOME_UNKNOWN_DELIVERED_WHY,
} from "@/lib/phoneFallback";

// FR-041c (spec revision 15 §4.5, §6.1, §6.3, §6.4), mock phone-alerts-c 3o, 4r–4w: the shared
// delivery row's part-(c) states. The row is drawn by both lists (a channel's Deliveries and the
// incident's Phone panel), so its states are pinned once here:
//   * the two new reasons, their chip and second line;
//   * the square fallback chip after the reason (and the provider's report), before the slot, iff
//     `fallback_status` is not null — in its four values, naming the channel on `delivered` only;
//   * the why: the mark's sentence; outcome_unknown's replaced when its fallback delivered; a retry
//     row's failed fallback final;
//   * `quiet_hours_broken:<rule>` on a call AND an SMS (spec §6.4 wins over the mock's "call only").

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
    updated_at: "2026-11-18T14:06:59Z",
    subject: { kind: "monitor", name: "payments-api" },
    service_state: null,
    escalation_step: null,
    recipient_display_name: "Ada Park",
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

/** A row that was not phoned: no provider answer, no segment, no attempt. */
const notPhoned = (reason: PhoneDeliveryReason, over: Partial<PhoneDelivery> = {}) =>
  delivery({ reason, provider_status: null, segments: 0, attempts: 0, ...over });

const mounted: VueWrapper[] = [];
function mountRow(d: PhoneDelivery, props: { child?: boolean; retryOfClock?: string | null } = {}) {
  const w = mount(PhoneDeliveryRow, {
    props: { delivery: d, ...props },
    slots: { default: '<span data-testid="slot-content">Monitor down</span>' },
  });
  mounted.push(w);
  return w;
}
afterEach(() => {
  while (mounted.length) mounted.pop()!.unmount();
});

const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const text = (w: VueWrapper, id: string) => norm(w.get(`[data-testid="${id}"]`).text());
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
const detail = (w: VueWrapper) =>
  w
    .findAll('[data-testid="delivery-detail"] > *')
    .map((e) => norm(e.text()))
    .join(" ");
const why = (w: VueWrapper) => (has(w, "delivery-why") ? text(w, "delivery-why") : null);
/** The first line's children in order, by test id (or tag when none). */
const firstLine = (w: VueWrapper) =>
  w
    .get('[data-testid="delivery-reason"]')
    .element.parentElement!.children;
const order = (w: VueWrapper) => Array.from(firstLine(w)).map((e) => e.getAttribute("data-testid"));

const HANDED: PhoneDeliveryReason[] = [
  "telephony_disabled",
  "voice_unsupported_by_provider",
  "storm_limited",
  "quota_exceeded",
  "quiet_hours_deferred",
  "provider_rejected",
  "outcome_unknown",
];

describe("PhoneDeliveryRow — the two new reasons (mock c 3o, 4r)", () => {
  it.each([
    ["sms", "quota_project", "Not phoned: this project's monthly SMS quota is spent."],
    ["sms", "quota_instance", "Not phoned: the instance's monthly SMS quota is spent."],
    ["voice", "quota_project", "Not phoned: this project's monthly call-minute quota is spent."],
    ["voice", "quota_instance", "Not phoned: the instance's monthly call-minute quota is spent."],
  ] as const)("quota_exceeded, %s, %s: amber “Quota spent” and the scope in words, never a figure", (kind, note, line) => {
    const w = mountRow(notPhoned("quota_exceeded", { kind, notes: [note] }));
    expect(text(w, "delivery-reason")).toBe("Quota spent");
    expect(w.get('[data-testid="delivery-reason"]').classes()).toContain("text-degraded");
    expect(detail(w)).toBe(line);
    expect(has(w, "delivery-note")).toBe(false);
    expect(why(w)).toBeNull();
  });

  it("quiet_hours_deferred: grey “Quiet hours”, “Not phoned: the recipient's quiet hours.”, no window", () => {
    const w = mountRow(notPhoned("quiet_hours_deferred"));
    expect(text(w, "delivery-reason")).toBe("Quiet hours");
    expect(w.get('[data-testid="delivery-reason"]').classes()).toContain("text-ink-3");
    expect(detail(w)).toBe("Not phoned: the recipient's quiet hours.");
    expect(why(w)).toBeNull();
  });
});

describe("PhoneDeliveryRow — the fallback mark (mock c 4s)", () => {
  it("delivered: “Fallback · delivered · oncall-slack”, green word, square chip, no why", () => {
    const w = mountRow(notPhoned("quiet_hours_deferred", { fallback_status: "delivered", fallback_channel_name: "oncall-slack" }));
    const chip = w.get('[data-testid="delivery-fallback"]');
    expect(norm(chip.text())).toBe("Fallback · delivered · oncall-slack");
    expect(chip.attributes("data-status")).toBe("delivered");
    expect(chip.classes()).toEqual(expect.arrayContaining(["rounded-[4px]", "bg-inset", "border-border-strong"]));
    expect(chip.classes()).not.toContain("rounded-full");
    expect(w.get('[data-testid="delivery-fallback-word"]').classes()).toContain("text-up");
    expect(text(w, "delivery-fallback-channel")).toBe("oncall-slack");
    expect(why(w)).toBeNull();
  });

  it("delivered with fallback_channel_name null names no channel (G44)", () => {
    const w = mountRow(notPhoned("quota_exceeded", { notes: ["quota_project"], fallback_status: "delivered" }));
    expect(text(w, "delivery-fallback")).toBe("Fallback · delivered");
    expect(has(w, "delivery-fallback-channel")).toBe(false);
  });

  it("failed: red word, no channel, the why that nothing says whether it is tried again", () => {
    const w = mountRow(
      notPhoned("quota_exceeded", { kind: "voice", notes: ["quota_instance"], fallback_status: "failed", fallback_channel_name: "oncall-slack" }),
    );
    expect(text(w, "delivery-fallback")).toBe("Fallback · failed");
    expect(w.get('[data-testid="delivery-fallback-word"]').classes()).toContain("text-down");
    expect(detail(w)).toBe("Not phoned: the instance's monthly call-minute quota is spent.");
    expect(why(w)).toBe(FALLBACK_FAILED_WHY);
  });

  it("unavailable: grey word, §6.3's sentence (the same in both lists)", () => {
    const w = mountRow(notPhoned("quota_exceeded", { notes: ["quota_project"], fallback_status: "unavailable" }));
    expect(text(w, "delivery-fallback")).toBe("Fallback · unavailable");
    expect(w.get('[data-testid="delivery-fallback-word"]').classes()).toContain("text-ink-3");
    expect(why(w)).toBe(FALLBACK_UNAVAILABLE_WHY);
  });

  it("none: grey word, “The channel names no fallback. Recorded, and nothing else.”", () => {
    const w = mountRow(notPhoned("quiet_hours_deferred", { fallback_status: "none" }));
    expect(text(w, "delivery-fallback")).toBe("Fallback · none");
    expect(w.get('[data-testid="delivery-fallback-word"]').classes()).toContain("text-ink-3");
    expect(why(w)).toBe(FALLBACK_NONE_WHY);
  });

  it.each(HANDED)("%s carries the mark in each of its four values, beside the reason chip, never instead of it", (reason) => {
    for (const status of ["delivered", "failed", "unavailable", "none"] as const) {
      const w = mountRow(notPhoned(reason, { fallback_status: status, fallback_channel_name: "oncall-slack" }));
      expect(has(w, "delivery-reason"), `${reason}/${status}`).toBe(true);
      expect(w.get('[data-testid="delivery-fallback"]').attributes("data-status"), `${reason}/${status}`).toBe(status);
      expect(order(w).slice(0, 2), `${reason}/${status}`).toEqual(["delivery-reason", "delivery-fallback"]);
    }
  });

  it("sits after the provider's report and before the list's own content", () => {
    const w = mountRow(
      delivery({ reason: "provider_rejected", provider_status: 400, provider_code: "21215", callback_status: "failed", fallback_status: "delivered", fallback_channel_name: "oncall-slack" }),
    );
    expect(order(w)).toEqual(["delivery-reason", "delivery-callback", "delivery-fallback", "slot-content"]);
  });

  it("a delivery with no fallback outcome: no mark — a phoned row (4u-1)", () => {
    const w = mountRow(delivery({ reason: "sent", provider_ref: "SM3f00000000000000a91c" }));
    expect(has(w, "delivery-fallback")).toBe(false);
    expect(why(w)).toBeNull();
  });

  it.each(HANDED)("%s handed over but not judged yet (fallback_status null): no mark, nothing inferred", (reason) => {
    const w = mountRow(notPhoned(reason, { fallback_status: null }));
    expect(has(w, "delivery-fallback")).toBe(false);
  });

  it("a read without the field at all draws no mark", () => {
    const d = notPhoned("quota_exceeded", { notes: ["quota_project"] }) as Partial<PhoneDelivery>;
    delete d.fallback_status;
    delete d.fallback_channel_name;
    const w = mountRow(d as PhoneDelivery);
    expect(has(w, "delivery-fallback")).toBe(false);
  });
});

describe("PhoneDeliveryRow — refused or not confirmed, handed to the fallback (mock c 4u-2)", () => {
  it("provider_rejected + delivered: the mark, the status line as part (a)'s, no why", () => {
    const w = mountRow(
      delivery({ kind: "voice", reason: "provider_rejected", provider_status: 400, provider_code: "21215", segments: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack" }),
    );
    expect(text(w, "delivery-reason")).toBe("Rejected by provider");
    expect(text(w, "delivery-fallback")).toBe("Fallback · delivered · oncall-slack");
    expect(detail(w)).toBe("HTTP 400 · code 21215 1 attempt");
    expect(why(w)).toBeNull();
  });

  it("outcome_unknown + delivered: its why says the fallback accepted it, not “not counted as delivered”", () => {
    const w = mountRow(delivery({ reason: "outcome_unknown", provider_status: null, segments: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack" }));
    expect(text(w, "delivery-reason")).toBe("Outcome unknown");
    expect(detail(w)).toBe("1 attempt");
    expect(why(w)).toBe(OUTCOME_UNKNOWN_DELIVERED_WHY);
    expect(why(w)).not.toContain("not counted as delivered");
  });

  it.each([
    ["failed", FALLBACK_FAILED_WHY],
    ["unavailable", FALLBACK_UNAVAILABLE_WHY],
    ["none", FALLBACK_NONE_WHY],
  ] as const)("outcome_unknown + %s: its own why, then the mark's", (status, markWhy) => {
    const d = delivery({ reason: "outcome_unknown", provider_status: null, segments: 0, fallback_status: status });
    const w = mountRow(d);
    expect(why(w)).toBe(`${deliveryDetail(d).why} ${markWhy}`);
  });

  it("outcome_unknown not judged yet: part (a)'s why alone", () => {
    const d = delivery({ reason: "outcome_unknown", provider_status: null, segments: 0 });
    expect(why(mountRow(d))).toBe(deliveryDetail(d).why);
  });
});

describe("PhoneDeliveryRow — a voice retry handed to the fallback (mock c 4v)", () => {
  it("4v-1: quiet hours + delivered — the retry line, the reason's line, no why", () => {
    const w = mountRow(
      notPhoned("quiet_hours_deferred", { kind: "voice", retry_of: "d0", fallback_status: "delivered", fallback_channel_name: "oncall-slack" }),
      { child: true, retryOfClock: "22:58:40" },
    );
    expect(text(w, "delivery-fallback")).toBe("Fallback · delivered · oncall-slack");
    expect(detail(w)).toBe("retry of the 22:58:40 call Not phoned: the recipient's quiet hours.");
    expect(why(w)).toBeNull();
  });

  it("4v-2: quota + failed on a retry row — final, because a retry is not an outbox event", () => {
    const w = mountRow(
      notPhoned("quota_exceeded", { kind: "voice", notes: ["quota_instance"], retry_of: "d0", fallback_status: "failed" }),
      { child: true, retryOfClock: "14:47:58" },
    );
    expect(text(w, "delivery-fallback")).toBe("Fallback · failed");
    expect(detail(w)).toBe("retry of the 14:47:58 call Not phoned: the instance's monthly call-minute quota is spent.");
    expect(why(w)).toBe(FALLBACK_FAILED_RETRY_WHY);
  });
});

describe("PhoneDeliveryRow — rang through quiet hours, on a call AND an SMS (§6.4 wins over mock 4q/4w)", () => {
  it("a call: “Rang through quiet hours: an escalation step.” ends the second line; no raw note chip", () => {
    const w = mountRow(
      delivery({ kind: "voice", segments: 0, provider_ref: "CA9d00000000000071e0", callback_status: "completed", duration_s: 52, notes: ["quiet_hours_broken:escalation_step"] }),
    );
    expect(detail(w)).toBe("HTTP 201 1 attempt ref CA9d…71e0 Rang through quiet hours: an escalation step.");
    expect(has(w, "delivery-note")).toBe(false);
    expect(has(w, "delivery-fallback")).toBe(false);
  });

  it("an SMS: the same words after its segments", () => {
    const w = mountRow(delivery({ kind: "sms", provider_ref: "SM3f00000000000000a91c", notes: ["quiet_hours_broken:critical"] }));
    expect(detail(w)).toBe("HTTP 201 1 segment 1 attempt ref SM3f…a91c Rang through quiet hours: the incident is critical.");
    expect(has(w, "delivery-note")).toBe(false);
  });

  it("the unknown_critical rule in its words", () => {
    const w = mountRow(delivery({ notes: ["quiet_hours_broken:unknown_critical"] }));
    expect(detail(w)).toContain("Rang through quiet hours: the service lost sight of its checks and grades an outage as critical.");
  });
});
