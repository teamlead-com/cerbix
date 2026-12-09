import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ServiceDeclarationView from "@/views/ServiceDeclarationView.vue";
import ServiceDetailView from "@/views/ServiceDetailView.vue";

// iter-0232 (D-0297) item 12, the sweep of every view for a refusal shown as a lack of rights: the
// service page and the service's declaration editor answered EVERY refused read of the service — a
// 500, an empty 502, a 200 without a body — with "This service does not exist, or you cannot see it."
// That sentence is the answer to a 404 (the server's answer for a service of another tenant too) and
// a 403; any other refusal could not read the service, as MonitorDetailView already says.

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

const GONE = "This service does not exist, or you cannot see it.";
const FAILED = "Could not load the service.";

type Answer = { data?: unknown; error?: unknown; response?: { ok: boolean; status: number } };
const CASES: { name: string; answer: Answer; want: string }[] = [
  { name: "a 404", answer: { error: { error: "not found" }, response: { ok: false, status: 404 } }, want: GONE },
  { name: "a 403", answer: { error: { error: "forbidden" }, response: { ok: false, status: 403 } }, want: GONE },
  { name: "a 500", answer: { error: { error: "internal error" }, response: { ok: false, status: 500 } }, want: FAILED },
  { name: "an empty 502", answer: { error: undefined, response: { ok: false, status: 502 } }, want: FAILED },
  { name: "a 200 without a body", answer: { data: undefined, response: { ok: true, status: 200 } }, want: FAILED },
];

function serve(service: Answer) {
  apiMock.GET.mockImplementation((path: string) =>
    Promise.resolve(path.endsWith("/services/{serviceID}") ? service : { data: [], response: { ok: true, status: 200 } }),
  );
}

beforeEach(() => {
  apiMock.GET.mockReset();
});

const VIEWS = [
  { name: "ServiceDetailView", view: ServiceDetailView },
  { name: "ServiceDeclarationView", view: ServiceDeclarationView },
];

for (const v of VIEWS) {
  describe(`${v.name}: only a 404 or a 403 says the service cannot be seen (iter-0232 item 12)`, () => {
    for (const c of CASES) {
      it(`${c.name} → "${c.want}"`, async () => {
        serve(c.answer);
        const w = mount(v.view, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
        await flushPromises();
        await flushPromises();
        expect(w.text()).toContain(c.want);
        if (c.want === FAILED) expect(w.text()).not.toContain(GONE);
        w.unmount();
      });
    }
  });
}
