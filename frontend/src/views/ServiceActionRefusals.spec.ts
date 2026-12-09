import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ServiceDeclarationView from "@/views/ServiceDeclarationView.vue";
import ServiceDetailView from "@/views/ServiceDetailView.vue";

// iter-0232 round 3.
//
// Item 8: deleting a service (ServiceDetailView `remove`) and saving its declaration
// (ServiceDeclarationView `save`) judged the answer by `res.error` alone. openapi-fetch leaves `error`
// undefined for a refusal with `Content-Length: 0` and "" for an empty text, so an empty 502 or 503
// went on to the services list as if the service were gone, or to the service page as if the
// declaration were saved. The save needs its answer too: a 200 without a body is not a saved revision.
//
// Item 21: the service page's open-incident read (`loadOpenIncident`) took any refused read for "no
// open incident". It now says it could not be read.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const push = vi.hoisted(() => vi.fn());
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { id: "svc1" }, query: {} }),
  useRouter: () => ({ push, replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true, canProjectAdmin: () => true, isOrgAdmin: () => true, user: { id: "u1" } }),
}));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => reactive({ init: () => Promise.resolve(), orgId: "orgA", projectId: "pA", orgName: "A", projectName: "A", transitionPending: false }),
}));

const CHILD = { template: "<div />" };
const STUBS = {
  RouterLink: { template: "<a><slot /></a>" },
  ServiceReliability: CHILD,
  ServiceAlerting: CHILD,
  ServiceGate: CHILD,
  ServiceDependencies: CHILD,
  ServiceChanges: CHILD,
};

const SERVICE = {
  data: {
    service: { id: "svc1", slug: "checkout", name: "Checkout", created_at: "", updated_at: "" },
    declaration: { revision: 1, monitors: ["m1"], sli: ["m1"], policies: {} },
    epoch: null,
    materialization: { repairing: [] },
    reliability: null,
    supersedes: [],
    sla_targets: [],
  },
  response: { ok: true, status: 200 },
};
const MONITOR = { id: "m1", slug: "checkout-api", name: "checkout-api", type: "http", region: "core", status: "up" };
const INCIDENTS = "/api/v1/projects/{projectID}/incidents";

type Answer = () => Promise<unknown>;
const ACTION_FAILURES: [string, Answer, string?][] = [
  ["a 409 with the server's sentence", () => Promise.resolve({ error: { error: "service is busy" }, response: { ok: false, status: 409 } }), "service is busy"],
  ["an empty 502", () => Promise.resolve({ error: undefined, response: { ok: false, status: 502 } })],
  ["an empty-text 503", () => Promise.resolve({ error: "", response: { ok: false, status: 503 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];
const READ_FAILURES: [string, Answer][] = [
  ["a 500 with a body", () => Promise.resolve({ error: { error: "internal error" }, response: { ok: false, status: 500 } })],
  ["an empty 502", () => Promise.resolve({ error: undefined, response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];

function serve(incidents: Answer = () => Promise.resolve({ data: [], response: { ok: true, status: 200 } })) {
  apiMock.GET.mockImplementation((path: string) => {
    if (path.endsWith("/services/{serviceID}")) return Promise.resolve(SERVICE);
    if (path === "/api/v1/projects/{projectID}/monitors") return Promise.resolve({ data: [MONITOR], response: { ok: true, status: 200 } });
    if (path === INCIDENTS) return incidents();
    return Promise.resolve({ data: [], response: { ok: true, status: 200 } });
  });
}

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  apiMock.GET.mockReset();
  apiMock.PUT.mockReset();
  apiMock.DELETE.mockReset();
  push.mockReset();
  vi.stubGlobal("confirm", () => true);
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  vi.unstubAllGlobals();
});

async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}

describe("ServiceDetailView: deleting the service refused without a body is a failure (iter-0232 round 3, item 8)", () => {
  for (const [name, answer, said] of ACTION_FAILURES) {
    it(name, async () => {
      serve();
      apiMock.DELETE.mockImplementation(answer);
      const w = mount(ServiceDetailView, { global: { stubs: STUBS } });
      await settle();
      await w.findAll("button").find((b) => b.text() === "Delete")!.trigger("click");
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(push, "not to the services list").not.toHaveBeenCalled();
      expect(w.text()).toContain(said ?? "Could not delete the service.");
      expect(w.text(), "never the browser's words").not.toContain("Failed to fetch");
      w.unmount();
    });
  }

  it("a 204 goes to the services list", async () => {
    serve();
    apiMock.DELETE.mockResolvedValue({ data: undefined, error: undefined, response: { ok: true, status: 204 } });
    const w = mount(ServiceDetailView, { global: { stubs: STUBS } });
    await settle();
    await w.findAll("button").find((b) => b.text() === "Delete")!.trigger("click");
    await settle();
    expect(push).toHaveBeenCalledWith({ name: "services" });
    w.unmount();
  });
});

describe("ServiceDeclarationView: a save refused without a body, or answered without one, is a failure (iter-0232 round 3, item 8)", () => {
  const cases: [string, Answer, string?][] = [
    ...ACTION_FAILURES,
    ["a 200 without a body", () => Promise.resolve({ data: undefined, error: undefined, response: { ok: true, status: 200 } })],
  ];
  for (const [name, answer, said] of cases) {
    it(name, async () => {
      serve();
      apiMock.PUT.mockImplementation(answer);
      const w = mount(ServiceDeclarationView, { global: { stubs: STUBS } });
      await settle();
      await w.get('[data-testid="service-declaration-save"]').trigger("click");
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(push, "not to the service page").not.toHaveBeenCalled();
      expect(w.get('[data-testid="service-save-error"]').text()).toBe(said ?? "Could not save the declaration.");
      expect(w.get('[data-testid="service-declaration-save"]').attributes("disabled"), "Save is free again").toBeUndefined();
      w.unmount();
    });
  }

  it("a 200 with the saved revision goes to the service page", async () => {
    serve();
    apiMock.PUT.mockResolvedValue({ data: { declaration: { revision: 2 }, epoch: null }, error: undefined, response: { ok: true, status: 200 } });
    const w = mount(ServiceDeclarationView, { global: { stubs: STUBS } });
    await settle();
    await w.get('[data-testid="service-declaration-save"]').trigger("click");
    await settle();
    expect(push).toHaveBeenCalledWith({ name: "service", params: { id: "svc1" } });
    w.unmount();
  });
});

describe("ServiceDetailView: a refused read of the open incidents is said, not taken for none (iter-0232 round 3, item 21)", () => {
  const UNREAD = "Could not load this service's open incidents.";
  for (const [name, answer] of READ_FAILURES) {
    it(name, async () => {
      serve(answer);
      const w = mount(ServiceDetailView, { global: { stubs: STUBS } });
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w.text(), "the page itself is shown").toContain("Checkout");
      expect(w.get('[data-testid="service-open-incident-unread"]').text()).toBe(UNREAD);
      expect(w.find('[data-testid="service-open-incident"]').exists()).toBe(false);
      expect(w.text(), "never the browser's words").not.toContain("Failed to fetch");
      w.unmount();
    });
  }

  it("a read that answers shows the open incident, and says nothing of a failure", async () => {
    serve(() => Promise.resolve({ data: [{ id: "i1", title: "Checkout down", status: "investigating", service_id: "svc1" }], response: { ok: true, status: 200 } }));
    const w = mount(ServiceDetailView, { global: { stubs: STUBS } });
    await settle();
    expect(w.get('[data-testid="service-open-incident"]').text()).toContain("Checkout down");
    expect(w.text()).not.toContain(UNREAD);
    w.unmount();
  });

  it("a read that answers an empty list shows no incident and no failure", async () => {
    serve(() => Promise.resolve({ data: null, response: { ok: true, status: 200 } }));
    const w = mount(ServiceDetailView, { global: { stubs: STUBS } });
    await settle();
    expect(w.find('[data-testid="service-open-incident"]').exists()).toBe(false);
    expect(w.text()).not.toContain(UNREAD);
    w.unmount();
  });
});
