import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import DangerZonePanel from "@/components/settings/DangerZonePanel.vue";
import OrgDangerZonePanel from "@/components/settings/OrgDangerZonePanel.vue";

// iter-0220: the two delete dialogs (Settings → Organization → Danger zone and Settings → Project →
// Danger zone) across a switch of organization or project. What is pinned: the open dialog, its typed
// slug and its refusal belong to ONE organization / project and are dropped at once on a switch; a
// refusal of A's deletion that answers after the user moved to B never shows under B's name. The
// deletion is a promise the test settles by hand (the model is ProjectTelephonyPanelScope.spec.ts).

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
          projects: [{ id: "pA", slug: "proj-a", name: "Project A" }],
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
const deleteButton = (w: VueWrapper, label: string) => w.findAll("button").find((b) => b.text().trim() === label)!;

async function openDialog(w: VueWrapper, startLabel: string, slug: string) {
  await w.find("button").trigger("click");
  expect(w.text()).toContain(startLabel);
  await w.find("input").setValue(slug);
}

describe("OrgDangerZonePanel · an organization switch (iter-0220)", () => {
  it("a switch while the dialog is open closes it and drops the typed slug and A's refusal at once", async () => {
    const w = mount(OrgDangerZonePanel);
    ws().deleteOrg.mockResolvedValueOnce("refused for A");
    await openDialog(w, "Delete organization “Org A”?", "org-a");
    await deleteButton(w, "Delete organization").trigger("click");
    await flushPromises();
    expect(w.text()).toContain("refused for A");

    ws().orgId = "oB";
    await flushPromises();
    expect(vm(w).open, "the dialog of A is closed").toBe(false);
    expect(vm(w).confirmText).toBe("");
    expect(vm(w).error).toBe("");
    // Reopened on B, it starts empty.
    await w.find("button").trigger("click");
    expect(w.text()).toContain("Delete organization “Org B”?");
    expect(w.text()).not.toContain("refused for A");
    expect((w.find("input").element as HTMLInputElement).value).toBe("");
  });

  it("A's deletion refused after the switch to B shows no refusal under B's name", async () => {
    const w = mount(OrgDangerZonePanel);
    const del = deferred<string>();
    ws().deleteOrg.mockReturnValueOnce(del.promise);
    await openDialog(w, "Delete organization “Org A”?", "org-a");
    await deleteButton(w, "Delete organization").trigger("click");
    await flushPromises();
    expect(vm(w).busy).toBe(true);

    ws().orgId = "oB";
    await flushPromises();
    del.resolve("This organization has file-provider-managed projects — remove their config files to delete it.");
    await flushPromises();
    expect(vm(w).busy).toBe(false);
    expect(vm(w).error, "no refusal of A on B").toBe("");
    expect(vm(w).open).toBe(false);
    expect(w.text()).not.toContain("file-provider-managed");
    expect(w.text()).not.toContain("Org A");
    expect(routerMock.push).not.toHaveBeenCalled();
  });

  it("A's deletion that fails on the network after the switch to B shows no failure under B's name", async () => {
    const w = mount(OrgDangerZonePanel);
    const del = deferred<string>();
    ws().deleteOrg.mockReturnValueOnce(del.promise);
    await openDialog(w, "Delete organization “Org A”?", "org-a");
    await deleteButton(w, "Delete organization").trigger("click");
    await flushPromises();
    ws().orgId = "oB";
    await flushPromises();
    del.reject(new Error("network down for A"));
    await flushPromises();
    expect(vm(w).error).toBe("");
    expect(w.text()).not.toContain("network down for A");
  });
});

describe("DangerZonePanel · a switch of organization or project (iter-0220)", () => {
  it("a switch while the dialog is open closes it and drops the typed slug and A's refusal at once", async () => {
    const w = mount(DangerZonePanel);
    ws().deleteProject.mockResolvedValueOnce("refused for project A");
    await openDialog(w, "Project A", "proj-a");
    await deleteButton(w, "Delete project").trigger("click");
    await flushPromises();
    expect(w.text()).toContain("refused for project A");

    Object.assign(ws(), { orgId: "oB", projectId: "pB", projects: [{ id: "pB", slug: "proj-b", name: "Project B" }] });
    await flushPromises();
    expect(vm(w).open).toBe(false);
    expect(vm(w).confirmText).toBe("");
    expect(vm(w).error).toBe("");
    expect(w.text()).not.toContain("refused for project A");
  });

  it("A's deletion refused after the switch to B shows no refusal under B's name", async () => {
    const w = mount(DangerZonePanel);
    const del = deferred<string>();
    ws().deleteProject.mockReturnValueOnce(del.promise);
    await openDialog(w, "Project A", "proj-a");
    await deleteButton(w, "Delete project").trigger("click");
    await flushPromises();
    expect(vm(w).busy).toBe(true);

    Object.assign(ws(), { orgId: "oB", projectId: "pB", projects: [{ id: "pB", slug: "proj-b", name: "Project B" }] });
    await flushPromises();
    del.resolve("This project is managed by a file provider — remove its config files to delete it.");
    await flushPromises();
    expect(vm(w).busy).toBe(false);
    expect(vm(w).error, "no refusal of A on B").toBe("");
    expect(vm(w).open).toBe(false);
    expect(w.text()).not.toContain("managed by a file provider");
    expect(routerMock.push).not.toHaveBeenCalled();
  });
});
