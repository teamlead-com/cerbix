import { flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import OrgDangerZonePanel from "@/components/settings/OrgDangerZonePanel.vue";
import { useWorkspace } from "@/stores/workspace";

// iter-0223 review 1: workspace mutations racing a switch or a forced re-read.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routerPush = vi.hoisted(() => vi.fn());
vi.mock("vue-router", () => ({ useRouter: () => ({ push: routerPush }) }));

type Deferred<T> = { promise: Promise<T>; resolve: (value: T) => void };
function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function seeded() {
  const ws = useWorkspace();
  ws.$patch({
    orgs: [
      { id: "org-a", name: "Org A", slug: "org-a" },
      { id: "org-b", name: "Org B", slug: "org-b" },
    ],
    orgId: "org-a",
    projects: [
      { id: "pa1", name: "alpha" },
      { id: "pa2", name: "beta" },
    ],
    projectId: "pa1",
    projectState: "ready",
    loaded: true,
  });
  return ws;
}

beforeEach(() => {
  setActivePinia(createPinia());
  localStorage.clear();
  document.body.innerHTML = "";
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.DELETE.mockReset();
  routerPush.mockReset();
});

describe("workspace review 1: createOrg", () => {
  it("does not switch into the created organization when the user picked another project meanwhile", async () => {
    const created = deferred<{ data: { id: string; name: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    apiMock.GET.mockResolvedValue({ data: [{ id: "new-p", name: "p" }] });
    const ws = seeded();

    const creating = ws.createOrg("Org New", "org-new");
    expect(ws.selectProject("pa2")).toBe(true);
    created.resolve({ data: { id: "org-new", name: "Org New" } });

    expect(await creating).not.toBe("");
    expect(ws.orgId).toBe("org-a");
    expect(ws.projectId).toBe("pa2");
    expect(ws.orgs.map((o) => o.id)).toContain("org-new");
    expect(apiMock.GET).not.toHaveBeenCalled();
  });

  it("lists the created organization once when a forced re-read already listed it", async () => {
    const created = deferred<{ data: { id: string; name: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    apiMock.GET.mockImplementation((path: string) =>
      Promise.resolve(
        path === "/api/v1/organizations"
          ? {
              data: [
                { id: "org-a", name: "Org A" },
                { id: "org-b", name: "Org B" },
                { id: "org-new", name: "Org New" },
              ],
            }
          : { data: [{ id: "pa1", name: "alpha" }, { id: "pa2", name: "beta" }] },
      ),
    );
    const ws = seeded();

    const creating = ws.createOrg("Org New", "org-new");
    await ws.init(true);
    created.resolve({ data: { id: "org-new", name: "Org New" } });
    await creating;

    expect(ws.orgs.map((o) => o.id)).toEqual(["org-a", "org-b", "org-new"]);
  });
});

describe("workspace review 1: deleteProject", () => {
  it("removes the deleted project from the list a failed organization switch restored, and selects the next one", async () => {
    const removed = deferred<Record<string, never>>();
    const projectsB = deferred<{ error?: { error: string }; data?: unknown }>();
    apiMock.DELETE.mockImplementationOnce(() => removed.promise);
    apiMock.GET.mockImplementationOnce(() => projectsB.promise);
    const ws = seeded();

    const deleting = ws.deleteProject("pa1");
    const switching = ws.selectOrg("org-b");
    removed.resolve({});
    await flushPromises();
    projectsB.resolve({ error: { error: "boom" } });

    expect(await switching).toBe(false);
    expect(await deleting).toBe("");
    await flushPromises();
    expect(ws.orgId).toBe("org-a");
    expect(ws.projects.map((p) => p.id)).toEqual(["pa2"]);
    expect(ws.projectId).toBe("pa2");
    expect(localStorage.getItem("cerbix.project")).toBe("pa2");
  });

  it("answers a deletion only once the switch in flight has settled, as deleteOrg does", async () => {
    const removed = deferred<Record<string, never>>();
    const projectsB = deferred<{ data: Array<{ id: string; name: string }> }>();
    apiMock.DELETE.mockImplementationOnce(() => removed.promise);
    apiMock.GET.mockImplementationOnce(() => projectsB.promise);
    const ws = seeded();

    let answered = false;
    const deleting = ws.deleteProject("pa1").then((r) => {
      answered = true;
      return r;
    });
    const switching = ws.selectOrg("org-b");
    removed.resolve({});
    await flushPromises();
    expect(answered, "the caller is not told before the switch settles").toBe(false);
    expect(ws.projectState).toBe("loading");

    projectsB.resolve({ data: [{ id: "pb1", name: "bravo" }] });
    expect(await switching).toBe(true);
    expect(await deleting).toBe("");
    expect(ws.orgId).toBe("org-b");
    expect(ws.projectId).toBe("pb1");
  });

  it("leaves the organization a successful switch selected untouched", async () => {
    const removed = deferred<Record<string, never>>();
    const projectsB = deferred<{ data: Array<{ id: string; name: string }> }>();
    apiMock.DELETE.mockImplementationOnce(() => removed.promise);
    apiMock.GET.mockImplementationOnce(() => projectsB.promise);
    const ws = seeded();

    const deleting = ws.deleteProject("pa1");
    const switching = ws.selectOrg("org-b");
    removed.resolve({});
    await flushPromises();
    projectsB.resolve({ data: [{ id: "pb1", name: "bravo" }, { id: "pa1", name: "same id elsewhere" }] });

    expect(await switching).toBe(true);
    expect(await deleting).toBe("");
    await flushPromises();
    expect(ws.orgId).toBe("org-b");
    expect(ws.projects.map((p) => p.id)).toEqual(["pb1", "pa1"]);
    expect(ws.projectId).toBe("pb1");
  });
});

describe("workspace review 1: deleteOrg with the danger-zone panel", () => {
  it("does not navigate when the user's own switch to another organization finishes during the deletion", async () => {
    const removed = deferred<Record<string, never>>();
    const projectsB = deferred<{ data: Array<{ id: string; name: string }> }>();
    apiMock.DELETE.mockImplementationOnce(() => removed.promise);
    apiMock.GET.mockImplementationOnce(() => projectsB.promise);
    const pinia = createPinia();
    setActivePinia(pinia);
    const ws = seeded();
    const w = mount(OrgDangerZonePanel, { attachTo: document.body, global: { plugins: [pinia] } });

    await w.get("button").trigger("click"); // Delete organization…
    await w.get("input").setValue("org-a");
    const confirm = w.findAll("button").find((b) => b.text() === "Delete organization")!;
    await confirm.trigger("click");

    const switching = ws.selectOrg("org-b");
    removed.resolve({});
    await flushPromises();
    projectsB.resolve({ data: [{ id: "pb1", name: "bravo" }] });
    expect(await switching).toBe(true);
    await flushPromises();

    expect(ws.orgId).toBe("org-b");
    expect(ws.orgs.map((o) => o.id)).toEqual(["org-b"]);
    expect(routerPush).not.toHaveBeenCalled();
    expect(w.find('[role="dialog"]').exists()).toBe(false);
    w.unmount();
  });
});
