import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import MonitorDetailView from "@/views/MonitorDetailView.vue";

// iter-0232 round 3 (follow-up, rule 3): the monitor page's secondary reads — the 90-day availability,
// the project's incidents (the open one), the project's monitors (dependencies), the escalation
// policies (the attached policy's name), the services (the successor picker) and the monitors the
// convert dialog lists — were taken as `res.data ?? []`. A refused read drew an empty 90-day strip, no
// open incident, no dependency, an empty picker; a rejected one silently dropped the rest. Each is now
// said; the primary cards stay.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { id: "mon1" }, query: {} }),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" } }));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true, canOrgWrite: () => true }) }));
vi.mock("@/stores/live", () => ({ useLive: () => ({ connect: () => {}, statuses: {} as Record<string, string> }) }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  const ws = reactive({ init: () => Promise.resolve(), orgId: "oA", projectId: "pA", orgName: "Acme", projectName: "alpha", projects: [], transitionPending: false, transitionError: "" });
  return { useWorkspace: () => ws };
});

type Answer = () => Promise<unknown>;
const ok = (data: unknown): Answer => () => Promise.resolve({ data, response: { ok: true, status: 200 } });
const REFUSALS: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["an empty-text 502", () => Promise.resolve({ error: "", response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];
const MONITOR = {
  id: "mon1", project_id: "pA", name: "checkout-api", type: "composite", target: "", status: "up", enabled: true,
  interval_seconds: 60, timeout_seconds: 10, retries: 0, management: { source: "ui" }, escalation_policy_id: "pol1",
  config: { children: "c1,c2", mode: "all" },
};
const AVAIL = "/api/v1/monitors/{monitorID}/availability";
const INCIDENTS = "/api/v1/projects/{projectID}/incidents";
const PROJECT_MONITORS = "/api/v1/projects/{projectID}/monitors";
const POLICIES = "/api/v1/projects/{projectID}/escalation-policies";
const SERVICES = "/api/v1/projects/{projectID}/services";

function serve(over: Record<string, Answer>) {
  const routes: Record<string, Answer> = {
    "/api/v1/monitors/{monitorID}": ok(MONITOR),
    "/api/v1/monitors/{monitorID}/sla": ok({ windows: [] }),
    "/api/v1/monitors/{monitorID}/heartbeats": ok([]),
    [AVAIL]: ok([]),
    [INCIDENTS]: ok([]),
    [PROJECT_MONITORS]: ok([{ id: "c1", name: "child-one" }, { id: "c2", name: "child-two" }]),
    [POLICIES]: ok([{ id: "pol1", name: "Primary on-call" }]),
    [SERVICES]: ok([]),
    "/api/v1/projects/{projectID}/monitors/{monitorID}/expected-runs": ok({ windows: [] }),
    ...over,
  };
  apiMock.GET.mockImplementation((path: string) => (routes[path] ?? ok([]))());
}

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => process.off("unhandledRejection", onUnhandled));

async function settle() {
  for (let i = 0; i < 3; i++) {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
  }
}
async function mountView() {
  const w = mount(MonitorDetailView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await settle();
  return w;
}

const CASES: [string, string, string][] = [
  [AVAIL, "90-day availability", ""],
  [INCIDENTS, "open incident", ""],
  [PROJECT_MONITORS, "dependencies", ""],
  [POLICIES, "escalation policy", ""],
];

describe("MonitorDetailView: a refused secondary read is said, the primary cards stay (iter-0232 round 3, rule 3)", () => {
  for (const [path, part] of CASES) {
    for (const [name, answer] of REFUSALS) {
      it(`${path}: ${name}`, async () => {
        serve({ [path]: answer });
        const w = await mountView();
        expect(unhandled, "no unhandled rejection").toEqual([]);
        expect(w.get('[data-testid="monitor-extras-error"]').text()).toContain(part);
        expect(w.find('[data-testid="monitor-load-error"]').exists(), "the primary cards stay").toBe(false);
        expect(w.text()).not.toContain("Failed to fetch");
        w.unmount();
      });
    }
  }

  for (const [name, answer] of REFUSALS) {
    it(`the services read (successor picker), ${name}`, async () => {
      serve({ [SERVICES]: answer });
      const w = await mountView();
      expect(unhandled).toEqual([]);
      expect(w.get('[data-testid="lifecycle-error"]').text()).toBe("Could not load the project's services.");
      w.unmount();
    });

    it(`the convert dialog's monitors read, ${name}`, async () => {
      serve({});
      const w = await mountView();
      apiMock.GET.mockImplementation((path: string) => (path === PROJECT_MONITORS ? answer() : ok([])()));
      await w.get('[data-testid="convert-to-service"]').trigger("click");
      await settle();
      expect(unhandled).toEqual([]);
      expect(w.get('[data-testid="lifecycle-error"]').text()).toBe("Could not load the project's monitors.");
      expect(w.text(), "the dialog does not open on names it could not read").not.toContain("child-one");
      w.unmount();
    });
  }

  it("every read answering: no error line", async () => {
    serve({});
    const w = await mountView();
    expect(w.find('[data-testid="monitor-extras-error"]').exists()).toBe(false);
    expect(w.find('[data-testid="lifecycle-error"]').exists()).toBe(false);
    w.unmount();
  });
});
