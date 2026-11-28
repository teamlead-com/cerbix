import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IncidentDetailView from "@/views/IncidentDetailView.vue";

// iter-0223: the incident page's reads were already fenced by the workspace (IncidentDetailView.spec.ts
// "workspace fencing"). What is pinned here is what the person TYPED or STARTED on it: the update draft,
// the postmortem draft, their errors, the "Switched to …" notice and the posting flags belong to one
// incident in one workspace. A workspace switch, or another incident opened on the same page (a search
// hit in another organization keeps this route mounted), drops them at once, so a draft written for A
// can never be posted on B; and a post sent before the switch never ends a post sent after it.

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
const uiMock = vi.hoisted(() => ({ takeIncidentNotice: vi.fn(() => "") }));
vi.mock("@/stores/ui", () => ({ useUi: () => uiMock }));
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

const INCIDENTS: Record<string, Obj> = {
  iA: { id: "iA", project_id: "pA", title: "Alpha outage", status: "investigating", impact: "major", source: "manual", started_at: "2026-11-20T10:00:00Z", impacts: [] },
  iB: { id: "iB", project_id: "pB", title: "Bravo outage", status: "investigating", impact: "major", source: "manual", started_at: "2026-11-20T10:00:00Z", impacts: [] },
};
let posts: { id: string; resolve: (v: unknown) => void }[] = [];

const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const route = () => routeHolder.value!;

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  posts = [];
  routeHolder.value = null;
  uiMock.takeIncidentNotice.mockReset().mockReturnValue("");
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
  apiMock.POST.mockImplementation((_path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    return new Promise((resolve) => posts.push({ id: opts?.params?.path?.incidentID ?? "", resolve }));
  });
});
afterEach(() => {
  w?.unmount();
  w = null;
});

async function mountView(): Promise<VueWrapper> {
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
}

describe("IncidentDetailView drafts and posts across a switch (iter-0223)", () => {
  it("a draft update and a postmortem draft typed on A's incident are not carried to B's", async () => {
    const v = await mountView();
    expect(v.text()).toContain("Alpha outage");
    await v.get('[data-testid="update-body"]').setValue("alpha draft — do not post on B");
    vm(v).composer.status = "identified";
    vm(v).updateError = "refused for A";
    vm(v).pm.summary = "alpha postmortem draft";
    vm(v).pmError = "postmortem refused for A";
    await flushPromises();

    await switchToBIncident();
    expect(v.text()).toContain("Bravo outage");
    expect(vm(v).composer.body).toBe("");
    expect(vm(v).composer.status).toBe("");
    expect(vm(v).updateError).toBe("");
    expect(vm(v).pm.summary).toBe("");
    expect(vm(v).pmError).toBe("");
    expect((v.get('[data-testid="update-body"]').element as HTMLTextAreaElement).value).toBe("");
  });

  it("the notice left by /i/:ref for A does not stay after a switch", async () => {
    uiMock.takeIncidentNotice.mockReturnValue("Switched to Acme / alpha to open this incident.");
    const v = await mountView();
    expect(v.find('[data-testid="incident-notice"]').exists()).toBe(true);
    Object.assign(ws, { projectId: "", transitionPending: true, transition: { generation: 2, pendingOrgId: "oB", error: "", failedOrgId: "" } });
    await flushPromises();
    expect(v.find('[data-testid="incident-notice"]').exists()).toBe(false);
  });

  it("an update posted on A and answered after the switch neither blocks B nor ends B's post", async () => {
    const v = await mountView();
    await v.get('[data-testid="update-body"]').setValue("alpha note");
    await v.get('[data-testid="update-post"]').trigger("click");
    await flushPromises();
    expect(posts.map((p) => p.id)).toEqual(["iA"]);
    expect(vm(v).posting).toBe(true);
    const postA = posts.shift()!;

    await switchToBIncident();
    expect(vm(v).posting, "B starts with no post in flight").toBe(false);
    await v.get('[data-testid="update-body"]').setValue("bravo note");
    await v.get('[data-testid="update-post"]').trigger("click");
    await flushPromises();
    expect(posts.map((p) => p.id)).toEqual(["iB"]);
    expect(vm(v).posting).toBe(true);

    postA.resolve({ data: { id: "uA" } });
    await flushPromises();
    expect(vm(v).posting, "B's post owns the flag").toBe(true);
    expect(vm(v).composer.body, "B's draft stays until B's own answer").toBe("bravo note");
  });
});
