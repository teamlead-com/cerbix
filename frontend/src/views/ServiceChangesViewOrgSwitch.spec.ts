import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ServiceChangesView from "@/views/ServiceChangesView.vue";

// iter-0223: the timeline is one service of ONE project. An org switch (the workspace first publishes
// `projectId: ""`, then the new org and its project in one patch) or a project switch takes the
// previous project's rows, comparisons, header and error away AT ONCE; nothing sent for it may land.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const routeMock = vi.hoisted(() => ({ route: { query: {} as Record<string, unknown>, params: {} as Record<string, string> } }));
vi.mock("vue-router", () => ({
  useRoute: () => routeMock.route,
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot /></div>" } }));

type Ws = { init: () => Promise<void>; orgId: string; projectId: string; orgName: string; projectName: string };
const wsMock = vi.hoisted(() => ({ ws: null as unknown as Ws }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsMock.ws }));

const SERVICE = "0191c2a4-7f3e-4c1b-9a2d-0000000000c1";
type Res = { data?: unknown; error?: unknown; response?: Response };
const ok = (data: unknown): Res => ({ data, response: new Response(null, { status: 200 }) });
const refused = (status: number, code: string): Res => ({ error: { error: code }, response: new Response(null, { status }) });
const page = (items: unknown[], next_cursor: string | null = null) => ok({ items, next_cursor });

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((res) => (resolve = res));
  return { promise, resolve };
}

const detail = (name: string) => ok({ service: { id: SERVICE, slug: name.toLowerCase(), name } });
function group(external_id: string, ref: string) {
  const ph = { id: `${external_id}-a`, phase: "started", occurred_at: "2026-08-30T15:00:00Z", ref, url: "", actor_label: "token:ci", actor_user_id: null, via_token: true, recorded_at: "2026-08-30T15:00:01Z" };
  return { source: "argo", external_id, kind: "flag", ref, url: "", latest_occurred_at: "2026-08-30T15:00:00Z", phases: [ph], incidents: [] };
}

type Pending = { path: string; project: string; d: ReturnType<typeof deferred<Res>> };
let pending: Pending[] = [];
function serveByHand() {
  pending = [];
  apiMock.GET.mockImplementation((path: string, opts: { params: { path: { projectID: string } } }) => {
    const d = deferred<Res>();
    pending.push({ path, project: opts.params.path.projectID, d });
    return d.promise;
  });
}
const take = (suffix: string, project: string) => {
  const p = pending.find((x) => x.path.endsWith(suffix) && x.project === project);
  if (!p) throw new Error(`no pending ${suffix} for ${project}`);
  pending = pending.filter((x) => x !== p);
  return p.d;
};
const list = (project: string) => take("/changes", project);
const service = (project: string) => take("/services/{serviceID}", project);

function mountView() {
  routeMock.route = reactive({ query: {}, params: { id: SERVICE } });
  wsMock.ws = reactive({ init: () => Promise.resolve(), orgId: "orgA", projectId: "pA", orgName: "A", projectName: "A" });
  return mount(ServiceChangesView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
}
async function settle() {
  await flushPromises();
  await flushPromises();
  await flushPromises();
}

type W = ReturnType<typeof mountView>;
const t = (w: W, id: string) => w.find(`[data-testid="${id}"]`);
const rows = (w: W) => w.findAll('[data-testid="changes-row"]');
const title = (w: W) => t(w, "changes-view-title").text();

async function loadedOnA(w: W) {
  await settle();
  service("pA").resolve(detail("Checkout"));
  list("pA").resolve(page([group("a1", "ref-of-a")], "cursor-a"));
  await settle();
  expect(rows(w)).toHaveLength(1);
  expect(title(w)).toContain("Checkout");
}

beforeEach(() => {
  apiMock.GET.mockReset();
  serveByHand();
});

describe("ServiceChangesView — organization and project switch (iter-0223)", () => {
  it("an org switch clears the previous project's rows, cursor and header at once, and asks nothing without a project", async () => {
    const w = mountView();
    await loadedOnA(w);

    wsMock.ws.projectId = "";
    await settle();
    expect(rows(w), "A's rows are gone while the new org's project is being read").toHaveLength(0);
    expect(t(w, "changes-more").exists(), "A's cursor is gone").toBe(false);
    expect(title(w), "A's service name is gone").not.toContain("Checkout");
    expect(w.text()).not.toContain("Loading…");
    expect(pending, "no project: nothing is asked").toHaveLength(0);

    Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
    await settle();
    service("pB").resolve(refused(404, "not_found"));
    list("pB").resolve(refused(404, "not_found"));
    await settle();
    expect(t(w, "changes-view-error").exists()).toBe(true);
    expect(title(w)).not.toContain("Checkout");
  });

  it("an error line of A goes when the org switch starts", async () => {
    const w = mountView();
    await settle();
    service("pA").resolve(detail("Checkout"));
    list("pA").resolve(refused(429, "rate_limited"));
    await settle();
    expect(t(w, "changes-view-error").exists()).toBe(true);
    wsMock.ws.projectId = "";
    await settle();
    expect(t(w, "changes-view-error").exists(), "A's refusal is not B's").toBe(false);
  });

  it("A's answers that land after the switch to B, in reverse order, change nothing", async () => {
    const w = mountView();
    await settle();
    wsMock.ws.projectId = "";
    await settle();
    Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
    await settle();
    service("pB").resolve(detail("Payments"));
    list("pB").resolve(page([group("b1", "ref-of-b")]));
    await settle();

    service("pA").resolve(detail("Checkout"));
    list("pA").resolve(page([group("a1", "ref-of-a")]));
    await settle();
    expect(title(w)).toContain("Payments");
    expect(rows(w)).toHaveLength(1);
    expect(w.text()).toContain("ref-of-b");
    expect(w.text()).not.toContain("ref-of-a");
  });

  it("an error of A's request that lands after a project switch is not shown, and the loading flag stays B's", async () => {
    const w = mountView();
    await settle();
    wsMock.ws.projectId = "pB";
    await settle();
    expect(w.text()).toContain("Loading…");
    service("pA").resolve(refused(403, "forbidden"));
    list("pA").resolve(refused(403, "forbidden"));
    await settle();
    expect(t(w, "changes-view-error").exists()).toBe(false);
    expect(w.text(), "A's answer does not end B's load").toContain("Loading…");
    service("pB").resolve(detail("Payments"));
    list("pB").resolve(page([]));
    await settle();
    expect(w.text()).not.toContain("Loading…");
    expect(t(w, "changes-view-empty").exists()).toBe(true);
  });
});
