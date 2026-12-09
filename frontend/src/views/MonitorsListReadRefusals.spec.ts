import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import MonitorsView from "@/views/MonitorsView.vue";

// iter-0232 round 3 (follow-up, rule 3): the monitors list took its read as `res.data ?? []`. A refusal
// with or without a body, or a 2xx without one, drew "No monitors yet." It is the page's read error; a
// JSON `null` list is still an empty list.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" } }));

type Answer = () => Promise<unknown>;
const REFUSALS: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["an empty-text 502", () => Promise.resolve({ error: "", response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];

let wrapper: VueWrapper | null = null;
async function mountWith(answer: Answer) {
  const pinia = createPinia();
  setActivePinia(pinia);
  useWorkspace().$patch({ orgs: [{ id: "oA", name: "Acme" }], orgId: "oA", projects: [{ id: "pA1", name: "alpha" }], projectId: "pA1", projectState: "ready", loaded: true });
  useSession().$patch({ user: { id: "u1", email: "u1@example.test", is_global_admin: false } as never, memberships: [{ org_id: "oA", role: "editor" } as never] });
  apiMock.GET.mockReset().mockImplementation(answer);
  wrapper = mount(MonitorsView, { global: { plugins: [pinia], stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return wrapper;
}
afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
});
beforeEach(() => localStorage.clear());

describe("MonitorsView: a refused read is a read error, never an empty list (iter-0232 round 3, rule 3)", () => {
  for (const [name, answer] of REFUSALS) {
    it(name, async () => {
      const w = await mountWith(answer);
      expect(w.text()).toContain("Could not load monitors.");
      expect(w.text()).not.toContain("No monitors yet.");
      expect(w.text()).not.toContain("Failed to fetch");
    });
  }
  it("a JSON null list is an empty list", async () => {
    const w = await mountWith(() => Promise.resolve({ data: null, response: { ok: true, status: 200 } }));
    expect(w.text()).not.toContain("Could not load monitors.");
    expect(w.text()).toContain("No monitors yet.");
  });
});
