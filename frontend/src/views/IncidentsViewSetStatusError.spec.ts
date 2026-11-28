import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IncidentsView from "@/views/IncidentsView.vue";

// The quick status change of the Incidents page (Set status, Resolve) when its request is REJECTED —
// a transport failure, not an error answer. It used to have no `catch`, so the rejection escaped as an
// unhandled rejection and the person saw nothing. It is now shown under the status controls of the
// selected incident; the busy flag ends as before; and, as for every mutation of this page since
// iter-0223, a failure of a change sent for the project just left is dropped without a trace on the
// current one. The same holds for the re-read of the list after an accepted change.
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

/** A's list with two incidents; the first is selected and its timeline answered. */
async function showA(v: VueWrapper) {
  take("GET", LIST, "pA").resolve(ok([inc("iA", "pA", "Alpha outage"), inc("iA2", "pA", "Alpha second")]));
  await flushPromises();
  take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
  take("GET", POSTMORTEM, "iA").resolve(ok(null));
  await flushPromises();
  expect(v.text()).toContain("alpha timeline note");
}

describe("IncidentsView: a rejected status change", () => {
  it("Set status: the error is shown, the busy flag ends, nothing is left unhandled", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    expect(vm(v).resolving).toBe(true);

    take("POST", UPDATES, "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(statusError(v).exists(), "the error is shown").toBe(true);
    expect(statusError(v).text()).toBe("Could not change the status.");
    expect(vm(v).resolving, "the busy flag ends").toBe(false);
    expect(button(v, "Identified")!.attributes("disabled"), "the controls are offered again").toBeUndefined();
  });

  it("Resolve: the error is shown and the busy flag ends", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Resolve")!.trigger("click");
    await flushPromises();
    expect(button(v, "Resolving…"), "the resolve is in flight").toBeTruthy();

    take("POST", UPDATES, "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled).toEqual([]);
    expect(statusError(v).text()).toBe("Could not change the status.");
    expect(vm(v).resolving).toBe(false);
    expect(button(v, "Resolve"), "Resolve is offered again").toBeTruthy();
  });

  it("an accepted change whose list re-read is rejected says so, and the busy flag ends", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    take("POST", UPDATES, "iA").resolve(ok({ id: "u-new" }));
    await flushPromises();
    take("GET", LIST, "pA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled).toEqual([]);
    expect(statusError(v).text()).toBe("The status was changed, but the incidents could not be reloaded.");
    expect(vm(v).resolving).toBe(false);
  });

  it("the error is cleared by the next attempt and by selecting another incident", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    take("POST", UPDATES, "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(statusError(v).exists()).toBe(true);

    await button(v, "Monitoring")!.trigger("click");
    await flushPromises();
    expect(statusError(v).exists(), "a new attempt starts without the old error").toBe(false);
    take("POST", UPDATES, "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(statusError(v).exists()).toBe(true);

    const second = v.findAll("button").find((b) => b.text().includes("Alpha second"));
    await second!.trigger("click");
    await flushPromises();
    expect(statusError(v).exists(), "the error of one incident is not shown on another").toBe(false);
  });

  it("a rejection after a project switch is dropped: no error on the new project, its change keeps the flag", async () => {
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
    expect(vm(v).resolving).toBe(true);

    postA.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(statusError(v).exists(), "A's failure is not shown on B").toBe(false);
    expect(vm(v).resolving, "B's change still owns the flag").toBe(true);
  });

  it("an error shown for A is cleared on the switch", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    take("POST", UPDATES, "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(statusError(v).exists()).toBe(true);

    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    expect(statusError(v).exists()).toBe(false);
    expect(vm(v).statusError).toBe("");
  });
});
