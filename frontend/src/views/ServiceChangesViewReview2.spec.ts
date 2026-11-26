import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ServiceChangesView from "@/views/ServiceChangesView.vue";

// iter-0223 review round 2, finding 4 (ServiceChangesView part): without a selected project the
// timeline asks nothing — Apply is disabled, Enter in the source filter does nothing, and apply(),
// loadFirst(), loadMore() and the header's service read return before any request (a request would
// go to `/projects//services/{id}/…`). Apply is also disabled while a first page is loading. With a
// project, Apply works as before.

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

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((res) => (resolve = res));
  return { promise, resolve };
}

type Pending = { path: string; project: string; query: Record<string, unknown>; d: ReturnType<typeof deferred<Res>> };
let pending: Pending[] = [];
function serveByHand() {
  pending = [];
  apiMock.GET.mockImplementation((path: string, opts: { params: { path: { projectID: string }; query?: Record<string, unknown> } }) => {
    const d = deferred<Res>();
    pending.push({ path, project: opts.params.path.projectID, query: opts.params.query ?? {}, d });
    return d.promise;
  });
}
const take = (suffix: string, project: string) => {
  const p = pending.find((x) => x.path.endsWith(suffix) && x.project === project);
  if (!p) throw new Error(`no pending ${suffix} for ${project}`);
  pending = pending.filter((x) => x !== p);
  return p;
};

function mountView(projectId: string) {
  routeMock.route = reactive({ query: {}, params: { id: SERVICE } });
  wsMock.ws = reactive({ init: () => Promise.resolve(), orgId: "orgA", projectId, orgName: "A", projectName: projectId ? "A" : "" });
  return mount(ServiceChangesView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
}
async function settle() {
  await flushPromises();
  await flushPromises();
  await flushPromises();
}
type W = ReturnType<typeof mountView>;
type Vm = { apply: () => void; loadFirst: () => Promise<void>; loadMore: () => Promise<void>; loadService: () => Promise<void>; nextCursor: string | null };
const vm = (w: W) => w.vm as unknown as Vm;
const applyButton = (w: W) => w.get('[data-testid="changes-apply"]');

beforeEach(() => {
  apiMock.GET.mockReset();
  serveByHand();
});

describe("ServiceChangesView · review 2 finding 4: no project, no request", () => {
  it("with no project, Apply is disabled, and neither its click nor Enter in the source filter asks anything", async () => {
    const w = mountView("");
    await settle();
    expect(pending).toHaveLength(0);
    expect(applyButton(w).attributes("disabled")).toBeDefined();
    await applyButton(w).trigger("click");
    await w.get('[data-testid="changes-source-filter"]').trigger("keydown", { key: "Enter" });
    await settle();
    expect(apiMock.GET).not.toHaveBeenCalled();
  });

  it("with no project, apply() and loadFirst() send no request", async () => {
    const w = mountView("");
    await settle();
    vm(w).apply();
    await settle();
    void vm(w).loadFirst();
    await settle();
    expect(apiMock.GET).not.toHaveBeenCalled();
    expect(w.text()).not.toContain("Loading…");
  });

  it("with no project, loadMore() and the header's service read send no request either", async () => {
    const w = mountView("");
    await settle();
    // Not reachable from the screen (a project change clears the cursor); the functions refuse anyway.
    vm(w).nextCursor = "cursor-x";
    void vm(w).loadMore();
    void vm(w).loadService();
    await settle();
    expect(apiMock.GET).not.toHaveBeenCalled();
  });

  it("Apply is disabled while the first page is in flight", async () => {
    const w = mountView("pA");
    await settle();
    expect(pending.some((p) => p.path.endsWith("/changes"))).toBe(true);
    expect(applyButton(w).attributes("disabled")).toBeDefined();
    take("/changes", "pA").d.resolve(ok({ items: [], next_cursor: null }));
    await settle();
    expect(applyButton(w).attributes("disabled")).toBeUndefined();
  });

  it("with a project, Apply and Enter send the applied filters as before", async () => {
    const w = mountView("pA");
    await settle();
    take("/changes", "pA").d.resolve(ok({ items: [], next_cursor: null }));
    take("/services/{serviceID}", "pA").d.resolve(ok({ service: { id: SERVICE, slug: "checkout", name: "Checkout" } }));
    await settle();

    await w.get('[data-testid="changes-source-filter"]').setValue("argo");
    await applyButton(w).trigger("click");
    await settle();
    const first = take("/changes", "pA");
    expect(first.query.source).toBe("argo");
    first.d.resolve(ok({ items: [], next_cursor: null }));
    await settle();

    await w.get('[data-testid="changes-source-filter"]').setValue("flux");
    await w.get('[data-testid="changes-source-filter"]').trigger("keydown", { key: "Enter" });
    await settle();
    expect(take("/changes", "pA").query.source).toBe("flux");
  });
});
