import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import NavigationLinks from "@/components/NavigationLinks.vue";
import { useWorkspace } from "@/stores/workspace";
import ServicesView from "@/views/ServicesView.vue";

// iter-0223: the sidebar's Services "new" badge reads the workspace store's per-project service count.
// ServicesView records the count it loaded; a list answer that arrives after a switch must not be
// recorded under the project the operator switched TO — the count is probed only once per project,
// so a wrong one stays in the sidebar for the rest of the session.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", async () => {
  const { defineComponent, h } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useRouter: () => ({ push: vi.fn(async () => undefined) }),
    isNavigationFailure: () => false,
    RouterLink: defineComponent({
      name: "RouterLink",
      props: { to: { type: null, default: undefined } },
      setup(_, { slots }) {
        return () => h("a", { href: "#" }, slots.default?.());
      },
    }),
  };
});
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true, isGlobalAdmin: false }),
}));

interface Pending {
  path: string;
  key: string;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
const SERVICES = "/api/v1/projects/{projectID}/services";
function take(key: string): Pending {
  const i = pending.findIndex((p) => p.path === SERVICES && p.key === key);
  if (i < 0) throw new Error(`no pending services read for ${key}`);
  return pending.splice(i, 1)[0];
}

const mounted: VueWrapper[] = [];

function setup() {
  const pinia = createPinia();
  setActivePinia(pinia);
  const ws = useWorkspace();
  ws.$patch({
    orgs: [{ id: "oA", name: "Acme" }],
    orgId: "oA",
    projects: [
      { id: "pA1", name: "alpha" },
      { id: "pA2", name: "beta" },
    ],
    projectId: "pA1",
    projectState: "ready",
    loaded: true,
  });
  const nav = mount(NavigationLinks, { props: { active: "services" }, global: { plugins: [pinia] } });
  const view = mount(ServicesView, {
    global: { plugins: [pinia], stubs: { RouterLink: { template: "<a><slot /></a>" } } },
  });
  mounted.push(nav, view);
  return { ws, nav, view };
}

function servicesLink(nav: VueWrapper) {
  return nav.get('[data-nav-label="Services"]');
}

beforeEach(() => {
  pending = [];
  localStorage.clear();
  apiMock.GET.mockReset();
  apiMock.GET.mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    return new Promise((resolve) => {
      pending.push({ path, key: opts?.params?.path?.projectID ?? "", resolve });
    });
  });
});

afterEach(() => {
  mounted.splice(0).forEach((w) => w.unmount());
});

describe("sidebar service count across a project switch", () => {
  it("is not overwritten by the previous project's late list answer after the view was left", async () => {
    const { ws, nav, view } = setup();
    await flushPromises();

    // The switcher selects the project and routes to the dashboard: ServicesView unmounts, and the
    // shell probes the new project's count.
    ws.selectProject("pA2");
    view.unmount();
    mounted.splice(mounted.indexOf(view), 1);
    void ws.ensureServiceCount();
    await flushPromises();
    take("pA2").resolve({ data: [{ service: { id: "s-b", slug: "s-b", name: "B" } }] });
    await flushPromises();
    expect(servicesLink(nav).text()).not.toContain("new");

    // pA1 has no services; its answer arrives last.
    take("pA1").resolve({ data: [] });
    await flushPromises();
    expect(ws.serviceCounts.pA2).toBe(1);
    expect(servicesLink(nav).text()).not.toContain("new");
  });

  it("is not overwritten by the previous project's list answer arriving after the new project's", async () => {
    const { ws, nav } = setup();
    await flushPromises();

    ws.selectProject("pA2");
    await flushPromises();
    take("pA2").resolve({ data: [] });
    await flushPromises();
    expect(servicesLink(nav).text()).toContain("new");

    take("pA1").resolve({ data: [{ service: { id: "s-a", slug: "s-a", name: "A" } }] });
    await flushPromises();
    expect(ws.serviceCounts.pA2).toBe(0);
    expect(servicesLink(nav).text()).toContain("new");
  });
});
