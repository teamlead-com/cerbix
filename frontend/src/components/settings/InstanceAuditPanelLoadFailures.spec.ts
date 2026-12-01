import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import InstanceAuditPanel from "@/components/settings/InstanceAuditPanel.vue";

// iter-0230 (D-0295) E, the instance audit trail. Its read had no catch (the mount's try/finally only
// ended "Loading…"), and only an `error` answer counted as a failure: a rejected read, or a refusal with
// an empty body (the client then answers no `error`), was drawn as "No instance-level actions recorded
// yet.", and a rejected "Show more" was an unhandled rejection. Every failure is now said in the panel's
// existing error line, and the rows of a window that could not be read are not kept; only the newest
// read is applied. The subtitle no longer claims the trail is global-admin actions only: it also holds a
// person's own account (user.kind_human, user.phone.*), which names no organization.
const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number) => ({ data: undefined, error: { error: "database unavailable" }, response: { ok: false, status } });
const emptyFail = (status: number) => ({ data: undefined, error: undefined, response: { ok: false, status } });
const entries = (n: number) =>
  Array.from({ length: n }, (_, i) => ({ id: `a${i}`, org_id: "", action: "user.global_admin", target: `t${i}`, actor_name: "Grace Hopper", via_token: false, created_at: new Date().toISOString() }));

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}
const FAILED = "Could not load the instance audit trail.";
const errorLine = (w: VueWrapper) => w.find('[data-testid="instance-audit-error"]');

let w: VueWrapper | null = null;
beforeEach(() => {
  apiMock.GET.mockReset();
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});

describe("InstanceAuditPanel: a failed read is an error, never an empty trail (iter-0230 E)", () => {
  const failures: { name: string; read: () => Promise<unknown> }[] = [
    { name: "rejected (fetch threw)", read: () => Promise.reject(new TypeError("Failed to fetch")) },
    { name: "refused with 500", read: async () => fail(500) },
    { name: "refused with an empty 502", read: async () => emptyFail(502) },
  ];
  for (const f of failures) {
    it(`the first read ${f.name}: the error line, no empty trail`, async () => {
      apiMock.GET.mockImplementation(f.read);
      w = mount(InstanceAuditPanel);
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(errorLine(w).exists(), "the error line").toBe(true);
      expect(errorLine(w).text()).toBe(FAILED);
      expect(w.text(), "no claim that nothing was recorded").not.toContain("No instance-level actions recorded yet.");
      expect(w.text(), "no endless Loading…").not.toContain("Loading…");
    });

    it(`Show more ${f.name}: the error line, and the narrower window's rows are not kept`, async () => {
      apiMock.GET.mockImplementationOnce(async () => ok(entries(30))).mockImplementationOnce(f.read);
      w = mount(InstanceAuditPanel);
      await settle();
      expect(w.findAll('[data-testid="audit-row"]')).toHaveLength(30);
      await w.get('[data-testid="audit-more"]').trigger("click");
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(errorLine(w).exists(), "the error line").toBe(true);
      expect(errorLine(w).text()).toBe(FAILED);
      expect((w.vm as unknown as { entries: unknown[] }).entries, "rows cleared").toEqual([]);
    });
  }

  it("an older read failing after a newer one answered is dropped", async () => {
    let releaseOlder: (e: unknown) => void = () => undefined;
    apiMock.GET.mockImplementationOnce(async () => ok(entries(30)))
      .mockImplementationOnce(() => new Promise((_r, reject) => (releaseOlder = reject)))
      .mockImplementationOnce(async () => ok(entries(120)));
    w = mount(InstanceAuditPanel);
    await settle();
    await w.get('[data-testid="audit-more"]').trigger("click"); // 100, held
    await flushPromises();
    (w.vm as unknown as { more: () => Promise<void> }).more(); // 500, answers
    await settle();
    expect(w.findAll('[data-testid="audit-row"]')).toHaveLength(120);
    releaseOlder(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(errorLine(w).exists(), "the older failure is not shown over the newer answer").toBe(false);
    expect(w.findAll('[data-testid="audit-row"]')).toHaveLength(120);
  });
});

describe("InstanceAuditPanel: the subtitle says what the trail holds (iter-0230)", () => {
  it("names people's own accounts beside the global-admin actions", async () => {
    apiMock.GET.mockResolvedValue(ok([]));
    w = mount(InstanceAuditPanel);
    await settle();
    expect(w.text()).toContain("global-admin actions and people's own accounts · no organization");
  });
});
