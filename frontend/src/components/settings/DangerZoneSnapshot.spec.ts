import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import DangerZonePanel from "@/components/settings/DangerZonePanel.vue";
import OrgDangerZonePanel from "@/components/settings/OrgDangerZonePanel.vue";

// iter-0220 review: the two delete dialogs hold a snapshot of their target. What is pinned: the
// dialog names, confirms against and deletes the organization / project it was opened for, whatever
// the store holds by then; its error stays visible when that target leaves the store; a deletion
// that succeeds after the user already moved to another organization or project does not navigate;
// a deletion that throws never leaves the dialog on "Deleting…". The deletion is a promise the test
// settles by hand (the model is DangerZoneScope.spec.ts).

const routerMock = vi.hoisted(() => ({ push: vi.fn() }));
vi.mock("vue-router", () => ({ useRouter: () => routerMock }));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        const ws: Record<string, any> = reactive({ // eslint-disable-line @typescript-eslint/no-explicit-any
          orgId: "oA",
          orgs: [
            { id: "oA", slug: "org-a", name: "Org A" },
            { id: "oB", slug: "org-b", name: "Org B" },
          ],
          projectId: "pA",
          projects: [
            { id: "pA", slug: "proj-a", name: "Project A" },
            { id: "pB", slug: "proj-b", name: "Project B" },
          ],
          get currentOrg() {
            return ws.orgs.find((o: { id: string }) => o.id === ws.orgId) ?? null;
          },
          get currentProject() {
            return ws.projects.find((p: { id: string }) => p.id === ws.projectId) ?? null;
          },
          deleteOrg: vi.fn(),
          deleteProject: vi.fn(),
        });
        wsHolder.value = ws;
      }
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

beforeEach(() => {
  wsHolder.value = null;
  routerMock.push.mockReset();
});

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const buttonOf = (w: VueWrapper, label: string) => w.findAll("button").find((b) => b.text().trim() === label);
const dialog = (w: VueWrapper) => w.find('[role="dialog"]');

async function openDialog(w: VueWrapper, slug: string) {
  await w.find("button").trigger("click");
  await w.find("input").setValue(slug);
}

describe("OrgDangerZonePanel · the dialog's snapshot (iter-0220 review)", () => {
  it("the dialog keeps naming, confirming against and deleting the organization it was opened for when the store's entry changes", async () => {
    const w = mount(OrgDangerZonePanel);
    ws().deleteOrg.mockResolvedValueOnce("refused");
    await openDialog(w, "org-a");
    // The organization list is re-read while the dialog is open: oA's entry now has another name and slug.
    ws().orgs = [{ id: "oA", slug: "org-a-renamed", name: "Renamed" }, ws().orgs[1]];
    await flushPromises();
    expect(dialog(w).text()).toContain("Delete organization “Org A”?");
    expect(dialog(w).text()).not.toContain("Renamed");
    expect(buttonOf(w, "Delete organization")!.element.disabled, "the typed slug is the snapshot's").toBe(false);
    await buttonOf(w, "Delete organization")!.trigger("click");
    await flushPromises();
    expect(ws().deleteOrg).toHaveBeenCalledWith("oA");
  });

  it("the error stays visible when the organization leaves the store during the deletion", async () => {
    const w = mount(OrgDangerZonePanel);
    const del = deferred<string>();
    ws().deleteOrg.mockReturnValueOnce(del.promise);
    await openDialog(w, "org-a");
    await buttonOf(w, "Delete organization")!.trigger("click");
    await flushPromises();
    // The store's own path: oA was deleted and dropped, the replacement is being read (orgId empty).
    ws().orgs = ws().orgs.filter((o: { id: string }) => o.id !== "oA");
    ws().orgId = "";
    await flushPromises();
    del.resolve("Could not load projects for the selected organization.");
    await flushPromises();
    expect(vm(w).busy).toBe(false);
    expect(w.text()).toContain("Could not load projects for the selected organization.");
    expect(dialog(w).text()).toContain("Delete organization “Org A”?");
    expect(routerMock.push).not.toHaveBeenCalled();
  });

  it("A deleted after the user moved to B: no navigation and the dialog closes; B deleted while the user stays still opens the dashboard", async () => {
    const w = mount(OrgDangerZonePanel);
    const del = deferred<string>();
    ws().deleteOrg.mockReturnValueOnce(del.promise);
    await openDialog(w, "org-a");
    await buttonOf(w, "Delete organization")!.trigger("click");
    await flushPromises();
    ws().orgId = "oB";
    await flushPromises();
    // The store's answer for a deletion of a non-current organization: it is dropped from the list.
    ws().orgs = ws().orgs.filter((o: { id: string }) => o.id !== "oA");
    del.resolve("");
    await flushPromises();
    expect(routerMock.push, "the user stays where they went").not.toHaveBeenCalled();
    expect(vm(w).open).toBe(false);
    expect(vm(w).busy).toBe(false);
    expect(ws().orgId).toBe("oB");

    // B deleted while the user stays: the deletion's own switch (oB dropped first, the replacement
    // committed after) still opens the dashboard, as before.
    ws().orgs = [...ws().orgs, { id: "oC", slug: "org-c", name: "Org C" }];
    const delB = deferred<string>();
    ws().deleteOrg.mockReturnValueOnce(delB.promise);
    await openDialog(w, "org-b");
    expect(dialog(w).text()).toContain("Delete organization “Org B”?");
    await buttonOf(w, "Delete organization")!.trigger("click");
    await flushPromises();
    ws().orgs = ws().orgs.filter((o: { id: string }) => o.id !== "oB");
    ws().orgId = "";
    await flushPromises();
    ws().orgId = "oC";
    await flushPromises();
    delB.resolve("");
    await flushPromises();
    expect(ws().deleteOrg).toHaveBeenLastCalledWith("oB");
    expect(routerMock.push).toHaveBeenCalledWith({ name: "dashboard" });
  });
});

describe("DangerZonePanel · the dialog's snapshot (iter-0220 review)", () => {
  it("the dialog keeps naming, confirming against and deleting the project it was opened for when the store's entry changes", async () => {
    const w = mount(DangerZonePanel);
    ws().deleteProject.mockResolvedValueOnce("refused");
    await openDialog(w, "proj-a");
    ws().projects = [{ id: "pA", slug: "proj-a-renamed", name: "Renamed" }, ws().projects[1]];
    await flushPromises();
    expect(dialog(w).text()).toContain("Delete project “Project A”?");
    expect(dialog(w).text()).not.toContain("Renamed");
    expect(buttonOf(w, "Delete project")!.element.disabled).toBe(false);
    await buttonOf(w, "Delete project")!.trigger("click");
    await flushPromises();
    expect(ws().deleteProject).toHaveBeenCalledWith("pA");
  });

  it("the error stays visible when the project leaves the store during the deletion", async () => {
    const w = mount(DangerZonePanel);
    const del = deferred<string>();
    ws().deleteProject.mockReturnValueOnce(del.promise);
    await openDialog(w, "proj-a");
    await buttonOf(w, "Delete project")!.trigger("click");
    await flushPromises();
    ws().projects = ws().projects.filter((p: { id: string }) => p.id !== "pA");
    await flushPromises();
    del.resolve("This project is managed by a file provider — remove its config files to delete it.");
    await flushPromises();
    expect(w.text()).toContain("managed by a file provider");
    expect(dialog(w).text()).toContain("Delete project “Project A”?");
  });

  // iter-0232 round 4, item 13: the failure is said in the panel's own sentence, never the thrown error's
  // text (a rejected request's is the browser's words).
  it("a deletion that throws ends Deleting… and shows the failure", async () => {
    const w = mount(DangerZonePanel);
    const del = deferred<string>();
    ws().deleteProject.mockReturnValueOnce(del.promise);
    await openDialog(w, "proj-a");
    await buttonOf(w, "Delete project")!.trigger("click");
    await flushPromises();
    expect(vm(w).busy).toBe(true);
    del.reject(new Error("network down"));
    await flushPromises();
    expect(vm(w).busy, "never stuck on Deleting…").toBe(false);
    expect(w.text()).toContain("Could not delete the project.");
    expect(w.text(), "never the error's own text").not.toContain("network down");
    expect(buttonOf(w, "Delete project")!.element.disabled, "it can be tried again").toBe(false);
  });

  it("A deleted after the user moved to project B of the same organization: no navigation; B deleted while the user stays still opens the dashboard", async () => {
    const w = mount(DangerZonePanel);
    const del = deferred<string>();
    ws().deleteProject.mockReturnValueOnce(del.promise);
    await openDialog(w, "proj-a");
    await buttonOf(w, "Delete project")!.trigger("click");
    await flushPromises();
    ws().projectId = "pB";
    await flushPromises();
    // The store's answer for a non-current project: dropped from the list, the selection kept.
    ws().projects = ws().projects.filter((p: { id: string }) => p.id !== "pA");
    del.resolve("");
    await flushPromises();
    expect(routerMock.push).not.toHaveBeenCalled();
    expect(vm(w).open).toBe(false);
    expect(ws().projectId).toBe("pB");

    // B deleted while the user stays: the deletion's own switch (B dropped and the next project
    // selected in one change) still opens the dashboard, as before.
    ws().projects = [...ws().projects, { id: "pC", slug: "proj-c", name: "Project C" }];
    const delB = deferred<string>();
    ws().deleteProject.mockReturnValueOnce(delB.promise);
    await openDialog(w, "proj-b");
    await buttonOf(w, "Delete project")!.trigger("click");
    await flushPromises();
    Object.assign(ws(), { projects: ws().projects.filter((p: { id: string }) => p.id !== "pB"), projectId: "pC" });
    await flushPromises();
    delB.resolve("");
    await flushPromises();
    expect(ws().deleteProject).toHaveBeenLastCalledWith("pB");
    expect(routerMock.push).toHaveBeenCalledWith({ name: "dashboard" });
  });

  it("A deleted after the user moved to another organization: no navigation", async () => {
    const w = mount(DangerZonePanel);
    const del = deferred<string>();
    ws().deleteProject.mockReturnValueOnce(del.promise);
    await openDialog(w, "proj-a");
    await buttonOf(w, "Delete project")!.trigger("click");
    await flushPromises();
    Object.assign(ws(), { orgId: "oB", projectId: "pX", projects: [{ id: "pX", slug: "proj-x", name: "Project X" }] });
    await flushPromises();
    del.resolve("");
    await flushPromises();
    expect(routerMock.push).not.toHaveBeenCalled();
    expect(vm(w).open).toBe(false);
  });
});
