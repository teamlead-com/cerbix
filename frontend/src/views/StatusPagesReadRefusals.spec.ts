import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// iter-0232 round 3 (follow-up, rule 3): the status pages screen took its reads — the organization's
// pages, the project's monitors and services (the component sources), a page's components and its
// subscribers — as `res.data ?? []` with no judgement. A refused read drew "No status pages yet.", an
// empty source picker, "No components yet." or no subscriber; a rejected components or subscribers read
// was an unhandled rejection. Each is now a read error in the screen's existing places; a JSON `null`
// list is still an empty list.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" } }));
vi.mock("@/stores/session", () => ({ useSession: () => ({ isOrgAdmin: () => true }) }));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => ({ init: () => Promise.resolve(), orgId: "o1", projectId: "p1", orgName: "Acme", projectName: "Payments" }),
}));

type Answer = () => Promise<unknown>;
const ok = (data: unknown): Answer => () => Promise.resolve({ data, response: { ok: true, status: 200 } });
const REFUSALS: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["an empty-text 502", () => Promise.resolve({ error: "", response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];
const PAGES = "/api/v1/organizations/{orgID}/status-pages";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const SERVICES = "/api/v1/projects/{projectID}/services";
const COMPONENTS = "/api/v1/status-pages/{pageID}/components";
const SUBSCRIBERS = "/api/v1/status-pages/{pageID}/subscribers";
const page = { id: "sp1", org_id: "o1", slug: "acme-status", title: "Acme", visibility: "public" };
const component = { id: "c1", status_page_id: "sp1", org_id: "o1", name: "Checkout", source: "manual", manual_status: "operational" };

function serve(over: Record<string, Answer>) {
  const routes: Record<string, Answer> = {
    [PAGES]: ok([page]),
    [MONITORS]: ok([{ id: "mon1", name: "checkout-http" }]),
    [SERVICES]: ok([]),
    [COMPONENTS]: ok([component]),
    [SUBSCRIBERS]: ok([{ id: "s1", email: "ops@example.com", created_at: "2026-11-01T00:00:00Z" }]),
    ...over,
  };
  apiMock.GET.mockImplementation((path: string) => (routes[path] ?? ok([]))());
}

let w: VueWrapper | null = null;
const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  for (let i = 0; i < 3; i++) {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
  }
}
async function mountAndSelect() {
  w = mount(StatusPagesView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await settle();
  const b = w.findAll("button").find((x) => x.text().includes("Acme"));
  if (b) {
    await b.trigger("click");
    await settle();
  }
  return w;
}

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});

describe("StatusPagesView: a refused read is a read error, never an empty list (iter-0232 round 3, rule 3)", () => {
  for (const [name, answer] of REFUSALS) {
    it(`the pages read, ${name}`, async () => {
      serve({ [PAGES]: answer });
      w = mount(StatusPagesView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
      await settle();
      expect(unhandled).toEqual([]);
      expect(w.text()).toContain("Could not load status pages.");
      expect(w.text()).not.toContain("No status pages yet.");
      expect(w.text()).not.toContain("Failed to fetch");
    });

    for (const path of [MONITORS, SERVICES]) {
      it(`the component sources (${path}), ${name}`, async () => {
        serve({ [path]: answer });
        w = mount(StatusPagesView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
        await settle();
        expect(unhandled).toEqual([]);
        expect(w.get('[data-testid="sources-error"]').text()).toBe("Could not load this project's monitors and services.");
        expect(w.text(), "the pages are still shown").toContain("Acme");
      });
    }

    it(`a page's components, ${name}`, async () => {
      serve({ [COMPONENTS]: answer });
      await mountAndSelect();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w!.text()).toContain("Could not load this page's components.");
      expect(w!.text()).not.toContain("No components yet.");
      expect(w!.text()).not.toContain("Failed to fetch");
    });

    it(`a page's subscribers, ${name}`, async () => {
      serve({ [SUBSCRIBERS]: answer });
      await mountAndSelect();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w!.get('[data-testid="subscriber-remove-error"]').text()).toBe("Could not load the subscribers.");
      expect(w!.text()).not.toContain("No subscribers yet");
    });
  }

  it("JSON null lists are empty lists", async () => {
    serve({ [COMPONENTS]: ok(null), [SUBSCRIBERS]: ok(null) });
    await mountAndSelect();
    expect(w!.text()).toContain("No components yet.");
    expect(w!.text()).toContain("No subscribers yet");
    expect(w!.text()).not.toContain("Could not load");
  });
});
