import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import NewIncidentView from "@/views/NewIncidentView.vue";

// iter-0232 round 3 (follow-up, rule 3): the new-incident form took the project's monitors as
// `res.data ?? []`; a refused read offered no affected monitor as if the project had none, and a rejected
// one was an unhandled rejection. It is said in the form's error line; a JSON `null` list is empty.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({ useRouter: () => ({ push: vi.fn() }) }));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => ({ init: () => Promise.resolve(), orgId: "org-a", orgName: "Org", projectId: "project-a", projectName: "Project A", projects: [{ id: "project-a", name: "Project A" }] }),
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));
vi.mock("@/components/AppShell.vue", () => ({ default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" } }));

type Answer = () => Promise<unknown>;
const REFUSALS: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["an empty-text 502", () => Promise.resolve({ error: "", response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];
const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => process.off("unhandledRejection", onUnhandled));

async function mountWith(answer: Answer) {
  apiMock.GET.mockReset().mockImplementation(answer);
  const w = mount(NewIncidentView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
  return w;
}

describe("NewIncidentView: a refused monitors read is said (iter-0232 round 3, rule 3)", () => {
  for (const [name, answer] of REFUSALS) {
    it(name, async () => {
      const w = await mountWith(answer);
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w.text()).toContain("Could not load the project's monitors.");
      expect(w.text()).not.toContain("Failed to fetch");
      w.unmount();
    });
  }
  it("a JSON null list is an empty list", async () => {
    const w = await mountWith(() => Promise.resolve({ data: null, response: { ok: true, status: 200 } }));
    expect(w.text()).not.toContain("Could not load the project's monitors.");
    w.unmount();
  });
});
