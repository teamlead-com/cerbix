import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import EscalationView from "@/views/EscalationView.vue";

// iter-0223 review 1.
// Finding 1: policies, schedules and covers live IN a project. `canProjectWrite` grants an
// organization admin or editor any project id, the empty one included, so in an organization without
// projects both composers were offered and a save sent `POST /api/v1/projects//…`. With no project:
// no composer, no write control, no request.
// Finding 6: the workspace read in onMounted was awaited bare, so a rejected `ws.init()` left
// "Loading…" on for good. It now ends the loading with an error; a stale one (a switch came after it)
// leaves the current read's flag and error alone. Real session and workspace stores throughout.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

let wrapper: VueWrapper | null = null;

function seed(role: string, withProject: boolean) {
  const pinia = createPinia();
  setActivePinia(pinia);
  const projects = withProject ? [{ id: "pA1", name: "alpha" }] : [];
  const ws = useWorkspace();
  ws.$patch({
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
  return { pinia, ws };
}

async function mountView(pinia: ReturnType<typeof createPinia>) {
  wrapper = mount(EscalationView, { global: { plugins: [pinia], stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return wrapper;
}

const projectWrites = () =>
  [...apiMock.POST.mock.calls, ...apiMock.PUT.mock.calls].filter((c) => String(c[0]).startsWith("/api/v1/projects/"));
const isLoading = (w: VueWrapper) => w.text().includes("Loading…");

beforeEach(() => {
  localStorage.clear();
  for (const f of Object.values(apiMock)) f.mockReset();
  apiMock.GET.mockResolvedValue({ data: [] });
  apiMock.POST.mockResolvedValue({ data: {} });
  apiMock.PUT.mockResolvedValue({ data: {} });
});
afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
});

describe("EscalationView without a project (review 1, finding 1)", () => {
  for (const role of ["org_admin", "editor"]) {
    it(`an organization ${role} with no project sees no composer and no POST is sent`, async () => {
      const { pinia } = seed(role, false);
      const w = await mountView(pinia);

      expect(w.findAll("form")).toHaveLength(0);
      expect(w.text()).not.toContain("Create policy");
      expect(w.text()).not.toContain("Create schedule");

      // Even reached directly, a save sends nothing without a project.
      const vm = w.vm as unknown as Obj;
      vm.policyForm.name = "night-ladder";
      vm.policyForm.steps = [{ after_seconds: 0, targets: [{ type: "channel", id: "c1" }] }];
      await vm.createPolicy();
      vm.scheduleForm.name = "rotation";
      vm.scheduleForm.participants = ["c1"];
      await vm.createSchedule();
      await flushPromises();
      expect(projectWrites()).toEqual([]);
    });
  }

  it("still offers both composers to an organization admin with a project selected", async () => {
    const { pinia } = seed("org_admin", true);
    const w = await mountView(pinia);
    expect(w.findAll("form")).toHaveLength(2);
  });
});

describe("EscalationView's first workspace read (review 1, finding 6)", () => {
  it("a rejected ws.init ends loading with an error", async () => {
    const { pinia, ws } = seed("org_admin", true);
    ws.init = vi.fn(() => Promise.reject(new Error("workspace read failed"))) as never;
    const w = await mountView(pinia);

    expect(isLoading(w)).toBe(false);
    expect(w.text()).toContain("Could not load escalation policies and on-call schedules.");
  });

  it("a ws.init that rejects after a switch leaves the switch's loading and error alone", async () => {
    const { pinia, ws } = seed("org_admin", true);
    let rejectInit: (e: unknown) => void = () => {};
    ws.init = vi.fn(() => new Promise<void>((_, reject) => (rejectInit = reject))) as never;
    const w = await mountView(pinia);
    expect(isLoading(w)).toBe(true);

    // The switch's read is held: the page is loading for the new project.
    const held: Array<(v: unknown) => void> = [];
    apiMock.GET.mockImplementation(() => new Promise((resolve) => held.push(resolve)));
    ws.$patch({ projects: [{ id: "pA2", name: "beta" }], projectId: "pA2" });
    await flushPromises();
    expect(held.length).toBeGreaterThan(0);

    rejectInit(new Error("stale workspace read failed"));
    await flushPromises();
    expect(isLoading(w), "a stale init must not end the current read's loading").toBe(true);
    expect(w.text()).not.toContain("Could not load");

    for (const r of held.splice(0)) r({ data: [] });
    await flushPromises();
    expect(isLoading(w)).toBe(false);
    expect(w.text()).not.toContain("Could not load");
  });
});
