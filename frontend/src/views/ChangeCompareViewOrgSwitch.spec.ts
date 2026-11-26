import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ChangeCompareView from "@/views/ChangeCompareView.vue";

// iter-0223: the comparison names a service of ONE project. On an org switch (the workspace first
// publishes `projectId: ""`, then the new org and its project in one patch) or a project switch the
// previous project's service — its name in the heading and the crumbs — goes at once, with the
// comparison; nothing sent for the previous project may land. A horizon change within one project
// keeps the heading (no flicker), as before.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const routeMock = vi.hoisted(() => ({ route: { query: {} as Record<string, string>, params: {} as Record<string, string> } }));
vi.mock("vue-router", () => ({
  useRoute: () => routeMock.route,
  useRouter: () => ({
    push: vi.fn(),
    replace: (to: { query?: Record<string, string> }) => {
      routeMock.route.query = { ...(to.query ?? {}) };
      return Promise.resolve();
    },
  }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot /></div>" } }));

type Ws = { init: () => Promise<void>; orgId: string; projectId: string; orgName: string; projectName: string };
const wsMock = vi.hoisted(() => ({ ws: null as unknown as Ws }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsMock.ws }));

const SERVICE = "0191c2a4-7f3e-4c1b-9a2d-0000000000d1";
type Res = { data?: unknown; error?: unknown; response?: Response };
const ok = (data: unknown): Res => ({ data, response: new Response(null, { status: 200 }) });
const refused = (status: number, code: string): Res => ({ error: { error: code }, response: new Response(null, { status }) });

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((res) => (resolve = res));
  return { promise, resolve };
}

const detail = (name: string) => ok({ service: { id: SERVICE, slug: name.toLowerCase(), name } });
const figure = (availability: number) => ({
  from: "2026-08-30T13:05:00Z",
  to: "2026-08-30T14:05:00Z",
  availability,
  good_seconds: 3597,
  bad_seconds: 3,
  unknown_seconds: 0,
  excluded_seconds: 0,
  buckets: 60,
});
const compare = (ref: string) =>
  ok({
    source: "github-actions",
    external_id: "1234",
    kind: "deploy",
    ref,
    change_id: "0191c2a4-7f3e-4c1b-9a2d-0000000000e1",
    terminal_phase: "succeeded",
    t: "2026-08-30T14:05:00Z",
    horizon: "1h",
    sealed_through: "2026-08-30T16:00:00Z",
    as_of: "2026-08-30T16:01:00Z",
    before: figure(99.94),
    after: figure(98.28),
    delta: -1.66,
  });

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
const svc = (project: string) => take("/services/{serviceID}", project);
const cmp = (project: string) => take("/changes/compare", project);

function mountView() {
  routeMock.route = reactive({ query: { source: "github-actions", external_id: "1234" }, params: { id: SERVICE } });
  wsMock.ws = reactive({ init: () => Promise.resolve(), orgId: "orgA", projectId: "pA", orgName: "A", projectName: "A" });
  return mount(ChangeCompareView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
}
async function settle() {
  await flushPromises();
  await flushPromises();
  await flushPromises();
}
type W = ReturnType<typeof mountView>;
const t = (w: W, id: string) => w.find(`[data-testid="${id}"]`);
const heading = (w: W) => w.find("h1").text();

async function loadedOnA(w: W) {
  await settle();
  svc("pA").resolve(detail("Checkout"));
  cmp("pA").resolve(compare("ref-of-a"));
  await settle();
  expect(heading(w)).toContain("Checkout");
  expect(t(w, "compare-sides").exists()).toBe(true);
}

beforeEach(() => {
  apiMock.GET.mockReset();
  serveByHand();
});

describe("ChangeCompareView — organization and project switch (iter-0223)", () => {
  it("an org switch drops the previous project's service and comparison at once, and asks nothing without a project", async () => {
    const w = mountView();
    await loadedOnA(w);
    wsMock.ws.projectId = "";
    await settle();
    expect(heading(w), "A's service name is gone").not.toContain("Checkout");
    expect(t(w, "compare-sides").exists()).toBe(false);
    expect(t(w, "compare-loading").exists(), "no endless spinner").toBe(false);
    expect(pending, "no project: nothing is asked").toHaveLength(0);

    Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
    await settle();
    svc("pB").resolve(refused(404, "not_found"));
    await settle();
    expect(t(w, "compare-error").exists()).toBe(true);
    expect(heading(w), "B's 404 is not headed by A's service").not.toContain("Checkout");
  });

  it("a project switch drops the previous project's service before B answers", async () => {
    const w = mountView();
    await loadedOnA(w);
    wsMock.ws.projectId = "pB";
    await settle();
    expect(heading(w)).not.toContain("Checkout");
    expect(t(w, "compare-loading").exists()).toBe(true);
  });

  it("A's answers that land after the switch to B, in reverse order, change nothing; A's error is not shown", async () => {
    const w = mountView();
    await settle();
    wsMock.ws.projectId = "pB";
    await settle();
    svc("pB").resolve(detail("Payments"));
    cmp("pB").resolve(compare("ref-of-b"));
    await settle();
    svc("pA").resolve(detail("Checkout"));
    cmp("pA").resolve(refused(403, "forbidden"));
    await settle();
    expect(heading(w)).toContain("Payments");
    expect(heading(w)).toContain("ref-of-b");
    expect(t(w, "compare-error").exists()).toBe(false);
  });

  it("a horizon change within one project keeps the heading while the new comparison loads", async () => {
    const w = mountView();
    await loadedOnA(w);
    await t(w, "compare-horizon-24h").trigger("click");
    await settle();
    expect(heading(w)).toContain("Checkout");
  });
});
