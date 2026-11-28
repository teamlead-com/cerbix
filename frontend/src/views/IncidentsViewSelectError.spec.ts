import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IncidentsView from "@/views/IncidentsView.vue";

// iter-0227 M, the Incidents page:
// - The reads of the selected incident (`select()`: its timeline and postmortem, then its affected
//   monitor) had no `catch`. A rejected read after a click on a row, or after the automatic selection
//   of the first incident, escaped as an unhandled rejection, and the panel showed "No updates yet.".
//   It is now said in the Timeline block of the detail panel, where that read is drawn. Loading ends;
//   a newer selection, a project switch and the next selection drop or clear it.
// - A status change REFUSED by the server (`res.error`) said nothing; only a rejected request did
//   (iter-0227 E). The refusal is now shown in the same line under the status controls.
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
/** ws.selectOrg: the project is cleared while B's projects are read, then B is published in one patch. */
async function switchOrg() {
  Object.assign(ws(), { projectId: "", transitionPending: true });
  await flushPromises();
  Object.assign(ws(), { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta", transitionPending: false });
  await flushPromises();
}
// Unhandled rejections are collected here as well as reported by vitest, so the test that causes one
// names it. A rejection is reported after the microtask queue drains, hence the macrotask wait.
const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
});
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}
const statusError = (v: VueWrapper) => v.find('[data-testid="incident-status-error"]');
const detailError = (v: VueWrapper) => v.find('[data-testid="incident-detail-error"]');
const MONITOR = "/api/v1/monitors/{monitorID}";
const row = (v: VueWrapper, title: string) => v.findAll("button").find((b) => b.text().includes(title));

/** A's list with two incidents; the first is selected automatically and its reads stay pending. */
async function listA(v: VueWrapper, extra: Obj = {}) {
  take("GET", LIST, "pA").resolve(ok([inc("iA", "pA", "Alpha outage", extra), inc("iA2", "pA", "Alpha second")]));
  await flushPromises();
}
/** …and the first one's reads answered. */
async function showA(v: VueWrapper) {
  await listA(v);
  take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
  take("GET", POSTMORTEM, "iA").resolve(ok(null));
  await flushPromises();
  expect(v.text()).toContain("alpha timeline note");
}

describe("IncidentsView: a rejected read of the selected incident", () => {
  it("a click on a row whose timeline read is rejected: the error is in the Timeline, Loading ends, nothing is unhandled", async () => {
    const v = await mountView();
    await showA(v);
    await row(v, "Alpha second")!.trigger("click");
    await flushPromises();
    expect(vm(v).detailLoading).toBe(true);

    take("GET", UPDATES, "iA2").reject(new TypeError("Failed to fetch"));
    // iter-0229 round 2 I: the postmortem read settles on its own; it answers that there is none.
    take("GET", POSTMORTEM, "iA2").resolve({ data: undefined, error: { error: "not found" }, response: { ok: false, status: 404 } });
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).exists(), "the error is shown").toBe(true);
    expect(detailError(v).text()).toBe("Could not load the timeline.");
    expect(vm(v).detailLoading, "Loading ends").toBe(false);
    expect(v.text(), "a failed read is not an empty timeline").not.toContain("No updates yet.");
  });

  it("the automatic selection after the list is read: a rejected postmortem read says so", async () => {
    const v = await mountView();
    await listA(v);
    // iter-0229 round 2 I: the timeline read settles on its own, and the rejection is the postmortem's.
    take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
    take("GET", POSTMORTEM, "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).text()).toBe("Could not load the postmortem.");
    expect(v.text(), "the timeline's answer is kept").toContain("alpha timeline note");
    expect(vm(v).detailLoading).toBe(false);
  });

  it("a rejected read of the affected monitor says so and keeps the timeline", async () => {
    const v = await mountView();
    await listA(v, { monitor_id: "m1" });
    take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
    take("GET", POSTMORTEM, "iA").resolve(ok(null));
    await flushPromises();
    take("GET", MONITOR, "m1").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).text()).toBe("Could not load the affected monitor.");
    expect(v.text(), "the timeline read is kept").toContain("alpha timeline note");
    expect(vm(v).detailLoading).toBe(false);
  });

  it("the error is cleared by the next selection", async () => {
    const v = await mountView();
    await showA(v);
    await row(v, "Alpha second")!.trigger("click");
    await flushPromises();
    take("GET", UPDATES, "iA2").reject(new TypeError("Failed to fetch"));
    // iter-0229 round 2 I: the postmortem read settles on its own; it answers that there is none.
    take("GET", POSTMORTEM, "iA2").resolve({ data: undefined, error: { error: "not found" }, response: { ok: false, status: 404 } });
    await settle();
    expect(detailError(v).exists()).toBe(true);

    await row(v, "Alpha outage")!.trigger("click");
    await flushPromises();
    expect(detailError(v).exists(), "a new selection starts without the old error").toBe(false);
  });

  it("a rejection of a selection replaced by a newer one is dropped", async () => {
    const v = await mountView();
    await showA(v);
    await row(v, "Alpha second")!.trigger("click");
    await flushPromises();
    const olderRead = take("GET", UPDATES, "iA2");
    await row(v, "Alpha outage")!.trigger("click");
    await flushPromises();

    olderRead.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).exists(), "the older selection's failure is not shown on the newer").toBe(false);
    expect(vm(v).detailLoading, "the newer selection still loads").toBe(true);
  });

  it("a rejection after a project switch shows nothing on the new project", async () => {
    const v = await mountView();
    await showA(v);
    await row(v, "Alpha second")!.trigger("click");
    await flushPromises();
    const readA = take("GET", UPDATES, "iA2");

    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    take("GET", UPDATES, "iB").resolve(ok([update("uB", "bravo timeline note")]));
    take("GET", POSTMORTEM, "iB").resolve(ok(null));
    await flushPromises();

    readA.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).exists(), "A's failure is not shown on B").toBe(false);
    expect(v.text()).toContain("bravo timeline note");
  });

  it("an error shown for A is cleared on the switch", async () => {
    const v = await mountView();
    await showA(v);
    await row(v, "Alpha second")!.trigger("click");
    await flushPromises();
    take("GET", UPDATES, "iA2").reject(new TypeError("Failed to fetch"));
    // iter-0229 round 2 I: the postmortem read settles on its own; it answers that there is none.
    take("GET", POSTMORTEM, "iA2").resolve({ data: undefined, error: { error: "not found" }, response: { ok: false, status: 404 } });
    await settle();
    expect(detailError(v).exists()).toBe(true);

    await switchOrg();
    expect(vm(v).detailError).toBe("");
  });
});

describe("IncidentsView: a status change refused by the server", () => {
  it("the refusal is shown under the status controls and the busy flag ends", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    take("POST", UPDATES, "iA").resolve({ error: { error: "incident is resolved" }, response: { ok: false, status: 409 } });
    await settle();
    expect(statusError(v).exists(), "the refusal is shown").toBe(true);
    expect(statusError(v).text()).toBe("incident is resolved");
    expect(vm(v).resolving).toBe(false);
    expect(pending.some((p) => p.path === LIST), "a refused change re-reads nothing").toBe(false);
  });

  it("a refusal without a sentence says the change failed", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Resolve")!.trigger("click");
    await flushPromises();
    take("POST", UPDATES, "iA").resolve({ error: {}, response: { ok: false, status: 500 } });
    await settle();
    expect(statusError(v).text()).toBe("Could not change the status.");
  });

  it("a refusal answered after a project switch is dropped", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    const postA = take("POST", UPDATES, "iA");

    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    postA.resolve({ error: { error: "incident is resolved" }, response: { ok: false, status: 409 } });
    await settle();
    expect(statusError(v).exists(), "A's refusal is not shown on B").toBe(false);
  });
});
