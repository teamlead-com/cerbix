import { type VueWrapper, mount } from "@vue/test-utils";
import { describe, expect, it } from "vitest";
import { defineComponent, h, ref } from "vue";

import PhoneQuotaLimitsFields from "@/components/settings/PhoneQuotaLimitsFields.vue";

// FR-041c §4.1, mock 1o, 1o′, 1r, 1t-1: one pair of monthly limit fields. Text in, text out; a text
// that is not a limit shows the error under its field; a limit typed below the last read's use shows
// 1r's line, and none while the use is unknown.

const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
const text = (w: VueWrapper, id: string) => norm(w.get(`[data-testid="${id}"]`).text());

function host(initial: { sms: string; minutes: string }, props: Record<string, unknown> = {}) {
  const sms = ref(initial.sms);
  const minutes = ref(initial.minutes);
  const Host = defineComponent({
    setup: () => () =>
      h(PhoneQuotaLimitsFields, {
        sms: sms.value,
        "onUpdate:sms": (v: string) => (sms.value = v),
        minutes: minutes.value,
        "onUpdate:minutes": (v: string) => (minutes.value = v),
        smsLabel: "This instance · SMS segments a month",
        minutesLabel: "This instance · call minutes a month",
        testid: "q",
        ...props,
      }),
  });
  return { w: mount(Host), sms, minutes };
}

describe("PhoneQuotaLimitsFields", () => {
  it("shows the stored limits, 'no limit' as the empty field's placeholder, and the (optional) labels", () => {
    const { w } = host({ sms: "1000", minutes: "" });
    expect((w.get('[data-testid="q-sms"]').element as HTMLInputElement).value).toBe("1000");
    expect((w.get('[data-testid="q-minutes"]').element as HTMLInputElement).value).toBe("");
    expect(w.get('[data-testid="q-minutes"]').attributes("placeholder")).toBe("no limit");
    expect(w.get('[data-testid="q-sms"]').attributes("type")).toBe("text");
    expect(norm(w.text())).toContain("This instance · SMS segments a month(optional)");
    expect(has(w, "q-sms-error")).toBe(false);
  });

  it("passes what is typed back as text — 'ten' stays 'ten', never empty", async () => {
    const { w, sms } = host({ sms: "", minutes: "" });
    await w.get('[data-testid="q-sms"]').setValue("ten");
    expect(sms.value).toBe("ten");
    expect(text(w, "q-sms-error")).toBe("A monthly limit is a whole number from 1 to 1,000,000,000. Leave it empty for no limit.");
    expect(w.get('[data-testid="q-sms"]').classes()).toContain("border-down");
  });

  it("1t-1 · refuses 0 and a number above 1,000,000,000 under the field", async () => {
    const { w } = host({ sms: "0", minutes: "1000000001" });
    expect(has(w, "q-sms-error")).toBe(true);
    expect(has(w, "q-minutes-error")).toBe(true);
    await w.get('[data-testid="q-sms"]').setValue("");
    expect(has(w, "q-sms-error")).toBe(false);
  });

  it("1r · a limit below this month's use says when SMS stops; nothing at or above it", async () => {
    const { w } = host({ sms: "300", minutes: "120" }, { usedSms: 412, usedMinutes: 37, resetsAt: "2026-12-01T00:00:00Z" });
    expect(text(w, "q-sms-below")).toBe(
      "Below this month's use (412 segments): SMS on this instance's provider stops as soon as you save, until 1 December, 00:00 UTC.",
    );
    expect(has(w, "q-minutes-below")).toBe(false);
    await w.get('[data-testid="q-sms"]').setValue("412");
    expect(has(w, "q-sms-below")).toBe(false);
  });

  it("1r · the stored limit says nothing, a new one below the use does (storedSms / storedMinutes)", async () => {
    const { w } = host(
      { sms: "1000", minutes: "100" },
      { usedSms: 412, usedMinutes: 112, resetsAt: "2026-12-01T00:00:00Z", storedSms: 1000, storedMinutes: 100 },
    );
    expect(has(w, "q-minutes-below")).toBe(false);
    await w.get('[data-testid="q-minutes"]').setValue("90");
    expect(text(w, "q-minutes-below")).toBe(
      "Below this month's use (112 minutes): calls on this instance's provider stop as soon as you save, until 1 December, 00:00 UTC.",
    );
    await w.get('[data-testid="q-minutes"]').setValue("100");
    expect(has(w, "q-minutes-below")).toBe(false);
  });

  it("1r · without storedSms / storedMinutes the typed value alone decides", () => {
    const { w } = host({ sms: "1", minutes: "100" }, { usedSms: 1, usedMinutes: 112, resetsAt: "2026-12-01T00:00:00Z" });
    expect(has(w, "q-minutes-below")).toBe(true);
  });

  it("1u · no 1r line while the use is unknown", () => {
    const { w } = host({ sms: "300", minutes: "1" }, { usedSms: null, usedMinutes: null });
    expect(has(w, "q-sms-below")).toBe(false);
    expect(has(w, "q-minutes-below")).toBe(false);
  });

  it("1o′ · the call-minute line under the minutes field only; disabled fields (1t-2)", () => {
    const { w } = host({ sms: "", minutes: "" }, { minutesHint: "Phone alerts are off: nothing is texted or called, and nothing is counted.", disabled: true });
    expect(text(w, "q-minutes-hint")).toBe("Phone alerts are off: nothing is texted or called, and nothing is counted.");
    expect(w.findAll("[data-testid$='-hint']")).toHaveLength(1);
    expect(w.get('[data-testid="q-sms"]').attributes("disabled")).toBeDefined();
    expect(w.get('[data-testid="q-minutes"]').attributes("disabled")).toBeDefined();
  });
});
