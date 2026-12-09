import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import NewMonitorView from "@/views/NewMonitorView.vue";

// iter-0232 round 3 (follow-up, rule 3): the monitor form's reads were taken without a judgement.
// - Editing: the monitor read said "Monitor not found." for ANY failure — a 500, an empty 502, a 200
//   without a body — and a rejected read was an unhandled rejection; the form of defaults then stood
//   under a Save that could write it over the monitor once a name was typed.
// - The project's channels, escalation policies, monitors and the monitor's linked channels were
//   `res.data ?? []`: a refused read offered no channel, no policy, no dependency as if there were none.
// Now only a 404 is "Monitor not found."; any other failure says the monitor could not be loaded and
// Save stays off; a refused list read is said in the form's error line. A JSON `null` list is empty.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routeState = vi.hoisted(() => ({ params: {} as Record<string, string>, query: {} as Record<string, string> }));
vi.mock("vue-router", () => ({
  useRoute: () => routeState,
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" } }));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true, isOrgAdmin: () => true, isGlobalAdmin: false }) }));
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ load: () => Promise.resolve() }) }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  const ws = reactive({
    init: () => Promise.resolve(), orgId: "oA", projectId: "pA", orgName: "Acme", projectName: "alpha",
    projects: [{ id: "pA", name: "alpha", slug: "alpha" }], transitionPending: false, transitionError: "",
  });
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
const MONITOR = "/api/v1/monitors/{monitorID}";
const LINKS = "/api/v1/monitors/{monitorID}/notifications";
const CHANNELS = "/api/v1/projects/{projectID}/notification-channels";
const POLICIES = "/api/v1/projects/{projectID}/escalation-policies";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const THE_MONITOR = { id: "mon1", project_id: "pA", name: "checkout-api", type: "http", target: "https://example.test/", interval_seconds: 60, timeout_seconds: 10, retries: 0, enabled: true, management: { source: "ui" } };

function serve(over: Record<string, Answer>) {
  const routes: Record<string, Answer> = {
    [MONITOR]: ok(THE_MONITOR),
    [LINKS]: ok([]),
    [CHANNELS]: ok([{ id: "ch1", name: "ops-mail", type: "email" }]),
    [POLICIES]: ok([]),
    [MONITORS]: ok([]),
    "/api/v1/projects/{projectID}/secrets": ok([]),
    "/api/v1/regions": ok({ regions: [{ name: "core", live: true }] }),
    "/api/v1/monitor-defaults": ok({}),
    ...over,
  };
  apiMock.GET.mockImplementation((path: string) => (routes[path] ?? ok([]))());
}

let w: VueWrapper | null = null;
const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  routeState.params = {};
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});
async function mountView() {
  w = mount(NewMonitorView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  for (let i = 0; i < 3; i++) {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
  }
  return w;
}
const submit = () => w!.get('button[type="submit"]');

describe("NewMonitorView editing: the monitor read (iter-0232 round 3, rule 3)", () => {
  it("a 404 is 'Monitor not found.'", async () => {
    routeState.params = { id: "mon1" };
    serve({ [MONITOR]: () => Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } }) });
    await mountView();
    expect(w!.text()).toContain("Monitor not found.");
  });

  for (const [name, answer] of REFUSALS) {
    it(`${name}: the monitor could not be loaded, never "not found", and Save stays off`, async () => {
      routeState.params = { id: "mon1" };
      serve({ [MONITOR]: answer });
      await mountView();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w!.text()).toContain("Could not load the monitor.");
      expect(w!.text()).not.toContain("Monitor not found.");
      expect(w!.text()).not.toContain("Failed to fetch");
      // A name typed into the form of defaults does not make it savable over the monitor.
      await w!.find('input[placeholder]').setValue("typed-name");
      expect(submit().attributes("disabled"), "Save stays off").toBeDefined();
    });

    it(`the linked channels, ${name}: said`, async () => {
      routeState.params = { id: "mon1" };
      serve({ [LINKS]: answer });
      await mountView();
      expect(unhandled).toEqual([]);
      expect(w!.text()).toContain("Could not load the channels linked to this monitor.");
    });
  }
});

describe("NewMonitorView: the project's lists (iter-0232 round 3, rule 3)", () => {
  for (const [path, said] of [
    [CHANNELS, "Could not load the notification channels."],
    [POLICIES, "Could not load the escalation policies."],
    [MONITORS, "Could not load the project's monitors."],
  ] as const) {
    for (const [name, answer] of REFUSALS) {
      it(`${path}: ${name}`, async () => {
        serve({ [path]: answer });
        await mountView();
        expect(unhandled, "no unhandled rejection").toEqual([]);
        expect(w!.text()).toContain(said);
        expect(w!.text()).not.toContain("Failed to fetch");
      });
    }
  }

  it("JSON null lists are empty lists, nothing is said", async () => {
    serve({ [CHANNELS]: ok(null), [POLICIES]: ok(null), [MONITORS]: ok(null) });
    await mountView();
    expect(w!.text()).not.toContain("Could not load");
  });
});
