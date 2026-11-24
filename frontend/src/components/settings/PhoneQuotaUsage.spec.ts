import { type VueWrapper, mount } from "@vue/test-utils";
import { describe, expect, it } from "vitest";

import PhoneQuotaUsage from "@/components/settings/PhoneQuotaUsage.vue";

// FR-041c §6.1, mock 1o–1s, 1u, 10a/10b/10j: the read-out of one scope's usage. Every state is drawn
// from the props alone — the server's counters — and the failed read says it is not zero.

type Counter = { used: number; limit: number | null; warned: 80 | 100 | null };
const c = (used: number, limit: number | null, warned: 80 | 100 | null = null): Counter => ({ used, limit, warned });
const usage = (sms: Counter, min: Counter) => ({
  month: "2026-11",
  resets_at: "2026-12-01T00:00:00Z",
  sms_segments: sms,
  call_minutes: min,
});

const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
const text = (w: VueWrapper, id: string) => norm(w.get(`[data-testid="${id}"]`).text());

function mountUsage(props: Record<string, unknown>) {
  return mount(PhoneQuotaUsage, { props: { usage: null, scopeLabel: "this instance", ...props } });
}

describe("PhoneQuotaUsage", () => {
  it("1o · under 80 %: accent bars, counts and the UTC footer", () => {
    const w = mountUsage({ usage: usage(c(412, 1000), c(37, 120)) });
    expect(text(w, "quota-usage-sms_segments-line")).toBe("this instance · limit 1,000");
    expect(text(w, "quota-usage-sms_segments-count")).toBe("412 of 1,000");
    expect(text(w, "quota-usage-call_minutes-count")).toBe("37 of 120");
    expect(w.get('[data-testid="quota-usage-sms_segments"]').attributes("data-tone")).toBe("ok");
    const fill = w.get('[data-testid="quota-usage-sms_segments-fill"]');
    expect(fill.classes()).toContain("bg-accent");
    expect(fill.attributes("style")).toContain("width: 41.2%");
    expect(text(w, "quota-usage-month")).toBe("November 2026 · UTC");
    expect(text(w, "quota-usage-resets")).toBe("resets 1 December, 00:00 UTC");
    expect(text(w, "quota-usage-warnings")).toBe("warnings this month: none");
    expect(has(w, "quota-usage-refused")).toBe(false);
  });

  it("1p · warned at 80 %: degraded bar and number, the warning in the footer", () => {
    const w = mountUsage({ usage: usage(c(830, 1000, 80), c(54, 120)) });
    expect(w.get('[data-testid="quota-usage-sms_segments"]').attributes("data-tone")).toBe("warn");
    expect(w.get('[data-testid="quota-usage-sms_segments-fill"]').classes()).toContain("bg-degraded");
    expect(w.get('[data-testid="quota-usage-sms_segments-count"] b').classes()).toContain("text-degraded");
    expect(w.get('[data-testid="quota-usage-call_minutes-fill"]').classes()).toContain("bg-accent");
    expect(text(w, "quota-usage-warnings")).toBe("warnings this month: SMS 80 %");
    expect(has(w, "quota-usage-refused")).toBe(false);
  });

  it("1q · warned 100 %: limit reached and over the limit, full down bars, never capped, the refuse box", () => {
    const w = mountUsage({ usage: usage(c(1000, 1000, 100), c(112, 100, 100)) });
    expect(text(w, "quota-usage-sms_segments-count")).toBe("1,000 of 1,000 · limit reached");
    expect(text(w, "quota-usage-call_minutes-count")).toBe("112 of 100 · over the limit");
    for (const k of ["sms_segments", "call_minutes"]) {
      const fill = w.get(`[data-testid="quota-usage-${k}-fill"]`);
      expect(fill.classes()).toContain("bg-down");
      expect(fill.attributes("style")).toContain("width: 100%");
    }
    expect(text(w, "quota-usage-warnings")).toBe("warnings this month: SMS 100 %, minutes 100 %");
    expect(text(w, "quota-usage-refused")).toMatch(/^Monthly limits reached\. Until 1 December, 00:00 UTC or a higher limit, nothing is texted or called through this instance's provider/);
  });

  it("1s · no limit: dashed empty tracks, 'used · no limit', no warnings without a limit; zeros keep the rows", () => {
    const w = mountUsage({ usage: usage(c(412, null), c(0, null)) });
    expect(w.get('[data-testid="quota-usage-sms_segments-bar"]').attributes("data-bar")).toBe("nolimit");
    expect(w.get('[data-testid="quota-usage-sms_segments-bar"]').classes()).toContain("border-dashed");
    expect(has(w, "quota-usage-sms_segments-fill")).toBe(false);
    expect(text(w, "quota-usage-sms_segments-line")).toBe("this instance · no limit");
    expect(text(w, "quota-usage-sms_segments-count")).toBe("412 used · no limit");
    expect(text(w, "quota-usage-call_minutes-count")).toBe("0 used · no limit");
    expect(text(w, "quota-usage-warnings")).toBe("warnings: none without a limit");
    expect(has(w, "quota-usage-refused")).toBe(false);
  });

  it("a re-read keeps the earlier answer drawn; Try again is disabled while a read runs", () => {
    const w = mountUsage({ loading: true, usage: usage(c(412, 1000), c(37, 120)) });
    expect(text(w, "quota-usage-sms_segments-count")).toBe("412 of 1,000");
    expect(has(w, "quota-usage-loading")).toBe(false);
    const again = mountUsage({ loading: true, failed: true });
    expect(again.get('[data-testid="quota-usage-retry"]').attributes("disabled")).toBeDefined();
    expect(text(again, "quota-usage-retry")).toBe("Reading…");
  });

  it("loading: says it is reading, draws no bar and no zero", () => {
    const w = mountUsage({ loading: true });
    expect(text(w, "quota-usage-loading")).toBe("Reading usage…");
    expect(has(w, "quota-usage-sms_segments")).toBe(false);
    expect(has(w, "quota-usage-failed")).toBe(false);
  });

  it("1u · failed: 'this is not zero' with Try again, which emits retry; no bars", async () => {
    const w = mountUsage({ failed: true, usage: usage(c(1, 2), c(1, 2)) });
    expect(norm(w.get('[data-testid="quota-usage-failed"]').text())).toBe("Usage could not be read — this is not zero. Try again");
    expect(w.get('[data-testid="quota-usage-failed"]').classes()).toContain("border-dashed");
    expect(has(w, "quota-usage-sms_segments")).toBe(false);
    await w.get('[data-testid="quota-usage-retry"]').trigger("click");
    expect(w.emitted("retry")).toHaveLength(1);
  });

  it("10a/10b/10j · a project's read: its own scope label, who set the limit, warnings suffix or none, its refuse box", () => {
    const w = mount(PhoneQuotaUsage, {
      props: {
        usage: usage(c(500, 500, 100), c(6, null)),
        scope: "project",
        scopeLabel: "",
        limitNote: "set by the instance's administrator",
        warningsSuffix: ", to this project's admins",
        testid: "project-usage",
      },
    });
    expect(text(w, "project-usage-sms_segments-line")).toBe("limit 500 · set by the instance's administrator");
    expect(text(w, "project-usage-call_minutes-line")).toBe("no limit");
    expect(text(w, "project-usage-warnings")).toBe("warnings this month: SMS 100 %, to this project's admins");
    expect(text(w, "project-usage-refused")).toMatch(/^This project's monthly SMS limit is reached\. /);

    const viewer = mount(PhoneQuotaUsage, {
      props: { usage: usage(c(41, 200), c(6, null)), scope: "project", showWarnings: false, testid: "project-usage" },
    });
    expect(has(viewer, "project-usage-warnings")).toBe(false);
    expect(text(viewer, "project-usage-resets")).toBe("resets 1 December, 00:00 UTC");
  });
});
