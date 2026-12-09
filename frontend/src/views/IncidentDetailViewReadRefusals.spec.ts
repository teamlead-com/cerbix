import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IncidentDetailView from "@/views/IncidentDetailView.vue";

// iter-0229 (D-0294) C, the incident page: a read REFUSED by the server (an error answer, not a
// rejected request) was drawn as empty data. A refused timeline read was "No updates yet."; a refused
// postmortem read was no postmortem at all — the editor of a NEW postmortem was offered, whose Publish
// would replace the one the reader could not read. Both are now said in the page's error line
// (`incident-load-error`), and the postmortem part offers nothing until it is read; a postmortem that
// does not exist (404) still offers the editor. The postmortem's save error names what its button
// says: "Could not save the postmortem." under "Save postmortem", "Could not publish the postmortem."
// under "Publish postmortem". As every answer since iter-0223, a refusal of a read made for the
// incident or workspace just left is dropped.
const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routeHolder = vi.hoisted(() => ({ value: null as null | { params: { id: string } } }));
vi.mock("vue-router", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useRoute: () => (routeHolder.value ??= reactive({ params: { id: "iA" } })),
    RouterLink: { props: ["to"], template: "<a><slot /></a>" },
  };
});
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
// iter-0229 round 2: the reader without write rights is a case of its own (defect I part 2).
const sessionFlags = vi.hoisted(() => ({ canWrite: true }));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => sessionFlags.canWrite, telephonyEnabled: false }) }));
vi.mock("@/stores/ui", () => ({ useUi: () => ({ takeIncidentNotice: () => "" }) }));
const workspaceMock = vi.hoisted(() => ({
  init: vi.fn(() => Promise.resolve()),
  orgId: "oA",
  projectId: "pA",
  orgName: "Acme",
  projectName: "alpha",
  transitionPending: false,
  transitionError: "",
  transition: { generation: 1, pendingOrgId: "", error: "", failedOrgId: "" },
}));
const ws = reactive(workspaceMock);
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => ws }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const refused = (status: number, error: unknown = { error: "database unavailable" }) => ({ data: undefined, error, response: { ok: false, status } });
const NOT_FOUND = refused(404, { error: "not found" });

const base = { impact: "major", source: "manual", started_at: "2026-11-20T10:00:00Z", impacts: [] };
const resolvedAt = { status: "resolved", resolved_at: "2026-11-20T11:00:00Z" };
const update = (body: string, status = "investigating") => ({ id: `u-${body}`, status, body, created_at: "2026-11-20T10:01:00Z" });
const PM_BODY = "## Summary\nalpha stored summary";
const storedPm = (body = PM_BODY) => ({ body, author: "ada@example.com", published_at: "2026-11-20T12:00:00Z" });

// The server's answers, per incident; a test changes them before the read it is about.
let incidents: Record<string, Obj> = {};
let updates: Record<string, unknown> = {};
let postmortems: Record<string, unknown> = {};
// Reads of these incidents stay pending until the test answers them with `take`.
let held = new Set<string>();

interface Pending {
  method: string;
  path: string;
  id: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
function take(method: string, path: string, id: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.id === id);
  expect(i, `a pending ${method} ${path} for ${id}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const INCIDENT = "/api/v1/incidents/{incidentID}";
const UPDATES = "/api/v1/incidents/{incidentID}/updates";
const POSTMORTEM = "/api/v1/incidents/{incidentID}/postmortem";
const PHONE = "/api/v1/incidents/{incidentID}/phone-activity";
function answer(path: string, id: string): unknown {
  if (path === INCIDENT) return incidents[id] ? ok(incidents[id]) : NOT_FOUND;
  if (path === UPDATES) return updates[id] ?? ok([]);
  if (path === POSTMORTEM) return postmortems[id] ?? NOT_FOUND;
  if (path === PHONE) return ok({ deliveries: [] });
  if (path === "/api/v1/monitors/{monitorID}") return ok({ id: "m1", name: "checkout-http" });
  return ok(undefined);
}

const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const route = () => routeHolder.value!;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const button = (w: VueWrapper, text: string) => w.findAll("button").find((b) => norm(b.text()) === text);
const pageError = (w: VueWrapper) => w.find('[data-testid="incident-load-error"]');
const pmError = (w: VueWrapper) => w.find('[data-testid="postmortem-error"]');
const updateError = (w: VueWrapper) => w.find('[data-testid="update-error"]');

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  held = new Set();
  routeHolder.value = null;
  incidents = {};
  updates = {};
  postmortems = {};
  Object.assign(ws, {
    orgId: "oA",
    projectId: "pA",
    orgName: "Acme",
    projectName: "alpha",
    transitionPending: false,
    transitionError: "",
    transition: { generation: 1, pendingOrgId: "", error: "", failedOrgId: "" },
  });
  apiMock.GET.mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const id = opts?.params?.path?.incidentID ?? opts?.params?.path?.monitorID ?? "";
    if (held.has(id)) return new Promise((resolve, reject) => pending.push({ method: "GET", path, id, resolve, reject }));
    return Promise.resolve(answer(path, id));
  });
  const deferred = (method: string) => (path: string, opts?: { params?: { path?: Record<string, string> } }) =>
    new Promise((resolve, reject) => pending.push({ method, path, id: opts?.params?.path?.incidentID ?? "", resolve, reject }));
  apiMock.POST.mockImplementation(deferred("POST"));
  apiMock.PUT.mockImplementation(deferred("PUT"));
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
  sessionFlags.canWrite = true;
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});

async function mountView(id = "iA"): Promise<VueWrapper> {
  routeHolder.value = reactive({ params: { id } });
  w = mount(IncidentDetailView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
/** ws.selectOrg to B, with B's incident opened on the same page (a search hit keeps the route mounted). */
async function switchToBIncident() {
  Object.assign(ws, { projectId: "", transitionPending: true, transition: { generation: 2, pendingOrgId: "oB", error: "", failedOrgId: "" } });
  await flushPromises();
  Object.assign(ws, { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta", transitionPending: false, transition: { generation: 2, pendingOrgId: "", error: "", failedOrgId: "" } });
  route().params.id = "iB";
  await flushPromises();
  expect(w!.text()).toContain("Bravo outage");
}

function seed() {
  incidents = {
    iA: { id: "iA", project_id: "pA", title: "Alpha outage", status: "investigating", ...base },
    iR: { id: "iR", project_id: "pA", title: "Alpha resolved", ...resolvedAt, ...base },
    iB: { id: "iB", project_id: "pB", title: "Bravo outage", status: "investigating", ...base },
  };
}
beforeEach(seed);

describe("IncidentDetailView: a refused read is an error, not empty data", () => {
  it("the timeline read refused: the page's error line says so, and the timeline does not say \"No updates yet.\"", async () => {
    updates.iA = refused(500);
    const v = await mountView("iA");
    expect(v.text(), "the incident is shown").toContain("Alpha outage");
    expect(pageError(v).exists(), "the refusal is shown").toBe(true);
    expect(norm(pageError(v).text())).toBe("Could not load the timeline.");
    expect(v.text(), "a refused read is not an empty timeline").not.toContain("No updates yet.");
  });

  it("the postmortem read refused: the error is shown and no empty editor is offered as if there were none", async () => {
    postmortems.iR = refused(500);
    const v = await mountView("iR");
    expect(v.text()).toContain("Alpha resolved");
    expect(pageError(v).exists(), "the refusal is shown").toBe(true);
    expect(norm(pageError(v).text())).toBe("Could not load the postmortem.");
    expect(button(v, "Publish postmortem"), "a refused read is not a missing postmortem").toBeUndefined();
    expect(v.text()).not.toContain("A postmortem can be published once the incident is resolved.");
  });

  it("both refused: both are said in the one error line", async () => {
    updates.iR = refused(503);
    postmortems.iR = refused(500);
    const v = await mountView("iR");
    expect(norm(pageError(v).text())).toBe("Could not load the timeline. Could not load the postmortem.");
  });

  it("a postmortem that does not exist (404) offers the editor and says nothing", async () => {
    const v = await mountView("iR");
    expect(pageError(v).exists()).toBe(false);
    expect(button(v, "Publish postmortem"), "the editor of a new postmortem").toBeTruthy();
  });

  it("a stored postmortem is shown, with no error", async () => {
    postmortems.iR = ok(storedPm());
    const v = await mountView("iR");
    expect(pageError(v).exists()).toBe(false);
    expect(v.text()).toContain("alpha stored summary");
  });
});

describe("IncidentDetailView: the postmortem's save error names what its button says", () => {
  async function editStored(v: VueWrapper) {
    await button(v, "Edit")!.trigger("click");
    await flushPromises();
    expect(button(v, "Save postmortem"), "the button reads Save postmortem").toBeTruthy();
    vm(v).pm.summary = "alpha changed summary";
    await flushPromises();
    await button(v, "Save postmortem")!.trigger("click");
    await flushPromises();
    expect(vm(v).pmPosting).toBe(true);
  }

  it("Save postmortem rejected: \"Could not save the postmortem.\"", async () => {
    postmortems.iR = ok(storedPm());
    const v = await mountView("iR");
    await editStored(v);
    take("PUT", "/api/v1/incidents/{incidentID}/postmortem", "iR").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled).toEqual([]);
    expect(pmError(v).text()).toBe("Could not save the postmortem.");
  });

  it("Save postmortem refused without a sentence: \"Could not save the postmortem.\"", async () => {
    postmortems.iR = ok(storedPm());
    const v = await mountView("iR");
    await editStored(v);
    take("PUT", "/api/v1/incidents/{incidentID}/postmortem", "iR").resolve(refused(500, {}));
    await settle();
    expect(pmError(v).text()).toBe("Could not save the postmortem.");
  });

  it("Publish postmortem refused without a sentence: \"Could not publish the postmortem.\"", async () => {
    const v = await mountView("iR");
    vm(v).pm.summary = "alpha first summary";
    await flushPromises();
    await button(v, "Publish postmortem")!.trigger("click");
    await flushPromises();
    take("PUT", "/api/v1/incidents/{incidentID}/postmortem", "iR").resolve(refused(500, {}));
    await settle();
    expect(pmError(v).text()).toBe("Could not publish the postmortem.");
  });

  it("the server's sentence is shown as it is", async () => {
    postmortems.iR = ok(storedPm());
    const v = await mountView("iR");
    await editStored(v);
    take("PUT", "/api/v1/incidents/{incidentID}/postmortem", "iR").resolve(refused(400, { error: "postmortem requires a resolved incident" }));
    await settle();
    expect(pmError(v).text()).toBe("postmortem requires a resolved incident");
  });
});

describe("IncidentDetailView: a refused read made for the tenant just left is not shown", () => {
  it("A's reads refused after the switch to B", async () => {
    held = new Set(["iA"]);
    const v = await mountView("iA");
    const readsA = [take("GET", INCIDENT, "iA"), take("GET", UPDATES, "iA"), take("GET", POSTMORTEM, "iA")];
    await switchToBIncident();
    readsA[0].resolve(ok(incidents.iA));
    readsA[1].resolve(refused(500));
    readsA[2].resolve(refused(500));
    await settle();
    expect(pageError(v).exists(), "A's refusals are not B's errors").toBe(false);
    expect(v.text()).not.toContain("Alpha outage");
    expect(v.text()).toContain("No updates yet.");
  });

  it("A's refusal shown on A is gone on B", async () => {
    updates.iA = refused(500);
    const v = await mountView("iA");
    expect(pageError(v).exists()).toBe(true);
    await switchToBIncident();
    expect(pageError(v).exists(), "A's refusal is not shown on B").toBe(false);
  });
});

// iter-0229 round 2 (D-0294), defect I part 1: the timeline and postmortem reads sat in one
// `Promise.all` with the incident read, so a REJECTED (transport) timeline or postmortem read took the
// whole page to "Could not load the incident." while a refused one (C) kept the incident on screen. A
// rejection of either now behaves exactly as its refusal; only a failure of the incident read itself
// is "Could not load the incident.".
const TIMELINE_UNREAD = "Could not load the timeline.";
const PM_UNREAD = "Could not load the postmortem.";
/** Mounts with the incident's reads pending, then answers them: `fail` names the ones to reject. */
async function mountWithRejected(id: string, fail: string[], answers: Record<string, unknown> = {}): Promise<VueWrapper> {
  held = new Set([id]);
  const v = await mountView(id);
  for (const path of [INCIDENT, UPDATES, POSTMORTEM]) {
    const r = take("GET", path, id);
    if (fail.includes(path)) r.reject(new TypeError("Failed to fetch"));
    else r.resolve(answers[path] ?? answer(path, id));
  }
  held = new Set();
  await settle();
  return v;
}

describe("IncidentDetailView: a rejected timeline or postmortem read is said as its refusal is (iter-0229 round 2 I)", () => {
  it("the timeline read rejected: the incident stays, the error line says so, no \"No updates yet.\"", async () => {
    const v = await mountWithRejected("iR", [UPDATES], { [POSTMORTEM]: ok(storedPm()) });
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(v.text(), "the incident is shown").toContain("Alpha resolved");
    expect(norm(pageError(v).text())).toBe(TIMELINE_UNREAD);
    expect(v.text(), "a rejected read is not an empty timeline").not.toContain("No updates yet.");
    expect(v.text(), "the postmortem read is kept").toContain("alpha stored summary");
  });

  it("the postmortem read rejected: the incident and its timeline stay, no editor of a new postmortem", async () => {
    const v = await mountWithRejected("iR", [POSTMORTEM], { [UPDATES]: ok([update("alpha timeline note", "resolved")]) });
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(v.text(), "the incident is shown").toContain("Alpha resolved");
    expect(norm(pageError(v).text())).toBe(PM_UNREAD);
    expect(v.text(), "the timeline read is kept").toContain("alpha timeline note");
    expect(button(v, "Publish postmortem"), "a rejected read is not a missing postmortem").toBeUndefined();
    expect(v.text()).not.toContain("A postmortem can be published once the incident is resolved.");
    expect(v.text()).not.toContain("No postmortem yet.");
  });

  it("both rejected: both are said in the one error line, and the incident stays", async () => {
    const v = await mountWithRejected("iR", [UPDATES, POSTMORTEM]);
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(v.text()).toContain("Alpha resolved");
    expect(norm(pageError(v).text())).toBe(`${TIMELINE_UNREAD} ${PM_UNREAD}`);
  });

  it("the incident read rejected: \"Could not load the incident.\" and no incident, whatever the other reads answered", async () => {
    const v = await mountWithRejected("iR", [INCIDENT], { [POSTMORTEM]: ok(storedPm()) });
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(norm(pageError(v).text())).toBe("Could not load the incident.");
    expect(v.text()).not.toContain("Alpha resolved");
    expect(v.text(), "the postmortem of an incident not shown is not shown").not.toContain("alpha stored summary");
  });

  it("A's timeline and postmortem reads rejected after the switch to B show nothing on B", async () => {
    held = new Set(["iA"]);
    const v = await mountView("iA");
    const readsA = [take("GET", INCIDENT, "iA"), take("GET", UPDATES, "iA"), take("GET", POSTMORTEM, "iA")];
    await switchToBIncident();
    readsA[0].resolve(ok(incidents.iA));
    readsA[1].reject(new TypeError("Failed to fetch"));
    readsA[2].reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(pageError(v).exists(), "A's rejections are not B's errors").toBe(false);
    expect(v.text()).toContain("Bravo outage");
    expect(v.text()).not.toContain("Alpha outage");
  });

  it("A's incident read rejected after the switch to B shows nothing on B", async () => {
    held = new Set(["iA"]);
    const v = await mountView("iA");
    const readsA = [take("GET", INCIDENT, "iA"), take("GET", UPDATES, "iA"), take("GET", POSTMORTEM, "iA")];
    await switchToBIncident();
    readsA[0].reject(new TypeError("Failed to fetch"));
    readsA[1].resolve(ok([]));
    readsA[2].resolve(NOT_FOUND);
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(pageError(v).exists(), "A's rejection is not B's error").toBe(false);
    expect(v.text()).toContain("Bravo outage");
  });
});

// iter-0229 round 2 (D-0294), defect I part 2: a reader WITHOUT write rights, on a resolved incident
// with no postmortem, was told "A postmortem can be published once the incident is resolved." — about
// an incident that is resolved, and an action this reader cannot take. Such a reader is told there is
// no postmortem yet, in the same line.
describe("IncidentDetailView: the postmortem part for a reader without write rights (iter-0229 round 2 I)", () => {
  it("a resolved incident without a postmortem: \"No postmortem yet.\", not that one can be published once resolved", async () => {
    sessionFlags.canWrite = false;
    const v = await mountView("iR");
    expect(v.text()).toContain("Alpha resolved");
    expect(v.text()).not.toContain("A postmortem can be published once the incident is resolved.");
    expect(v.text()).toContain("No postmortem yet.");
    expect(button(v, "Publish postmortem"), "no editor for a reader").toBeUndefined();
  });

  it("an unresolved incident still says a postmortem can be published once it is resolved", async () => {
    sessionFlags.canWrite = false;
    const v = await mountView("iA");
    expect(v.text()).toContain("A postmortem can be published once the incident is resolved.");
    expect(v.text()).not.toContain("No postmortem yet.");
  });

  it("an unread postmortem says neither: the error line says it could not be read", async () => {
    sessionFlags.canWrite = false;
    postmortems.iR = refused(500);
    const v = await mountView("iR");
    expect(norm(pageError(v).text())).toBe(PM_UNREAD);
    expect(v.text()).not.toContain("No postmortem yet.");
    expect(v.text()).not.toContain("A postmortem can be published once the incident is resolved.");
  });

  it("a stored postmortem is shown to the reader, without an Edit button", async () => {
    sessionFlags.canWrite = false;
    postmortems.iR = ok(storedPm());
    const v = await mountView("iR");
    expect(v.text()).toContain("alpha stored summary");
    expect(v.text()).not.toContain("No postmortem yet.");
    expect(button(v, "Edit")).toBeUndefined();
  });

  it("a writer on a resolved incident without a postmortem gets the editor, not \"No postmortem yet.\"", async () => {
    const v = await mountView("iR");
    expect(button(v, "Publish postmortem")).toBeTruthy();
    expect(v.text()).not.toContain("No postmortem yet.");
  });
});

// iter-0232 round 3 (follow-up, rule 3): the timeline read was judged with `refused()` and then taken as
// `data ?? []`, so a 2xx WITHOUT a body was an empty timeline. It is unread; a JSON `null` is empty.
describe("IncidentDetailView: a timeline answered 200 without a body (iter-0232 round 3, rule 3)", () => {
  it("is said as unread, not \"No updates yet.\"", async () => {
    updates.iA = { data: undefined, error: undefined, response: { ok: true, status: 200 } };
    const v = await mountView("iA");
    expect(norm(pageError(v).text())).toBe("Could not load the timeline.");
    expect(v.text()).not.toContain("No updates yet.");
  });
});
