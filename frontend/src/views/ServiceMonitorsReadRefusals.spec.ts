import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ServiceDeclarationView from "@/views/ServiceDeclarationView.vue";
import ServiceDetailView from "@/views/ServiceDetailView.vue";

// iter-0232 round 2 (defect 2 of round 1's outside list): the service page and the declaration editor
// read the project's monitors beside the service and took `mons.data ?? []`, so a refused read of the
// monitors — a 500, an empty 502, a 200 without a body, a rejected request — became an empty list: the
// page said every member "no longer exists", the editor "This project has no monitors yet." A refused
// monitors read is a read error, shown in the page's existing error box.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), PUT: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { id: "svc1" }, query: {} }),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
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

const FAILED = "Could not load the project's monitors.";

const SERVICE = {
  data: {
    service: { id: "svc1", slug: "checkout", name: "Checkout", created_at: "", updated_at: "" },
    declaration: { revision: 1, monitors: ["m1"], sli: ["m1"], policies: {} },
    // The whole ServiceDetail shape: the page reads `materialization` and `supersedes` unguarded.
    epoch: null,
    materialization: { repairing: [] },
    reliability: null,
    supersedes: [],
    sla_targets: [],
  },
  response: { ok: true, status: 200 },
};
const MONITOR = { id: "m1", slug: "checkout-api", name: "checkout-api", type: "http", region: "core", status: "up" };

type Answer = () => Promise<unknown>;
const CASES: [string, Answer][] = [
  ["a 500 with a body", () => Promise.resolve({ error: { error: "internal error" }, response: { ok: false, status: 500 } })],
  ["an empty 502", () => Promise.resolve({ error: undefined, response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];

function serve(monitors: Answer) {
  apiMock.GET.mockImplementation((path: string) => {
    if (path.endsWith("/services/{serviceID}")) return Promise.resolve(SERVICE);
    if (path === "/api/v1/projects/{projectID}/monitors") return monitors();
    return Promise.resolve({ data: [], response: { ok: true, status: 200 } });
  });
}

beforeEach(() => {
  apiMock.GET.mockReset();
});

const VIEWS = [
  { name: "ServiceDetailView", view: ServiceDetailView, emptyWords: "no longer exists" },
  { name: "ServiceDeclarationView", view: ServiceDeclarationView, emptyWords: "This project has no monitors yet." },
];

for (const v of VIEWS) {
  describe(`${v.name}: a refused monitors read is a read error, not an empty list`, () => {
    for (const [name, answer] of CASES) {
      it(name, async () => {
        serve(answer);
        const w = mount(v.view, { global: { stubs: STUBS } });
        await flushPromises();
        await flushPromises();
        expect(w.text()).toContain(FAILED);
        expect(w.text(), "not an empty list").not.toContain(v.emptyWords);
        w.unmount();
      });
    }

    it("a monitors read that answers is shown as before", async () => {
      serve(() => Promise.resolve({ data: [MONITOR], response: { ok: true, status: 200 } }));
      const w = mount(v.view, { global: { stubs: STUBS } });
      await flushPromises();
      await flushPromises();
      expect(w.text()).not.toContain(FAILED);
      expect(w.text()).toContain("checkout-api");
      expect(w.text()).not.toContain(v.emptyWords);
      w.unmount();
    });
  });
}
