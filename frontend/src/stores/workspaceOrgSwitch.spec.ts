import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { useWorkspace } from "@/stores/workspace";

// iter-0223: workspace mutations that answer after the operator moved. A creation or deletion sent
// from one organization or project never re-selects, empties or redirects the workspace the operator
// switched to while it was in flight; what it created is still listed where it belongs.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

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
      { id: "org-a", name: "Org A" },
      { id: "org-b", name: "Org B" },
      { id: "org-c", name: "Org C" },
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
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.DELETE.mockReset();
});

describe("workspace mutations across a switch", () => {
  it("lists but does not select an organization whose creation answers after an organization switch", async () => {
    const created = deferred<{ data: { id: string; name: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    apiMock.GET.mockImplementation((_path: string, opts: { params: { path: { orgID: string } } }) =>
      Promise.resolve({ data: [{ id: `${opts.params.path.orgID}-p`, name: "p" }] }),
    );
    const ws = seeded();

    const creating = ws.createOrg("Org New", "org-new");
    expect(await ws.selectOrg("org-b")).toBe(true);
    created.resolve({ data: { id: "org-new", name: "Org New" } });

    expect(await creating).not.toBe("");
    expect(ws.orgId).toBe("org-b");
    expect(ws.projectId).toBe("org-b-p");
    expect(ws.orgs.map((o) => o.id)).toContain("org-new");
    expect(apiMock.GET).toHaveBeenCalledTimes(1);
  });

  it("lists but does not select a project whose creation answers after a project switch", async () => {
    const created = deferred<{ data: { id: string; name: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    const ws = seeded();

    const creating = ws.createProject("Gamma", "gamma");
    expect(ws.selectProject("pa2")).toBe(true);
    created.resolve({ data: { id: "pa3", name: "Gamma" } });

    expect(await creating).not.toBe("");
    expect(ws.projectId).toBe("pa2");
    expect(ws.projects.map((p) => p.id)).toEqual(["pa1", "pa2", "pa3"]);
    expect(localStorage.getItem("cerbix.project")).toBe("pa2");
  });

  it("does not empty the project list of an organization switch that is still loading when a project deletion answers", async () => {
    const removed = deferred<Record<string, never>>();
    const projectsB = deferred<{ data: Array<{ id: string; name: string }> }>();
    apiMock.DELETE.mockImplementationOnce(() => removed.promise);
    apiMock.GET.mockImplementationOnce(() => projectsB.promise);
    const ws = seeded();

    const deleting = ws.deleteProject("pa1");
    const switching = ws.selectOrg("org-b");
    removed.resolve({});
    // Review 1: the deletion now waits for the switch in flight (as deleteOrg does), so it is
    // awaited after the switch settles; while the switch loads, the list is left as it is.
    for (let i = 0; i < 5; i++) await Promise.resolve();
    expect(ws.projectState).toBe("loading");
    expect(ws.transitionPending).toBe(true);

    projectsB.resolve({ data: [{ id: "pb1", name: "bravo" }] });
    expect(await switching).toBe(true);
    expect(await deleting).toBe("");
    expect(ws.orgId).toBe("org-b");
    expect(ws.projectId).toBe("pb1");
    expect(ws.projectState).toBe("ready");
  });

  it("lets an organization switch in flight finish when the deletion of the organization it leaves answers", async () => {
    const removed = deferred<Record<string, never>>();
    const projectsC = deferred<{ data: Array<{ id: string; name: string }> }>();
    apiMock.DELETE.mockImplementationOnce(() => removed.promise);
    apiMock.GET.mockImplementation((_path: string, opts: { params: { path: { orgID: string } } }) =>
      opts.params.path.orgID === "org-c"
        ? projectsC.promise
        : Promise.resolve({ data: [{ id: `${opts.params.path.orgID}-p`, name: "p" }] }),
    );
    const ws = seeded();

    const deleting = ws.deleteOrg("org-a");
    const switching = ws.selectOrg("org-c");
    removed.resolve({});
    await Promise.resolve();
    projectsC.resolve({ data: [{ id: "pc1", name: "charlie" }] });

    expect(await switching).toBe(true);
    expect(await deleting).toBe("");
    expect(ws.orgId).toBe("org-c");
    expect(ws.projectId).toBe("pc1");
    expect(ws.orgs.map((o) => o.id)).toEqual(["org-b", "org-c"]);
  });
});
