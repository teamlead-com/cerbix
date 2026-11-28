import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IncidentDetailView from "@/views/IncidentDetailView.vue";

// iter-0227 M: the incident page's three writes — Acknowledge, Post update / Resolve and Publish
// postmortem — when their request is REJECTED (a transport failure, not an error answer). They had
// no `catch`, so the rejection escaped as an unhandled rejection and the person saw nothing. Each is
// now shown where that action's errors are shown: the update's in the composer, the postmortem's in
// its editor, and Acknowledge's — which had no place, and showed nothing even on a server refusal —
// in a line next to its button. The busy flags end as before. As every answer of this page since
// iter-0223, a failure arriving after another incident is opened or the workspace moves is dropped.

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

const base = { impact: "major", source: "manual", started_at: "2026-11-20T10:00:00Z", impacts: [] };
const INCIDENTS: Record<string, Obj> = {
  iA: { id: "iA", project_id: "pA", title: "Alpha outage", status: "investigating", ...base },
  iR: { id: "iR", project_id: "pA", title: "Alpha resolved", status: "resolved", resolved_at: "2026-11-20T11:00:00Z", ...base },
  iB: { id: "iB", project_id: "pB", title: "Bravo outage", status: "investigating", ...base },
};

interface Pending {
  method: string;
  id: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
function take(method: string, id: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.id === id);
  expect(i, `a pending ${method} for ${id}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
function deferred(method: string) {
  return (_path: string, opts?: { params?: { path?: Record<string, string> } }) =>
    new Promise((resolve, reject) => pending.push({ method, id: opts?.params?.path?.incidentID ?? "", resolve, reject }));
}

const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const route = () => routeHolder.value!;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const button = (w: VueWrapper, text: string) => w.findAll("button").find((b) => norm(b.text()) === text);
const ackError = (w: VueWrapper) => w.find('[data-testid="incident-ack-error"]');
const updateError = (w: VueWrapper) => w.find('[data-testid="update-error"]');
const pmError = (w: VueWrapper) => w.find('[data-testid="postmortem-error"]');

// Unhandled rejections are collected here as well as reported by vitest, so the test that causes one
// names it. A rejection is reported after the microtask queue drains, hence the macrotask wait.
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
  routeHolder.value = null;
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
    const id = opts?.params?.path?.incidentID ?? "";
    if (path === "/api/v1/incidents/{incidentID}") return Promise.resolve({ data: INCIDENTS[id] });
    if (path.endsWith("/updates")) return Promise.resolve({ data: [] });
    if (path.endsWith("/postmortem")) return Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } });
    if (path.endsWith("/phone-activity")) return Promise.resolve({ data: { deliveries: [] } });
    return Promise.resolve({ data: undefined });
  });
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
  expect(w.text()).toContain(INCIDENTS[id].title);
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
async function startPublish(v: VueWrapper) {
  vm(v).pm.summary = "what happened";
  await flushPromises();
  await button(v, "Publish postmortem")!.trigger("click");
  await flushPromises();
  expect(vm(v).pmPosting, "the publish is in flight").toBe(true);
}

describe("IncidentDetailView: a rejected write says so where that action's errors are shown", () => {
  it("Acknowledge: the rejection is shown next to the button, the busy flag ends, nothing is unhandled", async () => {
    const v = await mountView();
    await button(v, "Acknowledge")!.trigger("click");
    await flushPromises();
    expect(vm(v).posting).toBe(true);

    take("POST", "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(ackError(v).exists(), "the error is shown").toBe(true);
    expect(ackError(v).text()).toBe("Could not acknowledge the incident.");
    expect(vm(v).posting, "the busy flag ends").toBe(false);
    expect(button(v, "Acknowledge")!.attributes("disabled"), "Acknowledge is offered again").toBeUndefined();
  });

  it("Acknowledge: a refusal answered by the server is shown next to the button, and the next attempt clears it", async () => {
    const v = await mountView();
    await button(v, "Acknowledge")!.trigger("click");
    await flushPromises();
    take("POST", "iA").resolve({ error: { error: "forbidden" }, response: { ok: false, status: 403 } });
    await settle();
    expect(ackError(v).exists(), "the refusal is shown").toBe(true);
    expect(ackError(v).text()).toBe("forbidden");
    expect(vm(v).posting).toBe(false);

    await button(v, "Acknowledge")!.trigger("click");
    await flushPromises();
    expect(ackError(v).exists(), "a new attempt starts without the old error").toBe(false);
  });

  it("Post update: the rejection is shown in the composer and the busy flag ends", async () => {
    const v = await mountView();
    await v.get('[data-testid="update-body"]').setValue("a note");
    await v.get('[data-testid="update-post"]').trigger("click");
    await flushPromises();
    expect(vm(v).posting).toBe(true);

    take("POST", "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(updateError(v).exists(), "the error is shown").toBe(true);
    expect(updateError(v).text()).toBe("Could not post the update.");
    expect(vm(v).posting).toBe(false);
    expect(vm(v).composer.body, "the draft is kept for another attempt").toBe("a note");
  });

  it("Resolve: the rejection is shown in the composer and the busy flag ends", async () => {
    const v = await mountView();
    await button(v, "Resolve")!.trigger("click");
    await flushPromises();
    take("POST", "iA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(updateError(v).text()).toBe("Could not post the update.");
    expect(vm(v).posting).toBe(false);
  });

  it("Publish postmortem: the rejection is shown in the editor and the busy flag ends", async () => {
    const v = await mountView("iR");
    await startPublish(v);

    take("PUT", "iR").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(pmError(v).exists(), "the error is shown").toBe(true);
    expect(pmError(v).text()).toBe("Could not publish the postmortem.");
    expect(vm(v).pmPosting).toBe(false);
    expect(vm(v).pm.summary, "the draft is kept for another attempt").toBe("what happened");
  });
});

describe("IncidentDetailView: a write rejected after a switch shows nothing on the new tenant", () => {
  it("Acknowledge sent on A and rejected after the switch to B", async () => {
    const v = await mountView();
    await button(v, "Acknowledge")!.trigger("click");
    await flushPromises();
    const postA = take("POST", "iA");

    await switchToBIncident();
    postA.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(ackError(v).exists(), "A's failure is not shown on B").toBe(false);
    expect(vm(v).posting, "B has no post in flight").toBe(false);
  });

  it("an update sent on A and rejected after the switch to B", async () => {
    const v = await mountView();
    await v.get('[data-testid="update-body"]').setValue("alpha note");
    await v.get('[data-testid="update-post"]').trigger("click");
    await flushPromises();
    const postA = take("POST", "iA");

    await switchToBIncident();
    postA.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(updateError(v).exists(), "A's failure is not shown on B").toBe(false);
    expect(vm(v).updateError).toBe("");
    expect(vm(v).posting).toBe(false);
  });

  it("a postmortem published on A and rejected after the switch to B", async () => {
    const v = await mountView("iR");
    await startPublish(v);
    const putA = take("PUT", "iR");

    await switchToBIncident();
    putA.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(vm(v).pmError, "A's failure is not kept for B").toBe("");
    expect(vm(v).pmPosting).toBe(false);
  });

  it("an Acknowledge error shown for A is cleared by the switch", async () => {
    const v = await mountView();
    await button(v, "Acknowledge")!.trigger("click");
    await flushPromises();
    take("POST", "iA").resolve({ error: { error: "forbidden" }, response: { ok: false, status: 403 } });
    await settle();
    expect(ackError(v).exists()).toBe(true);

    await switchToBIncident();
    expect(ackError(v).exists(), "A's refusal is not shown on B").toBe(false);
  });
});
