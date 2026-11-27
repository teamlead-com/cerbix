import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// FR-046 I10 (func-field-bounds.md §3 D1/D2, §4.3): a status page's slug (63) in the create form, and a
// component's description (500) and group (120) in the component create form — code points of the
// value the form sends (trimmed). The SPA has no form that edits a component or a slug, so there is no
// old value to keep.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ isOrgAdmin: () => true }) }));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => ({ init: () => Promise.resolve(), orgId: "o1", projectId: "p1", orgName: "Acme", projectName: "Payments" }),
}));

const RouterLink = { props: ["to"], template: "<a><slot /></a>" };
const EMOJI = "🙂";

function mountView() {
  const page = { id: "sp1", org_id: "o1", slug: "acme-status", title: "Acme", visibility: "public" };
  for (const fn of Object.values(apiMock)) fn.mockReset();
  apiMock.GET.mockImplementation((path: string) => {
    if (path.includes("organizations")) return Promise.resolve({ data: [page] });
    return Promise.resolve({ data: [] });
  });
  apiMock.POST.mockImplementation((_p: string, init: { body: Record<string, unknown> }) => Promise.resolve({ data: { id: "new", ...init.body } }));
  return mount(StatusPagesView, { global: { stubs: { RouterLink } } });
}

const button = (w: VueWrapper, label: string) => w.findAll("button").find((b) => b.text().trim() === label)!;

describe("status page slug bound — create", () => {
  beforeEach(() => vi.clearAllMocks());

  async function openCreate(slug: string) {
    const w = mountView();
    await flushPromises();
    await button(w, "New page").trigger("click");
    await w.get('input[placeholder="Acme Status"]').setValue("Acme Status");
    await w.get('input[placeholder="acme-status"]').setValue(slug);
    await flushPromises();
    return w;
  }

  it("a slug of 63 four-byte characters is created", async () => {
    const w = await openCreate(EMOJI.repeat(63));
    expect(w.find('[data-testid="page-create-slug-bound-error"]').exists()).toBe(false);
    await button(w, "Create").trigger("click");
    await flushPromises();
    const post = apiMock.POST.mock.calls.find((c) => String(c[0]).includes("organizations"));
    expect(post?.[1].body.slug).toBe(EMOJI.repeat(63));
  });

  it("64: the server's sentence where the form shows its errors, and nothing is sent", async () => {
    const w = await openCreate("s".repeat(64));
    expect(w.get('[data-testid="page-create-slug-bound-error"]').text()).toBe("Slug must be at most 63 characters");
    expect(button(w, "Create").attributes("disabled")).toBeDefined();
    await button(w, "Create").trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it("counts the slug it sends: white space at the ends is not counted", async () => {
    const w = await openCreate(`  ${"s".repeat(63)}  `);
    expect(w.find('[data-testid="page-create-slug-bound-error"]').exists()).toBe(false);
  });
});

describe("component description and group bounds — create", () => {
  beforeEach(() => vi.clearAllMocks());

  async function openPage() {
    const w = mountView();
    await flushPromises();
    await w.findAll("button").find((b) => b.text().includes("Acme"))!.trigger("click");
    await flushPromises();
    await w.get('[data-testid="new-component-source"]').setValue("manual");
    await w.get('input[placeholder="API"]').setValue("API");
    return w;
  }
  const group = (w: VueWrapper) => w.get('input[placeholder="Services"]');
  const description = (w: VueWrapper) => w.get('input[placeholder="Public REST API"]');

  it("a description of 500 and a group of 120 emoji are added", async () => {
    const w = await openPage();
    await description(w).setValue(EMOJI.repeat(500));
    await group(w).setValue(EMOJI.repeat(120));
    await flushPromises();
    expect(w.find('[data-testid="component-description-bound-error"]').exists()).toBe(false);
    expect(w.find('[data-testid="component-group-bound-error"]').exists()).toBe(false);
    await button(w, "Add").trigger("click");
    await flushPromises();
    const post = apiMock.POST.mock.calls.find((c) => String(c[0]).includes("components"));
    expect(post?.[1].body.description).toBe(EMOJI.repeat(500));
    expect(post?.[1].body.group).toBe(EMOJI.repeat(120));
  });

  it("a description of 501: the sentence, and nothing is sent", async () => {
    const w = await openPage();
    await description(w).setValue(EMOJI.repeat(501));
    await flushPromises();
    expect(w.get('[data-testid="component-description-bound-error"]').text()).toBe("Description must be at most 500 characters");
    expect(button(w, "Add").attributes("disabled")).toBeDefined();
    await button(w, "Add").trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it("a group of 121: the sentence, and nothing is sent", async () => {
    const w = await openPage();
    await group(w).setValue(EMOJI.repeat(121));
    await flushPromises();
    expect(w.get('[data-testid="component-group-bound-error"]').text()).toBe("Group must be at most 120 characters");
    expect(button(w, "Add").attributes("disabled")).toBeDefined();
    await button(w, "Add").trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });
});
