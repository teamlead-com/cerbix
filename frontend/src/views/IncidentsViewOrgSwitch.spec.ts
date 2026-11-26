import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useWorkspace } from "@/stores/workspace";
import IncidentsView from "@/views/IncidentsView.vue";

// iter-0223: the Incidents page across a project or organization switch. What is pinned: the list,
// the selection, its timeline, postmortem and affected monitor, the subject names, the error and the
// quick status change belong to ONE project — on a switch they are dropped at once, before the new
// project's answer, and no answer, error or `finally` of a request sent for the previous project
// changes the current one. The answers are promises the test resolves by hand, in reverse order.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({
          init: () => Promise.resolve(),
          orgId: "oA",
          projectId: "pA",
          orgName: "Acme",
          projectName: "alpha",
          transitionPending: false,
        });
      }
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  path: string;
  key: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const LIST = "/api/v1/projects/{projectID}/incidents";
const UPDATES = "/api/v1/incidents/{incidentID}/updates";
const POSTMORTEM = "/api/v1/incidents/{incidentID}/postmortem";
const SERVICES = "/api/v1/projects/{projectID}/services";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.projectID ?? p.incidentID ?? p.monitorID ?? "", resolve, reject });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const has = (method: string, path: string, key: string) =>
  pending.some((p) => p.method === method && p.path === path && p.key === key);
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });

function inc(id: string, project: string, title: string, extra: Obj = {}) {
  return { id, project_id: project, title, status: "investigating", impact: "major", source: "auto", started_at: "2026-11-20T10:00:00Z", ...extra };
}
const update = (id: string, body: string) => ({ id, status: "investigating", body, created_at: "2026-11-20T10:01:00Z" });

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const button = (w: VueWrapper, text: string) => w.findAll("button").find((b) => norm(b.text()) === text);

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  wsHolder.value = null;
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
});
afterEach(() => {
  w?.unmount();
  w = null;
});

async function mountView(): Promise<VueWrapper> {
  w = mount(IncidentsView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
/** Another project of the same organization becomes current (ws.selectProject). */
async function switchProject() {
  Object.assign(ws(), { projectId: "pA2", projectName: "alpha-two" });
  await flushPromises();
}
/** ws.selectOrg: the project is cleared while B's projects are read, then B is published in one patch. */
async function switchOrg() {
  Object.assign(ws(), { projectId: "", transitionPending: true });
  await flushPromises();
  Object.assign(ws(), { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta", transitionPending: false });
  await flushPromises();
}
/** Loads A's list with one incident and answers its timeline, so the page shows A in full. */
async function showA(v: VueWrapper) {
  take("GET", LIST, "pA").resolve(ok([inc("iA", "pA", "Alpha outage")]));
  await flushPromises();
  take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
  take("GET", POSTMORTEM, "iA").resolve(ok(null));
  await flushPromises();
  expect(v.text()).toContain("Alpha outage");
  expect(v.text()).toContain("alpha timeline note");
}

describe("IncidentsView across a project or organization switch (iter-0223)", () => {
  it("drops A's list answered after the switched-to project's", async () => {
    const v = await mountView();
    const readA = take("GET", LIST, "pA");
    await switchProject();
    take("GET", LIST, "pA2").resolve(ok([inc("iA2", "pA2", "Alpha-two outage")]));
    await flushPromises();
    expect(v.text()).toContain("Alpha-two outage");

    readA.resolve(ok([inc("iA", "pA", "Alpha outage")]));
    await flushPromises();
    expect(v.text()).not.toContain("Alpha outage");
    expect(v.text()).toContain("Alpha-two outage");
    expect(has("GET", UPDATES, "iA"), "no timeline read for A's incident").toBe(false);
  });

  it("an organization switch clears A's list, selection and timeline at once, before B answers", async () => {
    const v = await mountView();
    await showA(v);
    vm(v).error = "";
    await switchOrg();
    expect(v.text()).not.toContain("Alpha outage");
    expect(v.text()).not.toContain("alpha timeline note");
    expect(vm(v).selectedID).toBe(null);
    expect(vm(v).updates).toEqual([]);
    expect(v.text()).toContain("Loading…");

    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    expect(v.text()).toContain("Bravo outage");
  });

  it("A's error answered after the switch is not shown on B and does not end B's loading", async () => {
    const v = await mountView();
    const readA = take("GET", LIST, "pA");
    await switchOrg();
    readA.reject(new Error("network down"));
    await flushPromises();
    expect(vm(v).error, "no error of A on B").toBe("");
    expect(v.text()).not.toContain("Could not load incidents.");
    expect(vm(v).loading, "B is still loading").toBe(true);

    take("GET", LIST, "pB").resolve(ok([]));
    await flushPromises();
    expect(vm(v).loading).toBe(false);
    expect(v.text()).toContain("No active incidents.");
  });

  it("an error shown for A is cleared on the switch", async () => {
    const v = await mountView();
    take("GET", LIST, "pA").reject(new Error("network down"));
    await flushPromises();
    expect(v.text()).toContain("Could not load incidents.");
    await switchProject();
    expect(v.text()).not.toContain("Could not load incidents.");
  });

  it("A's late timeline does not land on the switched-to project's selected incident", async () => {
    const v = await mountView();
    take("GET", LIST, "pA").resolve(ok([inc("iA", "pA", "Alpha outage")]));
    await flushPromises();
    const updatesA = take("GET", UPDATES, "iA");
    const pmA = take("GET", POSTMORTEM, "iA");

    await switchProject();
    take("GET", LIST, "pA2").resolve(ok([inc("iA2", "pA2", "Alpha-two outage")]));
    await flushPromises();
    take("GET", UPDATES, "iA2").resolve(ok([update("uA2", "alpha-two note")]));
    take("GET", POSTMORTEM, "iA2").resolve(ok(null));
    await flushPromises();
    expect(v.text()).toContain("alpha-two note");

    updatesA.resolve(ok([update("uA", "alpha timeline note")]));
    pmA.resolve(ok({ body: "## Summary\nalpha postmortem", published_at: "2026-11-20T12:00:00Z" }));
    await flushPromises();
    expect(v.text()).not.toContain("alpha timeline note");
    expect(v.text()).not.toContain("alpha postmortem");
    expect(v.text()).toContain("alpha-two note");
    expect(vm(v).detailLoading).toBe(false);
  });

  it("A's late subject names do not replace the switched-to project's", async () => {
    const v = await mountView();
    take("GET", LIST, "pA").resolve(ok([inc("iA", "pA", "Alpha outage", { service_id: "sA" })]));
    await flushPromises();
    const namesA = take("GET", SERVICES, "pA");

    await switchProject();
    take("GET", LIST, "pA2").resolve(ok([inc("iA2", "pA2", "Alpha-two outage", { service_id: "sA2" })]));
    await flushPromises();
    take("GET", SERVICES, "pA2").resolve(ok([{ service: { id: "sA2", slug: "checkout-two" } }]));
    await flushPromises();
    expect(vm(v).serviceSlugs).toEqual({ sA2: "checkout-two" });

    namesA.resolve(ok([{ service: { id: "sA", slug: "checkout-alpha" } }]));
    await flushPromises();
    expect(vm(v).serviceSlugs, "B's names stay").toEqual({ sA2: "checkout-two" });
  });

  it("a status change sent for A and answered after the switch neither reloads nor selects on B", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    const postA = take("POST", UPDATES, "iA");
    expect(vm(v).resolving).toBe(true);

    await switchOrg();
    expect(vm(v).resolving, "B starts with no change in flight").toBe(false);
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    take("GET", UPDATES, "iB").resolve(ok([update("uB", "bravo note")]));
    take("GET", POSTMORTEM, "iB").resolve(ok(null));
    await flushPromises();
    apiMock.GET.mockClear();

    postA.resolve(ok({ id: "u-new" }));
    await flushPromises();
    expect(apiMock.GET, "no reload or timeline read after A's answer").not.toHaveBeenCalled();
    expect(vm(v).selectedID).toBe("iB");
    expect(v.text()).toContain("bravo note");
    expect(vm(v).resolving).toBe(false);
  });

  it("A's status change that fails after the switch does not end a change in flight on B", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    const postA = take("POST", UPDATES, "iA");

    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    take("GET", UPDATES, "iB").resolve(ok([]));
    take("GET", POSTMORTEM, "iB").resolve(ok(null));
    await flushPromises();
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    expect(has("POST", UPDATES, "iB")).toBe(true);
    expect(vm(v).resolving).toBe(true);

    postA.resolve({ data: undefined, error: { error: "refused" }, response: { ok: false, status: 409 } });
    await flushPromises();
    expect(vm(v).resolving, "B's change still owns the flag").toBe(true);
  });

  it("with no project selected, no project request is sent and the empty state shows", async () => {
    useWorkspace();
    Object.assign(ws(), { projectId: "" });
    const v = await mountView();
    expect(apiMock.GET).not.toHaveBeenCalled();
    expect(vm(v).loading).toBe(false);
    expect(v.text()).toContain("No active incidents.");
  });
});
