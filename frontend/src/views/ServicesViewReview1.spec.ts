import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import ServicesView from "@/views/ServicesView.vue";

// iter-0223 review 1, finding 1: a service is created IN a project. `canProjectWrite` grants an
// organization admin or editor any project id, the empty one included, so in an organization without
// projects the page offered "New service" and its create sent `POST /api/v1/projects//services`.
// Pinned with the real session and workspace stores: no project, no create control and no request.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRouter: () => ({ push: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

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

async function mountView(pinia: ReturnType<typeof createPinia>) {
  wrapper = mount(ServicesView, { global: { plugins: [pinia], stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return wrapper;
}

const projectPOSTs = () => apiMock.POST.mock.calls.filter((c) => String(c[0]).startsWith("/api/v1/projects/"));

beforeEach(() => {
  localStorage.clear();
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.GET.mockResolvedValue({ data: [] });
  apiMock.POST.mockResolvedValue({ data: { id: "s1" } });
});
afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
});

describe("ServicesView without a project", () => {
  for (const role of ["org_admin", "editor"]) {
    it(`an organization ${role} with no project sees no create button or link and no POST is sent`, async () => {
      const w = await mountView(seed(role, false));

      expect(w.find('[data-testid="service-create-open"]').exists()).toBe(false);
      expect(w.text()).not.toContain("Declare the first one.");
      expect(w.find('[data-testid="service-create-submit"]').exists()).toBe(false);

      // Even reached directly (a stale dialog, a programmatic submit), create sends nothing.
      const vm = w.vm as unknown as Obj;
      vm.newSlug = "checkout";
      vm.newName = "Checkout";
      await vm.create();
      await flushPromises();
      expect(projectPOSTs()).toEqual([]);
    });
  }

  it("still offers the create control to an organization admin with a project selected", async () => {
    const w = await mountView(seed("org_admin", true));
    expect(w.find('[data-testid="service-create-open"]').exists()).toBe(true);
  });
});
