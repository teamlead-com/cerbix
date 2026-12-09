import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import SlaView from "@/views/SlaView.vue";

// iter-0232 round 3 (follow-up, rule 3): the SLA page took the project SLA, the monitors, the
// maintenance windows and each monitor's SLA as `res.data ?? []` / `res.data?.windows ?? []` with no
// judgement. A refused read — a non-2xx with or without a body, a 2xx without one — drew "No monitors in
// this project yet.", objectives shown as unset and no maintenance. Each is now the page's read error; a
// JSON `null` list is still an empty list.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot /><slot name='actions' /></div>" } }));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));
const ws = reactive({
  init: () => Promise.resolve(),
  orgId: "oA",
  projectId: "pA",
  orgName: "Acme",
  projectName: "alpha",
  projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
  transitionPending: false,
});
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => ws }));

type Answer = () => Promise<unknown>;
const ok = (data: unknown): Answer => () => Promise.resolve({ data, response: { ok: true, status: 200 } });
const REFUSALS: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["an empty-text 502", () => Promise.resolve({ error: "", response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];
const PROJECT_SLA = "/api/v1/projects/{projectID}/sla";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const MAINT = "/api/v1/projects/{projectID}/maintenance";
const MONITOR_SLA = "/api/v1/monitors/{monitorID}/sla";

function serve(over: Record<string, Answer>) {
  const routes: Record<string, Answer> = {
    [PROJECT_SLA]: ok({ windows: [] }),
    [MONITORS]: ok([{ id: "mon-1", name: "checkout-api", type: "http", interval_seconds: 30 }]),
    [MAINT]: ok([]),
    [MONITOR_SLA]: ok({ windows: [] }),
    ...over,
  };
  apiMock.GET.mockImplementation((path: string) => (routes[path] ?? ok([]))());
}

let w: VueWrapper | null = null;
const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});
async function mountView() {
  w = mount(SlaView);
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
  return w;
}

describe("SlaView: a refused read is the page's read error (iter-0232 round 3, rule 3)", () => {
  for (const path of [PROJECT_SLA, MONITORS, MAINT, MONITOR_SLA]) {
    for (const [name, answer] of REFUSALS) {
      it(`${path}: ${name}`, async () => {
        serve({ [path]: answer });
        await mountView();
        expect(unhandled).toEqual([]);
        expect(w!.text()).toContain("Could not load SLA data.");
        expect(w!.text()).not.toContain("No monitors in this project yet.");
        expect(w!.text()).not.toContain("Failed to fetch");
      });
    }
  }

  it("JSON null lists are empty lists", async () => {
    serve({ [MONITORS]: ok(null), [MAINT]: ok(null) });
    await mountView();
    expect(w!.text()).not.toContain("Could not load SLA data.");
    expect(w!.text()).toContain("No monitors in this project yet.");
  });
});
