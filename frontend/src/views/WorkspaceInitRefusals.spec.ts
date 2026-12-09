import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import * as apiResult from "@/lib/apiResult";
import ChangeCompareView from "@/views/ChangeCompareView.vue";
import DashboardView from "@/views/DashboardView.vue";
import GateDecisionView from "@/views/GateDecisionView.vue";
import GateDecisionsView from "@/views/GateDecisionsView.vue";
import GateOverridesView from "@/views/GateOverridesView.vue";
import IncidentRefView from "@/views/IncidentRefView.vue";
import MonitorDetailView from "@/views/MonitorDetailView.vue";
import NewIncidentView from "@/views/NewIncidentView.vue";
import NewMonitorView from "@/views/NewMonitorView.vue";
import ServiceChangesView from "@/views/ServiceChangesView.vue";

// iter-0232 round 4, item 13: a failed `ws.init()` — the workspace store's read of the organizations and
// projects — reached the person as the browser's words ("Failed to fetch", via the store's error or the
// caught error's message), or was an unhandled rejection under an empty state ("No decisions between …",
// an empty form, an empty 90-day strip). Each page that awaits it now says the failure in the place it
// already shows its errors, in the store's sentence (or "Could not load the workspace."), and draws no
// empty state as if the read had answered.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routeState = vi.hoisted(() => ({ params: {} as Record<string, string>, query: {} as Record<string, string> }));
vi.mock("vue-router", () => ({
  useRoute: () => routeState,
  useRouter: () => ({ push: vi.fn(() => Promise.resolve()), replace: vi.fn(() => Promise.resolve()) }),
  isNavigationFailure: () => false,
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" } }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({
    user: { id: "u1" },
    isGlobalAdmin: true,
    memberships: [],
    isOrgAdmin: () => true,
    canProjectWrite: () => true,
    canProjectAdmin: () => true,
    canOrgWrite: () => true,
  }),
}));
vi.mock("@/stores/live", () => ({ useLive: () => ({ connect: () => {}, statuses: {} as Record<string, string> }) }));
vi.mock("@/stores/ui", () => ({ useUi: () => ({ openCreate: vi.fn(), notice: vi.fn(), setNotice: vi.fn() }) }));
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ load: () => Promise.resolve() }) }));

// The workspace store as the pages see it: `init()` rejects. The rest of the module (its helpers) is the
// real one.
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async (importOriginal) => {
  const actual = await importOriginal<Record<string, unknown>>();
  return { ...actual, useWorkspace: () => wsHolder.value };
});

const BROWSER = "Failed to fetch";
const STORE_SENTENCE = "Could not load organizations.";
// The store throws a UserFacingError carrying its own sentence; a TypeError is the rejected request the
// store used to pass on as it was.
const SAID = (apiResult as Record<string, unknown>).UserFacingError as (new (m: string) => Error) | undefined;
const FAILURES: [string, () => Error, string][] = [
  ["a rejected request (the browser's words)", () => new TypeError(BROWSER), "Could not load the workspace."],
  ["the store's own sentence", () => (SAID ? new SAID(STORE_SENTENCE) : new Error(STORE_SENTENCE)), STORE_SENTENCE],
];

function workspace(failure: () => Error) {
  wsHolder.value = reactive({
    init: vi.fn(() => Promise.reject(failure())),
    orgs: [],
    projects: [],
    orgId: "",
    projectId: "",
    orgName: "",
    projectName: "",
    loading: false,
    loaded: false,
    transitionPending: false,
    transitionError: "",
    transition: { pendingOrgId: "", generation: 1, error: "", failedOrgId: "" },
    selectOrg: vi.fn(() => Promise.resolve(false)),
    selectProject: vi.fn(() => false),
    loadProjects: vi.fn(() => Promise.resolve(true)),
  });
}

const okAnswer = (data: unknown) => Promise.resolve({ data, response: { ok: true, status: 200 } });
const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  apiMock.GET.mockImplementation(() => okAnswer([]));
  routeState.params = {};
  routeState.query = {};
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => process.off("unhandledRejection", onUnhandled));

async function settle() {
  for (let i = 0; i < 4; i++) {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
  }
}
async function mountView(view: unknown) {
  const w = mount(view as Parameters<typeof mount>[0], { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await settle();
  return w;
}

type Case = {
  name: string;
  view: unknown;
  setup?: () => void;
  /** Where the page says it. */
  place: string;
  /** What must not be drawn as if the read had answered. */
  empty?: string[];
  /** The page's own sentence for an error that carries none for the person (default: the store's). */
  fallback?: string;
};

const CASES: Case[] = [
  {
    name: "DashboardView",
    view: DashboardView,
    place: '[data-testid="dashboard-error"]',
    empty: ['[data-testid="dashboard-empty"]'],
    fallback: "Could not verify the selected workspace.",
  },
  { name: "GateDecisionsView", view: GateDecisionsView, place: '[data-testid="gate-decisions-error"]', empty: ['[data-testid="gate-decisions-empty"]'] },
  {
    name: "ServiceChangesView",
    view: ServiceChangesView,
    setup: () => (routeState.params = { id: "svc1" }),
    place: '[data-testid="changes-view-error"]',
    empty: ['[data-testid="changes-view-empty"]'],
  },
  {
    name: "ChangeCompareView",
    view: ChangeCompareView,
    setup: () => {
      routeState.params = { id: "svc1" };
      routeState.query = { source: "ci", external_id: "r1" };
    },
    place: '[data-testid="compare-error"]',
  },
  { name: "GateDecisionView", view: GateDecisionView, setup: () => (routeState.params = { id: "dec1" }), place: '[data-testid="gate-decision-error"]' },
  {
    name: "GateOverridesView",
    view: GateOverridesView,
    setup: () => (routeState.params = { id: "svc1" }),
    place: '[data-testid="gate-overrides-error"]',
    empty: ['[data-testid="gate-overrides-empty"]'],
  },
  { name: "NewIncidentView", view: NewIncidentView, place: "form" },
  { name: "NewMonitorView", view: NewMonitorView, place: "form" },
];

describe("a failed workspace read is said, never in the browser's words (iter-0232 round 4, item 13)", () => {
  for (const c of CASES) {
    for (const [how, failure, sentence] of FAILURES) {
      it(`${c.name}: ${how}`, async () => {
        workspace(failure);
        c.setup?.();
        const w = await mountView(c.view);
        expect(unhandled, "no unhandled rejection").toEqual([]);
        expect(w.text()).not.toContain(BROWSER);
        expect(w.find(c.place).exists(), `${c.place} is on the page`).toBe(true);
        expect(w.find(c.place).text()).toContain(sentence === STORE_SENTENCE ? sentence : (c.fallback ?? sentence));
        for (const e of c.empty ?? []) {
          if (e.startsWith("[")) expect(w.find(e).exists(), `no ${e}`).toBe(false);
          else expect(w.text(), `no "${e}"`).not.toContain(e);
        }
        w.unmount();
      });
    }
  }

  // The Dashboard's second door: the workspace's standing error, shown as it is kept by the store.
  it("DashboardView shows the workspace's standing error as the store keeps it", async () => {
    workspace(() => new TypeError(BROWSER));
    (wsHolder.value as { transitionError: string }).transitionError = "Could not load projects for the selected organization.";
    const w = await mountView(DashboardView);
    expect(w.text()).toContain("Could not load projects for the selected organization.");
    w.unmount();
  });

  it("MonitorDetailView names the extras it could not read, never draws them empty", async () => {
    for (const [, failure, ] of FAILURES) {
      workspace(failure);
      routeState.params = { id: "mon1" };
      const MONITOR = { id: "mon1", project_id: "pA", name: "checkout-api", type: "http", target: "https://x", status: "up", enabled: true, interval_seconds: 60, management: { source: "ui" }, escalation_policy_id: "pol1" };
      apiMock.GET.mockImplementation((path: string) => {
        if (path === "/api/v1/monitors/{monitorID}") return okAnswer(MONITOR);
        if (path === "/api/v1/monitors/{monitorID}/sla") return okAnswer({ windows: [] });
        return okAnswer([]);
      });
      const w = await mountView(MonitorDetailView);
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w.text()).not.toContain(BROWSER);
      expect(w.find('[data-testid="monitor-extras-error"]').exists(), "the extras line").toBe(true);
      expect(w.get('[data-testid="monitor-extras-error"]').text()).toBe(
        "Could not load this monitor's 90-day availability, open incident, dependencies, escalation policy.",
      );
      expect(w.find('[data-testid="monitor-load-error"]').exists(), "the primary cards stay").toBe(false);
      w.unmount();
    }
  });

  it("IncidentRefView says the incident's organization could not be opened, in the store's words", async () => {
    workspace(() => new TypeError(BROWSER));
    routeState.params = { ref: "X7K2P9QM" };
    apiMock.GET.mockImplementation(() => okAnswer({ incident_id: "i1", org_id: "o1", project_id: "p1" }));
    const w = await mountView(IncidentRefView);
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(w.text()).not.toContain(BROWSER);
    expect(w.text()).toContain("Could not load the workspace.");
    w.unmount();
  });
});
