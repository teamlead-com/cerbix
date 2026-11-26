import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import GateDecisionsView from "@/views/GateDecisionsView.vue";

// iter-0223: the decision ledger belongs to ONE project. A switch of organization (the store first
// publishes `projectId: ""`, then the new org and its project in one patch) or of project must take
// the previous project's rows, cursor, error and service picker away AT ONCE, and nothing sent for
// the previous project may land afterwards: not its page, not its error, not its picker options.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const routeMock = vi.hoisted(() => ({ route: { query: {} as Record<string, string>, params: {} as Record<string, string> } }));
vi.mock("vue-router", () => ({
  useRoute: () => routeMock.route,
  useRouter: () => ({ push: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));

type Ws = { init: () => Promise<void>; orgId: string; projectId: string; orgName: string; projectName: string };
const wsMock = vi.hoisted(() => ({ ws: null as unknown as Ws }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsMock.ws }));

type Res = { data?: unknown; error?: unknown; response?: Response };
const ok = (data: unknown): Res => ({ data, response: new Response(null, { status: 200 }) });
const refused = (status: number, code: string): Res => ({ error: { error: code }, response: new Response(null, { status }) });

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const SVC_A = "6d1f0b1e-0000-4000-8000-0000000000a1";
const SVC_B = "6d1f0b1e-0000-4000-8000-0000000000b1";
function row(id: string, service: string, name: string) {
  return {
    schema_version: 1,
    decision_id: id,
    evaluated_at: "2026-08-29T14:03:02Z",
    service_id: service,
    service_slug: name.toLowerCase(),
    service_name: name,
    state: "ALLOW",
    action: "ALLOW",
    reasons: [],
    policy_revision: 3,
  };
}
const page = (items: unknown[], next_cursor: string | null = null) => ok({ items, next_cursor });
const servicesOf = (id: string, slug: string) => ok([{ service: { id, slug, name: slug } }]);

// Every request is answered by hand, keyed by its project, in the order a test chooses.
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
const ledger = (project: string) => take("/gate/decisions", project);
const services = (project: string) => take("/services", project);

function mountView() {
  routeMock.route = reactive({ query: {}, params: {} });
  wsMock.ws = reactive({ init: () => Promise.resolve(), orgId: "orgA", projectId: "pA", orgName: "A", projectName: "A" });
  return mount(GateDecisionsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
}
async function settle() {
  await flushPromises();
  await flushPromises();
}
// What `selectOrg` does: the project goes first, the new org and its project arrive in one patch.
async function switchOrg(org: string, project: string) {
  wsMock.ws.projectId = "";
  await settle();
  Object.assign(wsMock.ws, { orgId: org, projectId: project });
  await settle();
}

type W = ReturnType<typeof mountView>;
const t = (w: W, id: string) => w.find(`[data-testid="${id}"]`);
const rowsOf = (w: W) => w.findAll('[data-testid="gate-decision-row"]');
const pickerOptions = (w: W) => t(w, "gate-decisions-service").findAll("option").map((o) => o.text());

async function loadedOnA(w: W) {
  await settle();
  ledger("pA").resolve(page([row("dA", SVC_A, "Checkout")], "cursor-a"));
  services("pA").resolve(servicesOf(SVC_A, "checkout"));
  await settle();
  expect(rowsOf(w)).toHaveLength(1);
  expect(pickerOptions(w)).toContain("checkout");
  expect(t(w, "gate-decisions-more").exists()).toBe(true);
}

beforeEach(() => {
  apiMock.GET.mockReset();
  serveByHand();
});

describe("GateDecisionsView — organization and project switch (iter-0223)", () => {
  it("an org switch clears the previous project's rows, cursor, error and picker at once, while no project is selected", async () => {
    const w = mountView();
    await loadedOnA(w);

    wsMock.ws.projectId = "";
    await settle();
    expect(rowsOf(w), "A's rows are gone while the new org's project is still being read").toHaveLength(0);
    expect(t(w, "gate-decisions-more").exists(), "A's cursor is gone").toBe(false);
    expect(pickerOptions(w), "A's services are gone from the picker").toEqual(["All services"]);
    expect(w.text()).not.toContain("Loading…");
    expect(pending, "no project: nothing is asked").toHaveLength(0);

    Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
    await settle();
    expect(rowsOf(w)).toHaveLength(0);
    ledger("pB").resolve(page([row("dB", SVC_B, "Payments")]));
    services("pB").resolve(servicesOf(SVC_B, "payments"));
    await settle();
    expect(rowsOf(w)).toHaveLength(1);
    expect(w.text()).toContain("payments");
    expect(pickerOptions(w)).toEqual(["All services", "payments"]);
  });

  it("a project switch drops the previous project's picker options before the new answer", async () => {
    const w = mountView();
    await loadedOnA(w);
    wsMock.ws.projectId = "pB";
    await settle();
    expect(pickerOptions(w), "B's picker never offers A's services").toEqual(["All services"]);
    expect(rowsOf(w)).toHaveLength(0);
  });

  it("A's answers that land after the switch to B, in reverse order, change nothing", async () => {
    const w = mountView();
    await settle();
    await switchOrg("orgB", "pB");
    ledger("pB").resolve(page([row("dB", SVC_B, "Payments")]));
    services("pB").resolve(servicesOf(SVC_B, "payments"));
    await settle();

    ledger("pA").resolve(page([row("dA", SVC_A, "Checkout")]));
    services("pA").resolve(servicesOf(SVC_A, "checkout"));
    await settle();
    expect(rowsOf(w)).toHaveLength(1);
    expect(w.text()).toContain("payments");
    expect(w.text()).not.toContain("checkout");
    expect(pickerOptions(w)).toEqual(["All services", "payments"]);
  });

  it("an error of A's request that lands after the switch is not shown, and B's loading flag is B's", async () => {
    const w = mountView();
    await settle();
    wsMock.ws.projectId = "pB";
    await settle();
    expect(w.text(), "B's first page is loading").toContain("Loading…");
    ledger("pA").resolve(refused(403, "forbidden"));
    await settle();
    expect(t(w, "gate-decisions-error").exists()).toBe(false);
    expect(w.text(), "A's answer does not end B's load").toContain("Loading…");
    ledger("pB").resolve(page([]));
    await settle();
    expect(w.text()).not.toContain("Loading…");
    expect(t(w, "gate-decisions-empty").exists()).toBe(true);
  });

  it("a 'Show 50 more' of A that lands after the switch adds nothing to B", async () => {
    const w = mountView();
    await loadedOnA(w);
    await t(w, "gate-decisions-more").trigger("click");
    await settle();
    expect(t(w, "gate-decisions-more").text()).toContain("Loading…");
    wsMock.ws.projectId = "pB";
    await settle();
    ledger("pB").resolve(page([row("dB", SVC_B, "Payments")]));
    await settle();
    ledger("pA").resolve(page([row("dA2", SVC_A, "Checkout")], "cursor-a2"));
    await settle();
    expect(rowsOf(w)).toHaveLength(1);
    expect(w.text()).not.toContain("checkout");
    expect(t(w, "gate-decisions-more").exists(), "no cursor of A's").toBe(false);
  });

  it("an error line of A goes when the org switch starts", async () => {
    const w = mountView();
    await settle();
    ledger("pA").resolve(refused(403, "forbidden"));
    services("pA").resolve(servicesOf(SVC_A, "checkout"));
    await settle();
    expect(t(w, "gate-decisions-error").exists()).toBe(true);
    wsMock.ws.projectId = "";
    await settle();
    expect(t(w, "gate-decisions-error").exists(), "A's refusal is not B's").toBe(false);
  });
});
