import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";

import MonitorDetailView from "@/views/MonitorDetailView.vue";

// iter-0223 review 1, finding 6: the monitor page's load() awaited its reads bare, so a transport
// error (a rejected read, or a rejected workspace read) left `loading` on for good — the Recent checks
// table never said "none recorded". It now ends the loading on any failure, and only the current load
// owns the flag: an older load that fails after a newer one started changes nothing.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { id: "mon1" }, query: {} }),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true, canOrgWrite: () => true }),
}));
vi.mock("@/stores/live", () => ({
  useLive: () => ({ connect: () => {}, statuses: {} as Record<string, string> }),
}));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
// What the workspace read answers; a test may make it reject.
const initImpl = vi.hoisted(() => ({ fn: () => Promise.resolve() as Promise<void> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({
          init: () => initImpl.fn(),
          orgId: "oA",
          projectId: "pA",
          orgName: "Acme",
          projectName: "alpha",
          projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
          transitionPending: false,
          transitionError: "",
        });
      }
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
const ws = () => wsHolder.value as Obj;

const MONITOR = "/api/v1/monitors/{monitorID}";
const ok = (data: unknown) => ({ data, error: undefined });
const monitorFixture = () => ({
  id: "mon1",
  project_id: "pA",
  name: "checkout-http",
  type: "http",
  status: "up",
  enabled: true,
  interval_seconds: 60,
  management: { source: "ui" },
});
function answer(path: string): unknown {
  if (path === MONITOR) return ok(monitorFixture());
  if (path === "/api/v1/monitors/{monitorID}/sla") return ok({ windows: [] });
  return ok([]);
}

// Monitor reads the test holds: each one is settled by hand, in the order the test chooses.
let heldMonitorReads: Array<{ resolve: (v: unknown) => void; reject: (e: unknown) => void }> = [];
let holdMonitorReads = false;

/** The Recent checks table says "none recorded" only once a load has finished: it reads `loading`. */
const loadedEmpty = (w: ReturnType<typeof mount>) =>
  w.findAll('td[colspan="5"]').some((td) => td.text() === "No checks recorded yet.");

async function mountView() {
  const wrapper = mount(MonitorDetailView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return wrapper;
}

beforeEach(() => {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  wsHolder.value = null;
  initImpl.fn = () => Promise.resolve();
  heldMonitorReads = [];
  holdMonitorReads = false;
  apiMock.GET.mockImplementation((path: string) => {
    if (path === MONITOR && holdMonitorReads) {
      return new Promise((resolve, reject) => heldMonitorReads.push({ resolve, reject }));
    }
    return Promise.resolve(answer(path));
  });
});

describe("a monitor page's load (review 1, finding 6)", () => {
  it("a transport error on the monitor read ends loading", async () => {
    apiMock.GET.mockImplementation((path: string) =>
      path === MONITOR ? Promise.reject(new TypeError("Failed to fetch")) : Promise.resolve(answer(path)),
    );
    const w = await mountView();
    // Review round 2 (finding 2): a failed primary read shows an error block instead of the empty
    // checks card this line asserted in round 1; what it pins — loading ends — is unchanged.
    expect(w.find('[data-testid="monitor-load-error"]').exists(), "a failed read says so").toBe(true);
    expect(w.find('[data-testid="monitor-loading"]').exists(), "a failed read must end the loading").toBe(false);
  });

  it("a rejected ws.init ends loading", async () => {
    initImpl.fn = () => Promise.reject(new Error("workspace read failed"));
    const w = await mountView();
    expect(loadedEmpty(w), "a failed workspace read must end the loading").toBe(true);
  });

  it("an older load that fails after a newer one started does not end the newer one's loading", async () => {
    holdMonitorReads = true;
    const w = await mountView();
    expect(heldMonitorReads).toHaveLength(1);

    // A project switch reloads the page: the newer load is held at its monitor read too.
    Object.assign(ws(), { orgId: "oB", projectId: "pB", projects: [{ id: "pB", name: "beta" }] });
    await nextTick();
    await flushPromises();
    expect(heldMonitorReads).toHaveLength(2);
    const [older, newer] = heldMonitorReads;

    older.reject(new TypeError("Failed to fetch"));
    await flushPromises();
    expect(loadedEmpty(w), "the older load's failure must not end the newer one's loading").toBe(false);

    newer.resolve(ok(monitorFixture()));
    await flushPromises();
    expect(loadedEmpty(w)).toBe(true);
  });
});
