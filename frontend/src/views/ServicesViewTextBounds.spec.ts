import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ServicesView from "@/views/ServicesView.vue";

// FR-044 I10 (func-alert-text-bounds.md §8): a service's name, 120 code points, at create — the API
// has no door that renames a service (§4.1).

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({ useRouter: () => ({ push: vi.fn() }), RouterLink: { props: ["to"], template: "<a><slot /></a>" } }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => ({
    init: () => Promise.resolve(),
    orgId: "o1",
    projectId: "p1",
    orgName: "Acme",
    projectName: "API",
    noteServiceCount: () => undefined,
  }),
}));

const EMOJI = "🙂";

async function openCreate() {
  apiMock.GET.mockResolvedValue({ data: [] });
  apiMock.POST.mockResolvedValue({ data: { id: "sv1" } });
  const w = mount(ServicesView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  await w.get('[data-testid="service-create-open"]').trigger("click");
  await w.get('[data-testid="service-create-slug"]').setValue("checkout");
  return w;
}

describe("ServicesView create: service name bound", () => {
  beforeEach(() => {
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
  });

  it("counts code points: an emoji name of 120 is created", async () => {
    const w = await openCreate();
    await w.get('[data-testid="service-create-name"]').setValue(EMOJI.repeat(120));
    await flushPromises();
    expect(w.find('[data-testid="service-create-name-bound-error"]').exists()).toBe(false);
    await w.get("form").trigger("submit");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(apiMock.POST.mock.calls[0][1].body).toEqual({ slug: "checkout", name: EMOJI.repeat(120) });
  });

  it("blocks 121 code points with the sentence where the form shows its errors, and does not submit", async () => {
    const w = await openCreate();
    await w.get('[data-testid="service-create-name"]').setValue(EMOJI.repeat(121));
    await flushPromises();
    expect(w.get('[data-testid="service-create-name-bound-error"]').text()).toBe("Name must be at most 120 characters");
    expect(w.get('[data-testid="service-create-submit"]').attributes("disabled")).toBeDefined();
    await w.get("form").trigger("submit");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });
});
