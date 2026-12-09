import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// iter-0232 round 4, item 14: creating a page, adding a component and saving a page's edit ran in a
// `try … finally` without a `catch`. A rejected request (no answer at all) escaped as an unhandled
// rejection: the busy flag ended and nothing was said. Each now says it in the form's own error line.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ isOrgAdmin: () => true }) }));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsHolder.value }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

const PAGES = "/api/v1/organizations/{orgID}/status-pages";
const PAGE_A = { id: "sp-a", slug: "alpha-status", title: "Alpha status", visibility: "public" };
const ok = (data: unknown) => Promise.resolve({ data, error: undefined, response: { ok: true, status: 200 } });
const BROWSER = "Failed to fetch";

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  wsHolder.value = reactive({ init: () => Promise.resolve(), orgId: "oA", projectId: "pA", orgName: "Acme", projectName: "alpha" });
  apiMock.GET.mockImplementation((path: string) => (path === PAGES ? ok([PAGE_A]) : ok([])));
  apiMock.POST.mockImplementation(() => Promise.reject(new TypeError(BROWSER)));
  apiMock.PATCH.mockImplementation(() => Promise.reject(new TypeError(BROWSER)));
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});

async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}
async function mountView(): Promise<VueWrapper> {
  w = mount(StatusPagesView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await settle();
  return w;
}
const vm = (v: VueWrapper) => v.vm as unknown as Obj;
async function selectA(v: VueWrapper) {
  await v.get('[data-testid="page-row"][data-slug="alpha-status"]').trigger("click");
  await settle();
}

describe("StatusPagesView: a rejected action is said, not an unhandled rejection (iter-0232 round 4, item 14)", () => {
  it("creating a page", async () => {
    const v = await mountView();
    vm(v).showCreate = true;
    vm(v).pageForm.slug = "beta-status";
    vm(v).pageForm.title = "Beta status";
    await flushPromises();
    await vm(v).createPage();
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(vm(v).createError).toBe("Could not create the page.");
    expect(v.text()).toContain("Could not create the page.");
    expect(v.text()).not.toContain(BROWSER);
    expect(vm(v).creating, "the busy flag ends").toBe(false);
  });

  it("adding a component", async () => {
    const v = await mountView();
    await selectA(v);
    vm(v).compForm.source = "manual";
    vm(v).compForm.name = "Checkout";
    await flushPromises();
    await vm(v).addComponent();
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(vm(v).compError).toBe("Could not add the component.");
    expect(v.text()).toContain("Could not add the component.");
    expect(v.text()).not.toContain(BROWSER);
    expect(vm(v).addingComp).toBe(false);
  });

  it("saving a page's edit", async () => {
    const v = await mountView();
    await selectA(v);
    vm(v).startEdit();
    vm(v).editForm.title = "Alpha status, renamed";
    await flushPromises();
    await vm(v).saveEdit();
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(vm(v).editError).toBe("Could not save the page.");
    expect(v.text()).toContain("Could not save the page.");
    expect(v.text()).not.toContain(BROWSER);
    expect(vm(v).editing, "the edit form stays open").toBe(true);
    expect(vm(v).savingEdit).toBe(false);
  });
});
