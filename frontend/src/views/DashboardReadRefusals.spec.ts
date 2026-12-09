import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { beforeEach, describe, expect, it, vi } from "vitest";

import DashboardView from "@/views/DashboardView.vue";

// iter-0232 round 2 (defect 1 of round 1's outside list): the Dashboard's three project reads — the
// monitors, the project SLA and the project availability — were judged by `.error` alone. A refusal
// without a body (openapi-fetch gives `error: undefined` for it) or a 2xx without a body then read as an
// empty answer, and the Dashboard said "No monitors in this project yet." of a project it could not read.
// A refused read — any non-2xx, a 2xx without the body the read needs, a rejected request — is a read
// error, shown in the Dashboard's existing error panel.

const apiMock = vi.hoisted(() => ({ GET: vi.fn() }));
const workspaceMock = vi.hoisted(() => ({
  orgs: [{ id: "o1", name: "Acme" }],
  projects: [{ id: "p1", name: "prod" }],
  orgId: "o1",
  projectId: "p1",
  orgName: "Acme",
  projectName: "prod",
  loaded: true,
  transitionPending: false,
  transitionError: "",
  init: vi.fn(() => Promise.resolve()),
}));
const ws = reactive(workspaceMock);

vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ query: {} }),
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => ws }));
vi.mock("@/stores/session", () => ({
  // A viewer: no create rights, so the empty project would say "Ask an editor or admin…".
  useSession: () => ({ user: { id: "u1" }, isGlobalAdmin: false, isOrgAdmin: () => false, canProjectWrite: () => false }),
}));
vi.mock("@/stores/ui", () => ({ useUi: () => ({ openCreate: vi.fn() }) }));
vi.mock("@/stores/live", () => ({ useLive: () => ({ connect: vi.fn(), statuses: {} }) }));
vi.mock("@/components/AppShell.vue", () => ({ default: { template: "<main><slot name=\"actions\" /><slot /></main>" } }));
vi.mock("@/components/Kpi.vue", () => ({ default: { props: ["label", "value"], template: "<div />" } }));
vi.mock("@/components/MonitorCard.vue", () => ({ default: { props: ["monitor"], template: "<div />" } }));

const MONITORS = "/api/v1/projects/{projectID}/monitors";
const SLA = "/api/v1/projects/{projectID}/sla";
const AVAIL = "/api/v1/projects/{projectID}/availability";

type Answer = () => Promise<unknown>;
const ok = (data: unknown): Answer => () => Promise.resolve({ data, response: { ok: true, status: 200 } });
const good: Record<string, Answer> = {
  [MONITORS]: ok([]),
  [SLA]: ok({ windows: [] }),
  [AVAIL]: ok([]),
};

const refusals: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["a 502 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];
const reads: [string, string][] = [
  [MONITORS, "Could not load monitors."],
  [SLA, "Could not load project SLA."],
  [AVAIL, "Could not load project availability."],
];

beforeEach(() => {
  localStorage.clear();
  // The account's guide is dismissed so the panel below is what the Dashboard shows.
  localStorage.setItem("cerbix.onboarding.dismissed.u1.project.p1", "1");
});

async function mountWith(path: string, answer: Answer) {
  const unhandled: unknown[] = [];
  const onRejection = (e: PromiseRejectionEvent | unknown) => unhandled.push(e);
  process.on("unhandledRejection", onRejection);
  apiMock.GET.mockReset().mockImplementation((p: string) => (p === path ? answer() : (good[p] ?? ok([]))()));
  const w = mount(DashboardView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  await flushPromises();
  process.off("unhandledRejection", onRejection);
  return { w, unhandled };
}

describe("Dashboard — a refused project read is a read error, not an empty project", () => {
  for (const [path, sentence] of reads) {
    for (const [what, answer] of refusals) {
      it(`${path}: ${what}`, async () => {
        const { w, unhandled } = await mountWith(path, answer);
        expect(w.text(), "not an empty project").not.toContain("No monitors in this project yet.");
        expect(w.find('[data-testid="dashboard-empty"]').exists(), "no empty-state panel").toBe(false);
        const err = w.find('[data-testid="dashboard-error"]');
        expect(err.exists(), "the error panel").toBe(true);
        expect(err.text()).toContain(sentence);
        expect(err.text(), "no browser text").not.toContain("Failed to fetch");
        expect(unhandled).toEqual([]);
      });
    }
  }

  it("the server's sentence is kept when the refusal carries one", async () => {
    const { w } = await mountWith(MONITORS, () =>
      Promise.resolve({ error: { error: "project not found" }, response: { ok: false, status: 404 } }),
    );
    expect(w.get('[data-testid="dashboard-error"]').text()).toContain("project not found");
  });

  it("an empty project that was read is still an empty project", async () => {
    const { w } = await mountWith(MONITORS, ok([]));
    expect(w.find('[data-testid="dashboard-error"]').exists()).toBe(false);
    expect(w.text()).toContain("No monitors in this project yet.");
  });

  // A list the server encodes from an empty Go slice is the JSON body `null`: a body, read, and empty.
  // The E2E onboarding test caught the Dashboard taking the availability of a new project, `200 null`,
  // for a refused read (iter-0232 round 2).
  for (const path of [MONITORS, AVAIL]) {
    it(`${path}: a 200 whose body is null is an empty list, not a refusal`, async () => {
      const { w } = await mountWith(path, ok(null));
      expect(w.find('[data-testid="dashboard-error"]').exists(), "no error panel").toBe(false);
      expect(w.text()).toContain("No monitors in this project yet.");
    });
  }
});
