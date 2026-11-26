import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import MonitorsView from "@/views/MonitorsView.vue";

// iter-0223 review 1, finding 1: a monitor is created IN a project. `canProjectWrite` grants an organization admin or editor any
// project id, the empty one included, so in an organization without projects the page offered
// "New monitor" and "Add the first one.". Pinned with the real session and workspace stores: no project, no create control.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));

let wrapper: VueWrapper | null = null;

function seed(role: string, withProject: boolean) {
  const pinia = createPinia();
  setActivePinia(pinia);
  const projects = withProject ? [{ id: "pA1", name: "alpha" }] : [];
  useWorkspace().$patch({
    orgs: [{ id: "oA", name: "Acme" }],
    orgId: "oA",
    projects,
    projectId: withProject ? "pA1" : "",
    projectState: withProject ? "ready" : "empty",
    loaded: true,
  });
  useSession().$patch({
    user: { id: "u1", email: "u1@example.test", is_global_admin: false } as never,
    memberships: [{ org_id: "oA", role } as never],
  });
  return pinia;
}

// The route a link points to is written on it, so a create link is found by its target.
const RouterLinkStub = {
  props: ["to"],
  template: "<a :data-route=\"to && to.name\"><slot /></a>",
};

async function mountView(pinia: ReturnType<typeof createPinia>) {
  wrapper = mount(MonitorsView, { global: { plugins: [pinia], stubs: { RouterLink: RouterLinkStub } } });
  await flushPromises();
  return wrapper;
}

const createLinks = (w: VueWrapper) => w.findAll('a[data-route="monitor-new"]');

beforeEach(() => {
  localStorage.clear();
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.GET.mockResolvedValue({ data: [] });
  apiMock.POST.mockResolvedValue({ data: {} });
});
afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
});

describe("MonitorsView without a project", () => {
  for (const role of ["org_admin", "editor"]) {
    it(`an organization ${role} with no project sees no New monitor link and no request is sent`, async () => {
      const w = await mountView(seed(role, false));
      expect(createLinks(w)).toHaveLength(0);
      expect(apiMock.GET.mock.calls.filter((c) => String(c[0]).startsWith("/api/v1/projects/"))).toEqual([]);
      expect(apiMock.POST).not.toHaveBeenCalled();
    });
  }

  it("still offers the New monitor link to an organization admin with a project selected", async () => {
    const w = await mountView(seed("org_admin", true));
    expect(createLinks(w).length).toBeGreaterThan(0);
  });
});
