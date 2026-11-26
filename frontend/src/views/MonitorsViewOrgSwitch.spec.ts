import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useWorkspace } from "@/stores/workspace";
import MonitorsView from "@/views/MonitorsView.vue";

// iter-0223: the Monitors list across an organization or project switch. What is pinned: the list and
// the filters built from its tags and file providers belong to ONE project — on a switch they are
// dropped at once, and no answer, error or `finally` of a read sent for the previous project changes
// the current screen. The answers are promises the test resolves by hand, in reverse order.

const apiMock = vi.hoisted(() => ({ GET: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRouter: () => ({ push: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));

interface Pending {
  path: string;
  key: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const PROJECTS = "/api/v1/organizations/{orgID}/projects";
function take(path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.path === path && p.key === key);
  if (i < 0) throw new Error(`no pending ${path} ${key}; have ${pending.map((p) => `${p.path} ${p.key}`).join(", ")}`);
  return pending.splice(i, 1)[0];
}

function mon(id: string, tags: string[] = []) {
  return {
    id,
    name: id,
    type: "http",
    target: `https://${id}.example.internal`,
    interval_seconds: 60,
    status: "up",
    tags,
    management: { source: "ui" },
  };
}

let wrapper: VueWrapper | null = null;

function seed(projects = [
  { id: "pA1", name: "alpha" },
  { id: "pA2", name: "beta" },
]) {
  const pinia = createPinia();
  setActivePinia(pinia);
  const ws = useWorkspace();
  ws.$patch({
    orgs: [
      { id: "oA", name: "Acme" },
      { id: "oB", name: "Bravo" },
    ],
    orgId: "oA",
    projects,
    projectId: projects[0]?.id ?? "",
    projectState: projects.length ? "ready" : "empty",
    loaded: true,
  });
  return { pinia, ws };
}

async function mountView(pinia: ReturnType<typeof createPinia>) {
  wrapper = mount(MonitorsView, {
    global: { plugins: [pinia], stubs: { RouterLink: { template: "<a><slot /></a>" } } },
  });
  await flushPromises();
  return wrapper;
}

function rowNames(w: VueWrapper) {
  return w.findAll("tbody tr td:first-child a").map((a) => a.text());
}

beforeEach(() => {
  pending = [];
  localStorage.clear();
  apiMock.GET.mockReset();
  apiMock.GET.mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ path, key: p.projectID ?? p.orgID ?? "", resolve, reject });
    });
  });
});

afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
});

describe("MonitorsView across a tenant switch", () => {
  it("drops the previous project's list answer that arrives after the new project's (reverse order)", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    ws.selectProject("pA2");
    await flushPromises();

    take(MONITORS, "pA2").resolve({ data: [mon("beta-mon")] });
    await flushPromises();
    take(MONITORS, "pA1").resolve({ data: [mon("alpha-1"), mon("alpha-2")] });
    await flushPromises();

    expect(rowNames(w)).toEqual(["beta-mon"]);
    expect(w.text()).toContain("1 monitors");
  });

  it("drops the previous organization's list answer after an organization switch", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    const switching = ws.selectOrg("oB");
    await flushPromises();
    take(PROJECTS, "oB").resolve({ data: [{ id: "pB1", name: "bravo-one" }] });
    expect(await switching).toBe(true);
    await flushPromises();

    take(MONITORS, "pB1").resolve({ data: [mon("bravo-mon")] });
    await flushPromises();
    take(MONITORS, "pA1").resolve({ data: [mon("alpha-1")] });
    await flushPromises();

    expect(rowNames(w)).toEqual(["bravo-mon"]);
  });

  it("clears the previous project's rows and tag filter at once, before the new project's answer", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    take(MONITORS, "pA1").resolve({ data: [mon("alpha-1", ["edge"]), mon("alpha-2", ["core"])] });
    await flushPromises();
    const edge = w.findAll("button").find((b) => b.text() === "edge")!;
    await edge.trigger("click");
    expect(rowNames(w)).toEqual(["alpha-1"]);

    ws.selectProject("pA2");
    await flushPromises();
    expect(rowNames(w)).toEqual([]);
    expect(w.text()).toContain("Loading…");

    // pA2 also has an "edge" tag, but the filter was chosen on pA1's list.
    take(MONITORS, "pA2").resolve({ data: [mon("beta-1", ["edge"]), mon("beta-2")] });
    await flushPromises();
    expect(rowNames(w)).toEqual(["beta-1", "beta-2"]);
  });

  it("does not show the error of a read sent for the previous project", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    ws.selectProject("pA2");
    await flushPromises();

    take(MONITORS, "pA1").reject(new Error("network"));
    await flushPromises();
    expect(w.text()).not.toContain("Could not load monitors.");

    take(MONITORS, "pA2").resolve({ data: [mon("beta-mon")] });
    await flushPromises();
    expect(w.text()).not.toContain("Could not load monitors.");
    expect(rowNames(w)).toEqual(["beta-mon"]);
  });

  it("keeps the loading flag on while the current project's read is in flight, whatever the stale one does", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    ws.selectProject("pA2");
    await flushPromises();

    take(MONITORS, "pA1").resolve({ data: [] });
    await flushPromises();
    expect(w.text()).toContain("Loading…");
    expect(w.text()).not.toContain("No monitors yet.");

    take(MONITORS, "pA2").resolve({ data: [] });
    await flushPromises();
    expect(w.text()).not.toContain("Loading…");
    expect(w.text()).toContain("No monitors yet.");
  });

  it("sends no request and shows the empty state when no project is selected", async () => {
    const { pinia } = seed([]);
    const w = await mountView(pinia);
    expect(apiMock.GET).not.toHaveBeenCalled();
    expect(w.text()).not.toContain("Loading…");
    expect(w.text()).toContain("No monitors yet.");
  });
});
