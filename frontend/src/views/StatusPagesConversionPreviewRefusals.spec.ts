import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// iter-0232 round 2 (defect 7 of round 1's outside list): the conversion PREVIEW showed a 409's body
// verbatim — "page_configuration_stale: page generation 11, expected 9" — while the confirmation maps
// that prefix to a sentence. The preview says the same sentence the confirmation says.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: {
    name: "AppShell",
    props: { crumbs: { type: Array, default: () => [] } },
    template: `
      <div>
        <nav data-testid="breadcrumbs">
          <template v-for="crumb in crumbs" :key="crumb.label">
            <a v-if="crumb.to" :data-route="crumb.to.name">{{ crumb.label }}</a>
            <span v-else>{{ crumb.label }}</span>
          </template>
        </nav>
        <slot name="actions" /><slot />
      </div>
    `,
  },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ isOrgAdmin: () => true }) }));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => ({
    init: () => Promise.resolve(),
    orgId: "o1",
    projectId: "p1",
    orgName: "Acme",
    projectName: "Payments",
  }),
}));

const RouterLink = { props: ["to"], template: "<a><slot /></a>" };

const page = { id: "sp1", org_id: "o1", slug: "acme-status", title: "Acme", visibility: "public" };
const serviceComponent = {
  id: "c1",
  status_page_id: "sp1",
  org_id: "o1",
  name: "Checkout",
  source: "service",
  source_project: "p1",
  service_id: "sv1",
  // The monitor binding it was converted AWAY from — dormant, and still stored.
  monitor_id: "mon1",
  revision: 4,
};

function mockLoads(component = serviceComponent) {
  apiMock.GET.mockImplementation((path: string) => {
    if (path.includes("status-pages") && path.includes("components")) return Promise.resolve({ data: [component] });
    if (path.includes("organizations")) return Promise.resolve({ data: [page] });
    if (path.includes("monitors")) return Promise.resolve({ data: [{ id: "mon1", name: "checkout-http" }] });
    // The REAL shape of this endpoint: ServiceSummary WRAPS the service with its rollup counts. The
    // fixture used to answer the flat shape, which is exactly why no test caught the blank dropdown —
    // the fake had the same wrong assumption as the code it was checking.
    if (path.includes("services")) {
      return Promise.resolve({
        data: [{
          service: { id: "sv1", slug: "checkout", name: "Checkout service" },
          revision: 1, context_members: [], sli_members: [], epoch_seq: 1, repairing_count: 0,
        }],
      });
    }
    if (path.includes("subscribers")) return Promise.resolve({ data: [] });
    return Promise.resolve({ data: [] });
  });
}

async function mountAndSelect() {
  const wrapper = mount(StatusPagesView, { global: { stubs: { RouterLink } } });
  await flushPromises();
  // Selecting the page loads its components.
  const pageButton = wrapper.findAll("button").find((b) => b.text().includes("Acme"));
  if (pageButton) {
    await pageButton.trigger("click");
    await flushPromises();
  }
  return wrapper;
}

beforeEach(() => {
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.PATCH.mockReset();
  apiMock.DELETE.mockReset();
});

const STALE_SENTENCE = "This page changed while you were looking at the preview. Preview again to see the current state.";

describe("StatusPagesView conversion preview refusals", () => {
  async function preview(answer: unknown) {
    mockLoads();
    apiMock.POST.mockImplementation(() => Promise.resolve(answer));
    const wrapper = await mountAndSelect();
    await wrapper.find('[data-testid="convert-component"]').trigger("click");
    await wrapper.find('[data-testid="conversion-source"]').setValue("monitor");
    await wrapper.find('[data-testid="conversion-preview"]').trigger("click");
    await flushPromises();
    return wrapper;
  }

  it("a 409 page_configuration_stale says the confirmation's sentence, not the server's code", async () => {
    const wrapper = await preview({
      error: { error: "page_configuration_stale: page generation 11, expected 9" },
      response: { ok: false, status: 409 },
    });
    const err = wrapper.get('[data-testid="conversion-error"]');
    expect(err.text()).toBe(STALE_SENTENCE);
    expect(err.text()).not.toContain("page_configuration_stale");
    expect(wrapper.find('[data-testid="conversion-confirm"]').exists()).toBe(false);
  });

  it("another 409 keeps the server's sentence", async () => {
    const wrapper = await preview({
      error: { error: "the page has reached its component ceiling" },
      response: { ok: false, status: 409 },
    });
    expect(wrapper.get('[data-testid="conversion-error"]').text()).toBe("the page has reached its component ceiling");
  });

  it("a refusal without a body says the preview could not be made", async () => {
    const wrapper = await preview({ error: undefined, response: { ok: false, status: 502 } });
    expect(wrapper.get('[data-testid="conversion-error"]').text()).toBe("Could not preview the change.");
  });
});

// iter-0232 round 3, item 14: a REJECTED preview or confirmation (fetch threw) was an unhandled
// rejection — `runPreview` and `confirmConvert` had a `finally` and no `catch` — and the dialog said
// nothing. Each now says its fallback sentence, never the browser's words.
describe("StatusPagesView conversion: a rejected request is said (iter-0232 round 3, item 14)", () => {
  const unhandled: unknown[] = [];
  const onUnhandled = (e: unknown) => void unhandled.push(e);
  beforeEach(() => {
    unhandled.length = 0;
    process.on("unhandledRejection", onUnhandled);
  });
  afterEach(() => {
    process.off("unhandledRejection", onUnhandled);
  });
  async function settle() {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
    await flushPromises();
  }
  async function openDialog() {
    mockLoads();
    const wrapper = await mountAndSelect();
    await wrapper.find('[data-testid="convert-component"]').trigger("click");
    await wrapper.find('[data-testid="conversion-source"]').setValue("monitor");
    return wrapper;
  }

  it("a rejected preview says it could not be made", async () => {
    apiMock.POST.mockImplementation(() => Promise.reject(new TypeError("Failed to fetch")));
    const wrapper = await openDialog();
    await wrapper.find('[data-testid="conversion-preview"]').trigger("click");
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(wrapper.get('[data-testid="conversion-error"]').text()).toBe("Could not preview the change.");
    expect(wrapper.text()).not.toContain("Failed to fetch");
    expect(wrapper.get('[data-testid="conversion-preview"]').attributes("disabled"), "Preview is free again").toBeUndefined();
  });

  it("a rejected confirmation says it could not be applied", async () => {
    apiMock.POST.mockImplementation((path: string) =>
      path.endsWith("/conversion/preview")
        ? Promise.resolve({ data: { revision: 4, page_generation: 9, before: {}, after: {} }, response: { ok: true, status: 200 } })
        : Promise.reject(new TypeError("Failed to fetch")),
    );
    const wrapper = await openDialog();
    await wrapper.find('[data-testid="conversion-preview"]').trigger("click");
    await settle();
    await wrapper.get('[data-testid="conversion-confirm"]').trigger("click");
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(wrapper.get('[data-testid="conversion-error"]').text()).toBe("Could not apply the change.");
    expect(wrapper.text()).not.toContain("Failed to fetch");
  });
});

// iter-0232 round 3, item 8: deleting a component, removing a subscriber and deleting the page judged
// the answer by `res.error` alone — an empty 502 took the row off the list — and said nothing either way.
describe("StatusPagesView deletes refused without a body (iter-0232 round 3, item 8)", () => {
  const EMPTY_502 = { error: undefined, response: { ok: false, status: 502 } };
  async function settle() {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
    await flushPromises();
  }

  it("a component stays listed and the failure is said", async () => {
    mockLoads();
    apiMock.DELETE.mockResolvedValue(EMPTY_502);
    const wrapper = await mountAndSelect();
    await wrapper.get('[aria-label="Delete component"]').trigger("click");
    await settle();
    expect(wrapper.find('[data-testid="convert-component"]').exists(), "the component is still listed").toBe(true);
    expect(wrapper.text()).toContain("Could not delete the component.");
  });

  it("a subscriber stays listed and the failure is said", async () => {
    mockLoads();
    apiMock.GET.mockImplementation((path: string) => {
      if (path.includes("subscribers")) return Promise.resolve({ data: [{ id: "s1", email: "ops@example.com", created_at: "2026-11-01T00:00:00Z" }] });
      if (path.includes("status-pages") && path.includes("components")) return Promise.resolve({ data: [serviceComponent] });
      if (path.includes("organizations")) return Promise.resolve({ data: [page] });
      return Promise.resolve({ data: [] });
    });
    apiMock.DELETE.mockResolvedValue(EMPTY_502);
    const wrapper = await mountAndSelect();
    await wrapper.findAll("button").find((b) => b.text() === "Remove")!.trigger("click");
    await wrapper.findAll("button").find((b) => b.text() === "Confirm")!.trigger("click");
    await settle();
    expect(wrapper.text(), "the subscriber is still listed").toContain("ops@example.com");
    expect(wrapper.text()).toContain("Could not remove the subscriber.");
  });

  it("the page stays selected and the failure is said", async () => {
    mockLoads();
    apiMock.DELETE.mockResolvedValue(EMPTY_502);
    const wrapper = await mountAndSelect();
    await wrapper.findAll("button").find((b) => b.text() === "Delete")!.trigger("click");
    await wrapper.findAll("button").find((b) => b.text() === "Confirm")!.trigger("click");
    await settle();
    expect(wrapper.find('[data-testid="convert-component"]').exists(), "the page is still shown").toBe(true);
    expect(wrapper.text()).toContain("Could not delete the page.");
  });
});
