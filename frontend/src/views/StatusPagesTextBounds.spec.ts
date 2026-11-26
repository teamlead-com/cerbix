import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// FR-044 I10 (func-alert-text-bounds.md §3 D1/D3, §8): a status page's title and a component's name,
// 120 code points each, counted on the value the form sends (trimmed). The page's one-row edit form
// keeps an old over-long title left as loaded, with the hint under the row.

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
const OLD_LONG = "Legacy status " + "x".repeat(150);

function mountView(page: Record<string, unknown> = { id: "sp1", org_id: "o1", slug: "acme-status", title: "Acme", visibility: "public" }) {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  apiMock.GET.mockImplementation((path: string) => {
    if (path.includes("organizations")) return Promise.resolve({ data: [page] });
    return Promise.resolve({ data: [] });
  });
  apiMock.POST.mockImplementation((_p: string, init: { body: Record<string, unknown> }) =>
    Promise.resolve({ data: { id: "new", ...init.body } }),
  );
  apiMock.PATCH.mockImplementation((_p: string, init: { body: Record<string, unknown> }) =>
    Promise.resolve({ data: { ...page, ...init.body } }),
  );
  return mount(StatusPagesView, { global: { stubs: { RouterLink } } });
}

const button = (w: VueWrapper, label: string) => w.findAll("button").find((b) => b.text().trim() === label)!;
async function selectPage(w: VueWrapper, title: string) {
  await w.findAll("button").find((b) => b.text().includes(title))!.trigger("click");
  await flushPromises();
}

describe("status page title bound — create", () => {
  beforeEach(() => vi.clearAllMocks());

  async function openCreate() {
    const w = mountView();
    await flushPromises();
    await button(w, "New page").trigger("click");
    await w.get('input[placeholder="acme-status"]').setValue("new-status");
    return w;
  }

  it("an emoji title of 120 code points is created", async () => {
    const w = await openCreate();
    await w.get('input[placeholder="Acme Status"]').setValue(EMOJI.repeat(120));
    await flushPromises();
    expect(w.find('[data-testid="page-create-title-bound-error"]').exists()).toBe(false);
    await button(w, "Create").trigger("click");
    await flushPromises();
    const post = apiMock.POST.mock.calls.find((c) => String(c[0]).includes("organizations"));
    expect(post?.[1].body.title).toBe(EMOJI.repeat(120));
  });

  it("121 code points: the sentence where the form shows its errors, and nothing is sent", async () => {
    const w = await openCreate();
    await w.get('input[placeholder="Acme Status"]').setValue(EMOJI.repeat(121));
    await flushPromises();
    expect(w.get('[data-testid="page-create-title-bound-error"]').text()).toBe("Title must be at most 120 characters");
    expect(button(w, "Create").attributes("disabled")).toBeDefined();
    await button(w, "Create").trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });
});

describe("status page title bound — the one-row edit form (D3)", () => {
  beforeEach(() => vi.clearAllMocks());

  async function openEdit(title: string) {
    const w = mountView({ id: "sp1", org_id: "o1", slug: "acme-status", title, visibility: "public" });
    await flushPromises();
    await selectPage(w, title.slice(0, 10));
    await button(w, "Edit").trigger("click");
    await flushPromises();
    return w;
  }
  const titleInput = (w: VueWrapper) => w.findAll('input[type="text"]').find((i) => (i.element as HTMLInputElement).classList.contains("w-[200px]"))!;

  it("saves an old over-long title left as loaded, with the hint under the row", async () => {
    const w = await openEdit(OLD_LONG);
    const hint = w.get('[data-testid="page-edit-title-bound-hint"]');
    expect(hint.text()).toBe("This title is longer than 120 characters. Shorten it to change it.");
    expect(hint.classes(), "the line takes its own row under the form's row").toContain("w-full");
    expect(w.find('[data-testid="page-edit-title-bound-error"]').exists()).toBe(false);
    await titleInput(w).setValue(OLD_LONG + "?");
    await flushPromises();
    await titleInput(w).setValue(` ${OLD_LONG}`);
    await flushPromises();
    expect(w.find('[data-testid="page-edit-title-bound-error"]').exists()).toBe(false);
    await button(w, "Save").trigger("click");
    await flushPromises();
    expect(apiMock.PATCH).toHaveBeenCalledTimes(1);
    expect(apiMock.PATCH.mock.calls[0][1].body.title).toBe(OLD_LONG);
  });

  it("blocks a changed over-long title with the sentence", async () => {
    const w = await openEdit(OLD_LONG);
    await titleInput(w).setValue(OLD_LONG + "?");
    await flushPromises();
    expect(w.get('[data-testid="page-edit-title-bound-error"]').text()).toBe("Title must be at most 120 characters");
    expect(w.find('[data-testid="page-edit-title-bound-hint"]').exists()).toBe(false);
    expect(button(w, "Save").attributes("disabled")).toBeDefined();
    await button(w, "Save").trigger("click");
    await flushPromises();
    expect(apiMock.PATCH).not.toHaveBeenCalled();
  });

  it("an emoji title of 120 code points saves; 121 is blocked", async () => {
    const w = await openEdit("Acme");
    await titleInput(w).setValue(EMOJI.repeat(121));
    await flushPromises();
    expect(w.get('[data-testid="page-edit-title-bound-error"]').text()).toBe("Title must be at most 120 characters");
    await titleInput(w).setValue(EMOJI.repeat(120));
    await flushPromises();
    expect(w.find('[data-testid="page-edit-title-bound-error"]').exists()).toBe(false);
    await button(w, "Save").trigger("click");
    await flushPromises();
    expect(apiMock.PATCH.mock.calls[0][1].body.title).toBe(EMOJI.repeat(120));
  });
});

describe("component name bound — create", () => {
  beforeEach(() => vi.clearAllMocks());

  async function openPage() {
    const w = mountView();
    await flushPromises();
    await selectPage(w, "Acme");
    await w.get('[data-testid="new-component-source"]').setValue("manual");
    return w;
  }

  it("an emoji name of 120 code points is added", async () => {
    const w = await openPage();
    await w.get('input[placeholder="API"]').setValue(EMOJI.repeat(120));
    await flushPromises();
    expect(w.find('[data-testid="component-name-bound-error"]').exists()).toBe(false);
    await button(w, "Add").trigger("click");
    await flushPromises();
    const post = apiMock.POST.mock.calls.find((c) => String(c[0]).includes("components"));
    expect(post?.[1].body.name).toBe(EMOJI.repeat(120));
  });

  it("121 code points: the sentence where the form shows its errors, and nothing is sent", async () => {
    const w = await openPage();
    await w.get('input[placeholder="API"]').setValue(EMOJI.repeat(121));
    await flushPromises();
    expect(w.get('[data-testid="component-name-bound-error"]').text()).toBe("Name must be at most 120 characters");
    expect(button(w, "Add").attributes("disabled")).toBeDefined();
    await button(w, "Add").trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });
});
