import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IncidentsView from "@/views/IncidentsView.vue";

// iter-0229 (D-0294) C, the Incidents page: a read REFUSED by the server (an error answer, not a
// rejected request) was drawn as empty data — the list as "No active incidents.", the selected
// incident's timeline as "No updates yet.", its postmortem as "No postmortem yet", its affected
// monitor as nothing, and the list re-read after an accepted status change as an empty list. Each is
// now said in the error line the page already has for that read: the page's load error, the detail
// panel's (`incident-detail-error`) and the status line (`incident-status-error`). A postmortem that
// does not exist (404) is still "No postmortem yet". As every answer since iter-0223, a refusal of a
// request made for the project just left, or for a selection replaced by a newer one, is dropped.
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
const refused = (status: number, error: unknown = { error: "database unavailable" }) => ({ data: undefined, error, response: { ok: false, status } });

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

const loadError = (v: VueWrapper) => v.find(".bg-down-weak");
const resolvedInc = (id: string, title: string) => inc(id, "pA", title, { status: "resolved", resolved_at: "2026-11-20T11:00:00Z" });
/** A's list with one resolved incident, under the All filter, so that it is selected automatically. */
async function listResolved(v: VueWrapper) {
  vm(v).filter = "all";
  await flushPromises();
  take("GET", LIST, "pA").resolve(ok([resolvedInc("iR", "Alpha resolved")]));
  await flushPromises();
}

describe("IncidentsView: a refused read is an error, not empty data", () => {
  it("the list read refused: the page says it could not load the incidents, not that there are none", async () => {
    const v = await mountView();
    take("GET", LIST, "pA").resolve(refused(500));
    await settle();
    expect(loadError(v).exists(), "the refusal is shown").toBe(true);
    expect(loadError(v).text()).toBe("Could not load incidents.");
    expect(v.text(), "a refused read is not an empty list").not.toContain("No active incidents.");
    expect(vm(v).loading).toBe(false);
  });

  // iter-0232 round 4, item 14: the list was judged by refused() alone, so a 2xx without a body was
  // "No active incidents.".
  it("the list read answered 200 without a body: the page says it could not load the incidents", async () => {
    const v = await mountView();
    take("GET", LIST, "pA").resolve({ data: undefined, error: undefined, response: { ok: true, status: 200 } });
    await settle();
    expect(loadError(v).exists(), "the body-less answer is shown as unread").toBe(true);
    expect(loadError(v).text()).toBe("Could not load incidents.");
    expect(v.text()).not.toContain("No active incidents.");
  });

  it("the timeline read refused: the error is in the Timeline, not \"No updates yet.\"", async () => {
    const v = await mountView();
    await listA(v);
    take("GET", UPDATES, "iA").resolve(refused(500));
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await settle();
    expect(detailError(v).exists(), "the refusal is shown").toBe(true);
    expect(detailError(v).text()).toBe("Could not load the timeline.");
    expect(v.text()).not.toContain("No updates yet.");
    expect(vm(v).detailLoading).toBe(false);
  });

  it("the postmortem read refused: the error is shown and the panel does not say there is none", async () => {
    const v = await mountView();
    await listResolved(v);
    take("GET", UPDATES, "iR").resolve(ok([update("uR", "alpha timeline note")]));
    take("GET", POSTMORTEM, "iR").resolve(refused(500));
    await settle();
    expect(detailError(v).exists(), "the refusal is shown").toBe(true);
    expect(detailError(v).text()).toBe("Could not load the postmortem.");
    expect(v.text(), "a refused read is not a missing postmortem").not.toContain("No postmortem yet");
    expect(v.text(), "the timeline read is kept").toContain("alpha timeline note");
  });

  it("a postmortem that does not exist (404) is still \"No postmortem yet\", with no error", async () => {
    const v = await mountView();
    await listResolved(v);
    take("GET", UPDATES, "iR").resolve(ok([]));
    take("GET", POSTMORTEM, "iR").resolve(refused(404, { error: "not found" }));
    await settle();
    expect(detailError(v).exists()).toBe(false);
    expect(v.text()).toContain("No postmortem yet");
  });

  it("a rejected read of a resolved incident does not say there is no postmortem", async () => {
    const v = await mountView();
    await listResolved(v);
    // iter-0229 round 2 I: the timeline read settles on its own, and the rejection is the postmortem's.
    take("GET", UPDATES, "iR").resolve(ok([]));
    take("GET", POSTMORTEM, "iR").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(detailError(v).text()).toBe("Could not load the postmortem.");
    expect(v.text(), "an unread postmortem is not a missing one").not.toContain("No postmortem yet");
  });

  it("the affected monitor read refused: the error is shown and the timeline kept", async () => {
    const v = await mountView();
    await listA(v, { monitor_id: "m1" });
    take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await flushPromises();
    take("GET", MONITOR, "m1").resolve(refused(403, { error: "forbidden" }));
    await settle();
    expect(detailError(v).exists(), "the refusal is shown").toBe(true);
    expect(detailError(v).text()).toBe("Could not load the affected monitor.");
    expect(v.text()).toContain("alpha timeline note");
    expect(vm(v).detailLoading).toBe(false);
  });

  it("the list re-read after an accepted status change refused: it says so and keeps the list", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    take("POST", UPDATES, "iA").resolve(ok({ id: "u2", status: "identified", body: "" }));
    await flushPromises();
    take("GET", LIST, "pA").resolve(refused(500));
    await settle();
    expect(statusError(v).exists(), "the refusal is shown").toBe(true);
    expect(statusError(v).text()).toBe("The status was changed, but the incidents could not be reloaded.");
    expect(v.text(), "the list is not emptied").toContain("Alpha outage");
    expect(v.text()).toContain("alpha timeline note");
    expect(vm(v).resolving).toBe(false);
  });

  it("a refused read of a selection replaced by a newer one is dropped", async () => {
    const v = await mountView();
    await showA(v);
    await row(v, "Alpha second")!.trigger("click");
    await flushPromises();
    const older = [take("GET", UPDATES, "iA2"), take("GET", POSTMORTEM, "iA2")];
    await row(v, "Alpha outage")!.trigger("click");
    await flushPromises();
    for (const r of older) r.resolve(refused(500));
    await settle();
    expect(detailError(v).exists(), "the older selection's refusal is not shown on the newer").toBe(false);
  });
});

describe("IncidentsView: a refusal of a read made for the project just left is not shown", () => {
  it("A's list refused after the switch to B", async () => {
    const v = await mountView();
    const listARead = take("GET", LIST, "pA");
    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    listARead.resolve(refused(500));
    await settle();
    expect(loadError(v).exists(), "A's refusal is not B's error").toBe(false);
    expect(v.text()).toContain("Bravo outage");
  });

  it("A's selected incident's reads refused after the switch to B", async () => {
    const v = await mountView();
    await listA(v);
    const readsA = [take("GET", UPDATES, "iA"), take("GET", POSTMORTEM, "iA")];
    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    take("GET", UPDATES, "iB").resolve(ok([update("uB", "bravo timeline note")]));
    take("GET", POSTMORTEM, "iB").resolve(refused(404, { error: "not found" }));
    await flushPromises();
    for (const r of readsA) r.resolve(refused(500));
    await settle();
    expect(detailError(v).exists(), "A's refusal is not shown on B").toBe(false);
    expect(v.text()).toContain("bravo timeline note");
  });

  it("A's list re-read after a status change refused after the switch to B", async () => {
    const v = await mountView();
    await showA(v);
    await button(v, "Identified")!.trigger("click");
    await flushPromises();
    take("POST", UPDATES, "iA").resolve(ok({ id: "u2", status: "identified", body: "" }));
    await flushPromises();
    const reReadA = take("GET", LIST, "pA");
    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    reReadA.resolve(refused(500));
    await settle();
    expect(statusError(v).exists(), "A's refusal is not shown on B").toBe(false);
    expect(loadError(v).exists()).toBe(false);
  });
});

// iter-0229 round 2 (D-0294), defect I parts 1 and 3, the Incidents page. The timeline and postmortem
// reads of a selection sat in one `Promise.all`: a REJECTED read of one discarded the answer of the
// other, was always said as "Could not load the timeline." (even when it was the postmortem's), and the
// affected monitor was then not read at all. A rejection of either is now said as its refusal is, and
// the other reads are applied. The postmortem block said "No postmortem yet" while a resolved incident's
// reads were in flight, and offered "Write postmortem" for a postmortem that could not be read (whose
// editor would replace it) or was not read yet.
const PM = { body: "## Summary\nalpha stored summary", author: "ada@example.com", published_at: "2026-11-20T12:00:00Z" };
const pmBlock = (v: VueWrapper) => v.findAll("h3").find((h) => h.text() === "Postmortem")!.element.parentElement!.parentElement!.textContent ?? "";

describe("IncidentsView: a rejected read of the selection does not discard the others (iter-0229 round 2 I)", () => {
  it("the timeline read rejected: the postmortem's answer is shown, the error names the timeline", async () => {
    const v = await mountView();
    await listResolved(v);
    take("GET", UPDATES, "iR").reject(new TypeError("Failed to fetch"));
    take("GET", POSTMORTEM, "iR").resolve(ok(PM));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).text()).toBe("Could not load the timeline.");
    expect(v.text(), "the postmortem's answer is kept").toContain("alpha stored summary");
    expect(v.text()).not.toContain("No updates yet.");
    expect(vm(v).detailLoading).toBe(false);
  });

  it("the postmortem read rejected: the timeline's answer is shown, the error names the postmortem", async () => {
    const v = await mountView();
    await listResolved(v);
    take("GET", UPDATES, "iR").resolve(ok([update("uR", "alpha timeline note")]));
    take("GET", POSTMORTEM, "iR").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).text()).toBe("Could not load the postmortem.");
    expect(v.text(), "the timeline's answer is kept").toContain("alpha timeline note");
    expect(v.text(), "an unread postmortem is not a missing one").not.toContain("No postmortem yet");
    expect(v.text(), "no editor link over an unread postmortem").not.toContain("Write postmortem");
  });

  it("the timeline read rejected: the affected monitor is still read and shown", async () => {
    const v = await mountView();
    await listA(v, { monitor_id: "m1" });
    take("GET", UPDATES, "iA").reject(new TypeError("Failed to fetch"));
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await flushPromises();
    take("GET", MONITOR, "m1").resolve(ok({ id: "m1", name: "checkout-http", status: "down" }));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).text()).toBe("Could not load the timeline.");
    expect(v.text(), "the affected monitor is shown").toContain("checkout-http");
  });

  it("a timeline refusal and a monitor rejection are both named", async () => {
    const v = await mountView();
    await listA(v, { monitor_id: "m1" });
    take("GET", UPDATES, "iA").resolve(refused(500));
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await flushPromises();
    take("GET", MONITOR, "m1").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).text()).toBe("Could not load the timeline. Could not load the affected monitor.");
  });

  it("a partly rejected read of a selection replaced by a newer one is dropped", async () => {
    const v = await mountView();
    await showA(v);
    await row(v, "Alpha second")!.trigger("click");
    await flushPromises();
    const older = [take("GET", UPDATES, "iA2"), take("GET", POSTMORTEM, "iA2")];
    await row(v, "Alpha outage")!.trigger("click");
    await flushPromises();
    older[0].reject(new TypeError("Failed to fetch"));
    older[1].resolve(ok(PM));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).exists(), "the older selection's failure is not shown on the newer").toBe(false);
    expect(v.text(), "nor its postmortem").not.toContain("alpha stored summary");
  });

  it("A's selection's reads rejected in part after the switch to B show nothing on B", async () => {
    const v = await mountView();
    await listA(v);
    const readsA = [take("GET", UPDATES, "iA"), take("GET", POSTMORTEM, "iA")];
    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    take("GET", UPDATES, "iB").resolve(ok([update("uB", "bravo timeline note")]));
    take("GET", POSTMORTEM, "iB").resolve(refused(404, { error: "not found" }));
    await flushPromises();
    readsA[0].reject(new TypeError("Failed to fetch"));
    readsA[1].resolve(ok(PM));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).exists(), "A's failure is not shown on B").toBe(false);
    expect(v.text()).toContain("bravo timeline note");
    expect(v.text(), "A's postmortem is not shown on B").not.toContain("alpha stored summary");
  });
});

describe("IncidentsView: the postmortem block while it is read and when it could not be (iter-0229 round 2 I)", () => {
  it("\"No postmortem yet\" and \"Write postmortem\" are not shown while a resolved incident's reads are in flight", async () => {
    const v = await mountView();
    await listResolved(v);
    expect(vm(v).detailLoading, "the reads are in flight").toBe(true);
    expect(pmBlock(v), "no claim before the read").not.toContain("No postmortem yet");
    expect(pmBlock(v), "no editor link before the read").not.toContain("Write postmortem");
    take("GET", UPDATES, "iR").resolve(ok([]));
    take("GET", POSTMORTEM, "iR").resolve(refused(404, { error: "not found" }));
    await settle();
    expect(pmBlock(v), "after a 404, there is none").toContain("No postmortem yet");
    expect(pmBlock(v)).toContain("Write postmortem");
  });

  it("a refused postmortem read offers no \"Write postmortem\"", async () => {
    const v = await mountView();
    await listResolved(v);
    take("GET", UPDATES, "iR").resolve(ok([]));
    take("GET", POSTMORTEM, "iR").resolve(refused(500));
    await settle();
    expect(detailError(v).text()).toBe("Could not load the postmortem.");
    expect(pmBlock(v)).not.toContain("Write postmortem");
    expect(pmBlock(v)).not.toContain("Edit postmortem");
  });

  it("a stored postmortem offers \"Edit postmortem\" once it is read", async () => {
    const v = await mountView();
    await listResolved(v);
    take("GET", UPDATES, "iR").resolve(ok([]));
    take("GET", POSTMORTEM, "iR").resolve(ok(PM));
    await settle();
    expect(pmBlock(v)).toContain("Edit postmortem");
    expect(pmBlock(v)).toContain("alpha stored summary");
  });

  it("an unresolved incident still says a postmortem can be written once it is resolved", async () => {
    const v = await mountView();
    await listA(v);
    expect(pmBlock(v)).toContain("A postmortem can be written once the incident is resolved.");
  });
});

// iter-0230 (D-0295) F20: the affected monitor was read only after the timeline and the postmortem had
// answered, so the detail panel's "Loading…" lasted two round trips for a monitor incident. Its id is in
// the list's row, so the three reads now start together; every rule of C and I still holds (each read
// settles on its own and is named when it fails, a newer selection or a switch drops the older answers).
describe("IncidentsView: the affected monitor is read together with the timeline and the postmortem (iter-0230 F20)", () => {
  it("the monitor read is sent before the timeline and postmortem answer, and the panel waits for all three", async () => {
    const v = await mountView();
    await listA(v, { monitor_id: "m1" });
    const reads = pending.filter((p) => p.method === "GET").map((p) => `${p.path} ${p.key}`);
    expect(reads, "the three reads are in flight at once").toEqual(
      expect.arrayContaining([`${UPDATES} iA`, `${POSTMORTEM} iA`, `${MONITOR} m1`]),
    );
    take("GET", MONITOR, "m1").resolve(ok({ id: "m1", name: "checkout-http", status: "down" }));
    await flushPromises();
    expect(vm(v).detailLoading, "still loading while the timeline and postmortem are read").toBe(true);
    take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await settle();
    expect(vm(v).detailLoading).toBe(false);
    expect(detailError(v).exists()).toBe(false);
    expect(v.text()).toContain("alpha timeline note");
    expect(v.text(), "the affected monitor is shown").toContain("checkout-http");
  });

  it("an incident without a monitor reads no monitor", async () => {
    const v = await mountView();
    await listA(v);
    expect(pending.some((p) => p.path === MONITOR), "no monitor read").toBe(false);
    take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await settle();
    expect(vm(v).detailLoading).toBe(false);
    expect(detailError(v).exists()).toBe(false);
  });

  it("a monitor rejected first and a postmortem refused later are both named, in the panel's order", async () => {
    const v = await mountView();
    await listA(v, { monitor_id: "m1" });
    take("GET", MONITOR, "m1").reject(new TypeError("Failed to fetch"));
    await flushPromises();
    take("GET", POSTMORTEM, "iA").resolve(refused(500));
    take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).text()).toBe("Could not load the postmortem. Could not load the affected monitor.");
    expect(v.text()).toContain("alpha timeline note");
  });

  it("the older selection's monitor answering after a newer selection is dropped", async () => {
    const v = await mountView();
    await listA(v, { monitor_id: "m1" });
    const olderMonitor = take("GET", MONITOR, "m1");
    await row(v, "Alpha second")!.trigger("click");
    await flushPromises();
    take("GET", UPDATES, "iA2").resolve(ok([update("uA2", "second timeline note")]));
    take("GET", POSTMORTEM, "iA2").resolve(refused(404, { error: "not found" }));
    take("GET", UPDATES, "iA").resolve(ok([update("uA", "alpha timeline note")]));
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await settle();
    olderMonitor.resolve(ok({ id: "m1", name: "checkout-http", status: "down" }));
    await settle();
    expect(v.text()).toContain("second timeline note");
    expect(v.text(), "the older selection's monitor is not shown").not.toContain("checkout-http");
  });

  it("A's monitor answering after the switch to B is not shown on B", async () => {
    const v = await mountView();
    await listA(v, { monitor_id: "m1" });
    const monitorA = take("GET", MONITOR, "m1");
    await switchOrg();
    take("GET", LIST, "pB").resolve(ok([inc("iB", "pB", "Bravo outage")]));
    await flushPromises();
    take("GET", UPDATES, "iB").resolve(ok([update("uB", "bravo timeline note")]));
    take("GET", POSTMORTEM, "iB").resolve(refused(404, { error: "not found" }));
    await flushPromises();
    monitorA.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(detailError(v).exists(), "A's failure is not shown on B").toBe(false);
    expect(v.text()).toContain("bravo timeline note");
  });
});

// iter-0232 round 3 (follow-up, rule 3): the timeline read was judged with `refused()` and then taken as
// `data ?? []`, so a 2xx WITHOUT a body was an empty timeline ("No updates yet."). It is unread; a JSON
// `null` is still an empty timeline.
describe("IncidentsView: a timeline answered 200 without a body (iter-0232 round 3, rule 3)", () => {
  it("is said as unread, not \"No updates yet.\"", async () => {
    const v = await mountView();
    await listA(v);
    take("GET", UPDATES, "iA").resolve({ data: undefined, error: undefined, response: { ok: true, status: 200 } });
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await settle();
    expect(detailError(v).text()).toBe("Could not load the timeline.");
    expect(v.text()).not.toContain("No updates yet.");
  });

  it("a JSON null timeline is an empty timeline", async () => {
    const v = await mountView();
    await listA(v);
    take("GET", UPDATES, "iA").resolve(ok(null));
    take("GET", POSTMORTEM, "iA").resolve(refused(404, { error: "not found" }));
    await settle();
    expect(detailError(v).exists()).toBe(false);
    expect(v.text()).toContain("No updates yet.");
  });
});
