import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import PublicStatusView from "@/views/PublicStatusView.vue";

// iter-0232 round 3 (follow-up, rule 3): the public status page said "This status page is not available."
// for ANY refused read — a 500, an empty 502, a 200 without a body — and a rejected read was an unhandled
// rejection that left "Loading…" on for good. Only a 404 is "not available"; any other failure says the
// page could not be loaded, and the loading ends.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), DELETE: vi.fn() }));
const routeMock = vi.hoisted(() => ({ params: { slug: "public-status" }, query: {} as Record<string, string> }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({ useRoute: () => routeMock }));
vi.mock("@/composables/useTheme", async () => {
  const { ref } = await import("vue");
  return { useTheme: () => ({ theme: ref("light"), toggle: vi.fn() }) };
});
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ logoUrl: "", footerText: "", supportUrl: "" }) }));

type Answer = () => Promise<unknown>;
const REFUSALS: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["an empty-text 502", () => Promise.resolve({ error: "", response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];
const NOT_AVAILABLE = "This status page is not available.";
const UNREAD = "Could not load this status page.";

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  routeMock.query = {};
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => process.off("unhandledRejection", onUnhandled));

async function mountWith(answer: Answer, auth?: Answer) {
  apiMock.GET.mockImplementation((path: string) => (path.includes("/render") && auth ? auth() : answer()));
  const w = mount(PublicStatusView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  for (let i = 0; i < 3; i++) {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
  }
  return w;
}

describe("PublicStatusView: only a 404 is 'not available' (iter-0232 round 3, rule 3)", () => {
  it("a 404 says the page is not available", async () => {
    const w = await mountWith(() => Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } }));
    expect(w.text()).toContain(NOT_AVAILABLE);
    expect(w.text()).not.toContain("Loading…");
    w.unmount();
  });

  for (const [name, answer] of REFUSALS) {
    it(`${name}: could not be loaded, never "not available", no endless Loading…`, async () => {
      const w = await mountWith(answer);
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w.text()).toContain(UNREAD);
      expect(w.text()).not.toContain(NOT_AVAILABLE);
      expect(w.text()).not.toContain("Loading…");
      expect(w.text()).not.toContain("Failed to fetch");
      w.unmount();
    });

    it(`a member's preview whose render read is ${name}: could not be loaded`, async () => {
      routeMock.query = { preview: "sp1" };
      const w = await mountWith(() => Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } }), answer);
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w.text()).toContain(UNREAD);
      expect(w.text()).not.toContain("Loading…");
      w.unmount();
    });
  }
});
