import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IncidentDetailView from "@/views/IncidentDetailView.vue";

// iter-0229 (D-0294) D, iter-0227 round 1 item 4: after a note (or Resolve) was accepted, `addUpdate`
// called `load()`, which moved `loadTicket` and ran `clearLoadedData()`: the whole page emptied and
// refilled — the header, the timeline and the affected monitor went blank while it re-read, the
// postmortem editor closed and lost its draft, and the answer of another action in flight (a
// postmortem publish, guarded by `loadTicket`) was dropped. The re-read after a note now refreshes the
// incident, its timeline, its postmortem and the Phone panel in place, without clearing and without
// moving `loadTicket`; a failed re-read keeps the page and says so in its error line. `load()` and its
// clearing stay for another incident or another workspace, and a re-read answering after one is
// dropped.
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
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true, telephonyEnabled: false }) }));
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

// iP is not reachable in the product — the server keeps a postmortem only on a resolved incident and a
// note only on an unresolved one (iter-0227 § D) — and stands for any state the page holds while it
// re-reads after a note: the postmortem editor open with a draft, and a publish in flight.
function seed() {
  incidents = {
    iA: { id: "iA", project_id: "pA", title: "Alpha outage", status: "investigating", monitor_id: "m1", ...base },
    iP: { id: "iP", project_id: "pA", title: "Alpha with a postmortem", status: "monitoring", ...base },
    iB: { id: "iB", project_id: "pB", title: "Bravo outage", status: "investigating", ...base },
  };
  updates = { iA: ok([update("first alpha note")]), iP: ok([update("first alpha note")]), iB: ok([update("bravo note")]) };
  postmortems = { iP: ok(storedPm()) };
}
beforeEach(seed);

/** Posts a note on the open incident; the POST is accepted and the page's re-reads stay pending. */
async function postNote(v: VueWrapper, id: string, body = "second alpha note") {
  await v.get('[data-testid="update-body"]').setValue(body);
  await v.get('[data-testid="update-post"]').trigger("click");
  await flushPromises();
  held.add(id);
  if (id !== "m1") held.add("m1");
  updates[id] = ok([update("first alpha note"), update(body)]);
  take("POST", UPDATES, id).resolve(ok(update(body)));
  await flushPromises();
}
/** Answers the re-reads that followed the note, as the server holds them now. */
async function answerReReads(id: string) {
  for (const path of [INCIDENT, UPDATES, POSTMORTEM]) take("GET", path, id).resolve(answer(path, id));
  for (const p of pending.filter((x) => x.method === "GET" && x.id === id)) {
    pending.splice(pending.indexOf(p), 1);
    p.resolve(answer(p.path, id));
  }
  await settle();
}

describe("IncidentDetailView: the re-read after a posted note refreshes the page in place (iter-0229 D)", () => {
  it("the header, the timeline and the affected monitor stay on the page while it re-reads", async () => {
    const v = await mountView("iA");
    expect(v.text()).toContain("checkout-http");
    await postNote(v, "iA");
    expect(v.text(), "the header stays").toContain("Alpha outage");
    expect(v.text(), "the timeline stays").toContain("first alpha note");
    expect(v.text(), "the affected monitor stays").toContain("checkout-http");
    expect(v.find('[data-testid="update-body"]').exists(), "the composer stays").toBe(true);

    await answerReReads("iA");
    expect(v.text(), "the note is on the timeline").toContain("second alpha note");
    expect(v.text()).toContain("checkout-http");
    expect(vm(v).composer.body, "the composer is emptied after the post").toBe("");
    expect(vm(v).posting).toBe(false);
  });

  it("the postmortem editor and its draft stay open across the re-read", async () => {
    const v = await mountView("iP");
    await button(v, "Edit")!.trigger("click");
    vm(v).pm.summary = "alpha draft summary";
    await flushPromises();
    await postNote(v, "iP");
    await answerReReads("iP");
    expect(vm(v).editingPm, "the editor stays open").toBe(true);
    expect(vm(v).pm.summary, "the draft is kept").toBe("alpha draft summary");
  });

  it("a publish in flight during the re-read still shows its refusal", async () => {
    const v = await mountView("iP");
    await button(v, "Edit")!.trigger("click");
    vm(v).pm.summary = "alpha draft summary";
    await flushPromises();
    await button(v, "Save postmortem")!.trigger("click");
    await flushPromises();
    const put = take("PUT", POSTMORTEM, "iP");
    await postNote(v, "iP");
    await answerReReads("iP");
    put.resolve(refused(400, { error: "postmortem refused" }));
    await settle();
    expect(vm(v).pmError, "the publish's answer is applied").toBe("postmortem refused");
    expect(pmError(v).text()).toBe("postmortem refused");
    expect(vm(v).pmPosting).toBe(false);
  });

  it("a postmortem saved while the re-read is in flight is not replaced by that older read", async () => {
    const v = await mountView("iP");
    await button(v, "Edit")!.trigger("click");
    vm(v).pm.summary = "alpha new summary";
    await flushPromises();
    await button(v, "Save postmortem")!.trigger("click");
    await flushPromises();
    const put = take("PUT", POSTMORTEM, "iP");
    await postNote(v, "iP");
    put.resolve(ok(storedPm("## Summary\nalpha new summary")));
    await settle();
    expect(v.text()).toContain("alpha new summary");
    await answerReReads("iP"); // its postmortem read answers with the body stored before
    expect(v.text(), "the saved postmortem stays").toContain("alpha new summary");
    expect(v.text()).not.toContain("alpha stored summary");
  });

  it("Resolve refreshes in place: the page shows the incident resolved and offers the postmortem editor", async () => {
    const v = await mountView("iA");
    await button(v, "Resolve")!.trigger("click");
    await flushPromises();
    held.add("iA");
    held.add("m1");
    incidents.iA = { ...incidents.iA, ...resolvedAt };
    take("POST", UPDATES, "iA").resolve(ok(update("Resolved.", "resolved")));
    await flushPromises();
    expect(v.text(), "the header stays while it re-reads").toContain("Alpha outage");
    await answerReReads("iA");
    expect(button(v, "Publish postmortem"), "the editor of a new postmortem").toBeTruthy();
    expect(v.find('[data-testid="update-body"]').exists(), "no composer on a resolved incident").toBe(false);
  });

  it("a refused re-read keeps the page and says the update was posted", async () => {
    const v = await mountView("iA");
    await postNote(v, "iA");
    take("GET", INCIDENT, "iA").resolve(refused(500));
    take("GET", UPDATES, "iA").resolve(answer(UPDATES, "iA"));
    take("GET", POSTMORTEM, "iA").resolve(NOT_FOUND);
    await settle();
    expect(v.text(), "the page is kept").toContain("Alpha outage");
    expect(pageError(v).exists(), "the failed re-read is shown").toBe(true);
    expect(norm(pageError(v).text())).toBe("The update was posted, but the incident could not be reloaded.");
    expect(updateError(v).exists(), "the post itself did not fail").toBe(false);
    expect(vm(v).posting).toBe(false);
  });

  it("a rejected re-read keeps the page and says the update was posted", async () => {
    const v = await mountView("iA");
    await postNote(v, "iA");
    // iter-0229 round 2 I: each part of the re-read settles on its own, so the others are answered too.
    take("GET", UPDATES, "iA").reject(new TypeError("Failed to fetch"));
    take("GET", INCIDENT, "iA").resolve(answer(INCIDENT, "iA"));
    take("GET", POSTMORTEM, "iA").resolve(NOT_FOUND);
    await settle();
    expect(unhandled).toEqual([]);
    expect(v.text()).toContain("Alpha outage");
    expect(norm(pageError(v).text())).toBe("The update was posted, but the incident could not be reloaded.");
    expect(updateError(v).exists()).toBe(false);
    expect(vm(v).posting).toBe(false);
  });
});

describe("IncidentDetailView: the re-read after a note, across a switch (iter-0229 D)", () => {
  it("A's re-read answering after the switch to B is not drawn on B", async () => {
    const v = await mountView("iA");
    await postNote(v, "iA");
    await switchToBIncident();
    await answerReReads("iA");
    expect(v.text(), "B's incident stays").toContain("Bravo outage");
    expect(v.text()).toContain("bravo note");
    expect(v.text()).not.toContain("Alpha outage");
    expect(v.text()).not.toContain("second alpha note");
    expect(vm(v).posting).toBe(false);
  });

  it("A's re-read refused after the switch to B shows nothing on B", async () => {
    const v = await mountView("iA");
    await postNote(v, "iA");
    await switchToBIncident();
    take("GET", INCIDENT, "iA").resolve(refused(500));
    take("GET", UPDATES, "iA").resolve(refused(500));
    take("GET", POSTMORTEM, "iA").resolve(refused(500));
    await settle();
    expect(pageError(v).exists(), "A's refusal is not B's error").toBe(false);
    expect(v.text()).toContain("Bravo outage");
  });
});

// iter-0229 round 2 (D-0294), defect I part 1, in the re-read after a note: one `Promise.all` meant a
// REJECTED re-read of one part discarded the answers of the others — an incident moved on by the note,
// or a timeline that now holds it, was not applied because the postmortem's read failed. Each part's
// answer is now applied on its own; a failed part keeps what the page shows and the page says the
// update was posted but the incident could not be reloaded.
const REFRESH_FAILED = "The update was posted, but the incident could not be reloaded.";
describe("IncidentDetailView: a rejected part of the re-read after a note does not discard the others (iter-0229 round 2 I)", () => {
  it("the timeline re-read rejected: the incident's new state and the postmortem are applied, the timeline is kept", async () => {
    const v = await mountView("iP");
    await postNote(v, "iP");
    take("GET", UPDATES, "iP").reject(new TypeError("Failed to fetch"));
    take("GET", INCIDENT, "iP").resolve(ok({ ...incidents.iP, title: "Alpha with a postmortem, identified" }));
    take("GET", POSTMORTEM, "iP").resolve(ok(storedPm("## Summary\nalpha newer summary")));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(v.text(), "the incident's answer is applied").toContain("Alpha with a postmortem, identified");
    expect(v.text(), "the postmortem's answer is applied").toContain("alpha newer summary");
    expect(v.text(), "the timeline shown is kept").toContain("first alpha note");
    expect(norm(pageError(v).text())).toBe(REFRESH_FAILED);
    expect(updateError(v).exists(), "the post itself did not fail").toBe(false);
  });

  // iter-0232 round 4, item 14: the timeline re-read was judged by refused() alone, so a 200 without a
  // body emptied the timeline on screen and said nothing.
  it("the timeline re-read answered 200 without a body: the timeline is kept and the page says it", async () => {
    const v = await mountView("iP");
    await postNote(v, "iP");
    take("GET", UPDATES, "iP").resolve({ data: undefined, error: undefined, response: { ok: true, status: 200 } });
    take("GET", INCIDENT, "iP").resolve(ok({ ...incidents.iP, title: "Alpha with a postmortem, identified" }));
    take("GET", POSTMORTEM, "iP").resolve(ok(storedPm("## Summary\nalpha newer summary")));
    await settle();
    expect(v.text(), "the incident's answer is applied").toContain("Alpha with a postmortem, identified");
    expect(v.text(), "the timeline shown is kept").toContain("first alpha note");
    expect(pageError(v).exists(), "the failed re-read is said").toBe(true);
    expect(norm(pageError(v).text())).toBe(REFRESH_FAILED);
  });

  it("the postmortem re-read rejected: the incident and the timeline are applied, the postmortem is kept", async () => {
    const v = await mountView("iP");
    await postNote(v, "iP");
    take("GET", POSTMORTEM, "iP").reject(new TypeError("Failed to fetch"));
    take("GET", INCIDENT, "iP").resolve(ok({ ...incidents.iP, title: "Alpha with a postmortem, identified" }));
    take("GET", UPDATES, "iP").resolve(answer(UPDATES, "iP"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(v.text()).toContain("Alpha with a postmortem, identified");
    expect(v.text(), "the timeline's answer is applied").toContain("second alpha note");
    expect(v.text(), "the postmortem shown is kept").toContain("alpha stored summary");
    expect(norm(pageError(v).text())).toBe(REFRESH_FAILED);
  });

  it("the incident re-read rejected: the timeline is applied and the page is kept", async () => {
    const v = await mountView("iA");
    await postNote(v, "iA");
    take("GET", INCIDENT, "iA").reject(new TypeError("Failed to fetch"));
    take("GET", UPDATES, "iA").resolve(answer(UPDATES, "iA"));
    take("GET", POSTMORTEM, "iA").resolve(NOT_FOUND);
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(v.text(), "the page is kept").toContain("Alpha outage");
    expect(v.text(), "the timeline's answer is applied").toContain("second alpha note");
    expect(norm(pageError(v).text())).toBe(REFRESH_FAILED);
  });

  it("A's re-read rejected in part after the switch to B shows nothing on B", async () => {
    const v = await mountView("iA");
    await postNote(v, "iA");
    await switchToBIncident();
    take("GET", INCIDENT, "iA").resolve(ok({ ...incidents.iA, title: "Alpha outage, identified" }));
    take("GET", UPDATES, "iA").reject(new TypeError("Failed to fetch"));
    take("GET", POSTMORTEM, "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(pageError(v).exists(), "A's failure is not B's error").toBe(false);
    expect(v.text()).toContain("Bravo outage");
    expect(v.text()).not.toContain("Alpha outage");
  });
});
