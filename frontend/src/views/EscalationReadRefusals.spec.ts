import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import EscalationView from "@/views/EscalationView.vue";

// iter-0232 round 3 (follow-up, rule 3): the escalation page took its four list reads, and each
// schedule's covers and on-call read, as `res.data ?? []` with no judgement. A refused read — a non-2xx
// with or without a body, a 2xx without a body, a rejected request — drew "No policies yet." / "No
// schedules yet." or no cover; a rejected one ended in the page's error only because Promise.all threw.
// Each refused read is now the page's read error; a JSON `null` list is still an empty list.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));

const FAILED = "Could not load escalation policies and on-call schedules.";
type Answer = () => Promise<unknown>;
const ok = (data: unknown): Answer => () => Promise.resolve({ data, response: { ok: true, status: 200 } });
const REFUSALS: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["an empty-text 502", () => Promise.resolve({ error: "", response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];
const CHANNELS = "/api/v1/projects/{projectID}/notification-channels";
const POLICIES = "/api/v1/projects/{projectID}/escalation-policies";
const SCHEDULES = "/api/v1/projects/{projectID}/oncall-schedules";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const OVERRIDES = "/api/v1/oncall-schedules/{scheduleID}/overrides";
const CURRENT = "/api/v1/oncall-schedules/{scheduleID}/current";
const SCHEDULE = { id: "s1", name: "Primary", shift_seconds: 604800, participants: ["c1"] };

let wrapper: VueWrapper | null = null;
const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);

function serve(over: Record<string, Answer>) {
  const routes: Record<string, Answer> = {
    [CHANNELS]: ok([{ id: "c1", name: "ops-mail", type: "email" }]),
    [POLICIES]: ok([]),
    [SCHEDULES]: ok([SCHEDULE]),
    [MONITORS]: ok([]),
    [OVERRIDES]: ok([]),
    [CURRENT]: ok({ channel_id: "c1" }),
    ...over,
  };
  apiMock.GET.mockImplementation((path: string) => (routes[path] ?? ok([]))());
}

async function mountView() {
  const pinia = createPinia();
  setActivePinia(pinia);
  useWorkspace().$patch({
    orgs: [{ id: "oA", name: "Acme" }],
    orgId: "oA",
    projects: [{ id: "pA1", name: "alpha" }],
    projectId: "pA1",
    projectState: "ready",
    loaded: true,
  });
  useSession().$patch({
    user: { id: "u1", email: "u1@example.test", is_global_admin: false } as never,
    memberships: [{ org_id: "oA", role: "org_admin" } as never],
  });
  wrapper = mount(EscalationView, { global: { plugins: [pinia], stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
  return wrapper;
}

beforeEach(() => {
  localStorage.clear();
  for (const f of Object.values(apiMock)) f.mockReset();
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  wrapper?.unmount();
  wrapper = null;
});

describe("EscalationView: a refused read is a read error, never an empty list (iter-0232 round 3, rule 3)", () => {
  for (const [path, empty] of [
    [CHANNELS, "ops-mail"],
    [POLICIES, "No policies yet."],
    [SCHEDULES, "No schedules yet."],
    [MONITORS, ""],
    [OVERRIDES, ""],
    [CURRENT, ""],
  ] as const) {
    for (const [name, answer] of REFUSALS) {
      it(`${path}: ${name}`, async () => {
        serve({ [path]: answer });
        const w = await mountView();
        expect(unhandled, "no unhandled rejection").toEqual([]);
        expect(w.text()).toContain(FAILED);
        expect(w.text(), "no empty list in its place").not.toContain("No policies yet.");
        expect(w.text()).not.toContain("No schedules yet.");
        if (empty === "ops-mail") expect(w.text()).not.toContain("Failed to fetch");
      });
    }
  }

  it("a JSON null list is an empty list, not a refusal", async () => {
    serve({ [POLICIES]: ok(null), [SCHEDULES]: ok(null) });
    const w = await mountView();
    expect(w.text()).not.toContain(FAILED);
    expect(w.text()).toContain("No policies yet.");
    expect(w.text()).toContain("No schedules yet.");
  });
});
