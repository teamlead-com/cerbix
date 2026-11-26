import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ServiceDependencies from "@/components/ServiceDependencies.vue";

// iter-0223 review round 1, finding 7 (ServiceDependencies part): the unmount moves the load
// generation on, as a change of project or service already does (the watcher reloads, and every load
// takes a new generation), so a read or a save still in flight when the panel goes changes nothing.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), PUT: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
interface Pending {
  method: string;
  path: string;
  params: Record<string, string>;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
const DEPS = "/api/v1/projects/{projectID}/services/{serviceID}/dependencies";
const SERVICES = "/api/v1/projects/{projectID}/services";
function deferred(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) =>
    new Promise((resolve) => pending.push({ method, path, params: opts?.params?.path ?? {}, resolve }));
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && (p.params.serviceID ?? p.params.projectID) === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const graph = (gen: number, ids: string[]) => ({
  graph_generation: gen,
  depends_on: ids.map((id) => ({ id, slug: id, name: id, health: { sli: "healthy", diagnostics: "ok" } })),
  depended_on_by: [],
});
const vm = (w: VueWrapper) => w.vm as unknown as Obj;

beforeEach(() => {
  apiMock.GET.mockReset();
  apiMock.PUT.mockReset();
  pending = [];
  apiMock.GET.mockImplementation(deferred("GET"));
  apiMock.PUT.mockImplementation(deferred("PUT"));
});

function mountPanel(): VueWrapper {
  return mount(ServiceDependencies, {
    props: { projectId: "p1", serviceId: "s1", canWrite: true, managedBy: "" },
    global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } },
  });
}

describe("ServiceDependencies · review 1 finding 7: answers after unmount", () => {
  it("a read answered after unmount does not land", async () => {
    const v = mountPanel();
    await flushPromises();
    const read = take("GET", DEPS, "s1");
    v.unmount();
    read.resolve({ data: graph(1, ["upstream-a"]) });
    await flushPromises();
    expect(vm(v).graph).toBeNull();
  });

  it("a save answered after unmount does not land", async () => {
    const v = mountPanel();
    await flushPromises();
    take("GET", DEPS, "s1").resolve({ data: graph(1, []) });
    await flushPromises();
    await v.get('[data-testid="svc-dep-edit"]').trigger("click");
    await flushPromises();
    take("GET", SERVICES, "p1").resolve({ data: [{ service: { id: "upstream-a", slug: "upstream-a", name: "upstream-a" } }] });
    await flushPromises();
    vm(v).toggle("upstream-a");
    await flushPromises();
    await v.get('[data-testid="svc-dep-save"]').trigger("click");
    await flushPromises();
    const put = take("PUT", DEPS, "s1");
    v.unmount();
    put.resolve({ data: graph(2, ["upstream-a"]) });
    await flushPromises();
    expect(vm(v).graph.graph_generation, "the graph read before the save").toBe(1);
  });

  it("without an unmount a save still lands", async () => {
    const v = mountPanel();
    await flushPromises();
    take("GET", DEPS, "s1").resolve({ data: graph(1, []) });
    await flushPromises();
    await v.get('[data-testid="svc-dep-edit"]').trigger("click");
    await flushPromises();
    take("GET", SERVICES, "p1").resolve({ data: [{ service: { id: "upstream-a", slug: "upstream-a", name: "upstream-a" } }] });
    await flushPromises();
    vm(v).toggle("upstream-a");
    await flushPromises();
    await v.get('[data-testid="svc-dep-save"]').trigger("click");
    await flushPromises();
    take("PUT", DEPS, "s1").resolve({ data: graph(2, ["upstream-a"]) });
    await flushPromises();
    expect(vm(v).graph.graph_generation).toBe(2);
    expect(vm(v).editing).toBe(false);
    v.unmount();
  });
});
