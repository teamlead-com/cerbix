import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import MonitorDetailView from "@/views/MonitorDetailView.vue";

// iter-0232 round 3.
//
// Item 23: deleting a monitor judged the answer by `res.error` alone and said nothing either way — an
// empty 502 went to the monitors list as if the monitor were gone, a refusal with a body left the
// confirmation closed with no word, a rejected request was an unhandled rejection. And the 409
// `managed_by_file` (a file provider owns the monitor, or a file-owned service declares it) is said in
// words, never as the code.
//
// Item 8 (the sweep): pausing and the lifecycle actions (retire) judged their answer the same way, and
// threw on a rejected request.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const push = vi.hoisted(() => vi.fn());
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { id: "mon1" }, query: {} }),
  useRouter: () => ({ push, replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true, canOrgWrite: () => true }),
}));
vi.mock("@/stores/live", () => ({
  useLive: () => ({ connect: () => {}, statuses: {} as Record<string, string> }),
}));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  const ws = reactive({ init: () => Promise.resolve(), orgId: "oA", projectId: "pA", orgName: "Acme", projectName: "alpha", projects: [], transitionPending: false, transitionError: "" });
  return { useWorkspace: () => ws };
});

const MONITOR = {
  id: "mon1",
  project_id: "pA",
  name: "checkout-api",
  type: "http",
  target: "https://example.test/",
  status: "up",
  enabled: true,
  interval_seconds: 60,
  timeout_seconds: 10,
  retries: 0,
  management: { source: "ui" },
};
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });

type Answer = () => Promise<unknown>;
const FAILURES: [string, Answer, string][] = [
  ["a 500 with the server's sentence", () => Promise.resolve({ error: { error: "database unavailable" }, response: { ok: false, status: 500 } }), "database unavailable"],
  ["an empty 502", () => Promise.resolve({ error: undefined, response: { ok: false, status: 502 } }), ""],
  ["an empty-text 503", () => Promise.resolve({ error: "", response: { ok: false, status: 503 } }), ""],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch")), ""],
];
const MANAGED: [string, unknown, string][] = [
  [
    "a file provider owns the monitor",
    { error: "managed_by_file", management: { source: "file", provider: "platform-bundles", uid: "u1", path: "monitors/checkout.yaml", read_only: true } },
    "This monitor is managed by the file provider “platform-bundles” (monitors/checkout.yaml). Change it in that file.",
  ],
  [
    "a file-owned service declares the monitor",
    { error: "managed_by_file", management: { source: "file", provider: "platform-bundles", uid: "s1", path: "services/checkout.yaml", read_only: true, via: "service" } },
    "A service from the file provider “platform-bundles” (services/checkout.yaml) declares this monitor. Remove it from that service's file first.",
  ],
  ["the code alone", { error: "managed_by_file" }, "This monitor is managed by a file provider. Change it in the provider's file."],
];

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  push.mockReset();
  apiMock.GET.mockImplementation((path: string) => {
    if (path === "/api/v1/monitors/{monitorID}") return Promise.resolve(ok(MONITOR));
    if (path === "/api/v1/monitors/{monitorID}/sla") return Promise.resolve(ok({ windows: [] }));
    return Promise.resolve(ok([]));
  });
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
async function mountView() {
  const w = mount(MonitorDetailView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await settle();
  return w;
}
const button = (w: ReturnType<typeof mount>, text: string) => {
  const b = w.findAll("button").find((x) => x.text().trim() === text);
  expect(b, `a button "${text}"`).toBeTruthy();
  return b!;
};
const lifecycleLine = (w: ReturnType<typeof mount>) => w.find('[data-testid="lifecycle-error"]');

async function deleteWith(answer: Answer) {
  apiMock.DELETE.mockImplementation(answer);
  const w = await mountView();
  await button(w, "Delete").trigger("click");
  await button(w, "Confirm").trigger("click");
  await settle();
  return w;
}

describe("MonitorDetailView: a refused delete is said and stays on the page (iter-0232 round 3, item 23)", () => {
  for (const [name, answer, said] of FAILURES) {
    it(name, async () => {
      const w = await deleteWith(answer);
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(push, "not to the monitors list").not.toHaveBeenCalled();
      expect(lifecycleLine(w).text()).toBe(said || "Could not delete the monitor.");
      expect(w.text(), "never the browser's words").not.toContain("Failed to fetch");
      w.unmount();
    });
  }

  for (const [name, body, sentence] of MANAGED) {
    it(`409 managed_by_file, ${name}: said in words`, async () => {
      const w = await deleteWith(() => Promise.resolve({ error: body, response: { ok: false, status: 409 } }));
      expect(push).not.toHaveBeenCalled();
      expect(lifecycleLine(w).text()).toBe(sentence);
      expect(w.text(), "never the bare code").not.toContain("managed_by_file");
      w.unmount();
    });
  }

  it("a 204 goes to the monitors list", async () => {
    const w = await deleteWith(() => Promise.resolve({ data: undefined, error: undefined, response: { ok: true, status: 204 } }));
    expect(push).toHaveBeenCalledWith({ name: "monitors" });
    expect(lifecycleLine(w).exists()).toBe(false);
    w.unmount();
  });
});

describe("MonitorDetailView: pause and retire refused without a body are failures (iter-0232 round 3, item 8)", () => {
  for (const [name, answer, said] of FAILURES) {
    it(`pausing, ${name}: said, and the monitor is still shown running`, async () => {
      apiMock.PATCH.mockImplementation(answer);
      const w = await mountView();
      await button(w, "Pause").trigger("click");
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(lifecycleLine(w).text()).toBe(said || "Could not pause the monitor.");
      expect(button(w, "Pause").exists(), "still running").toBe(true);
      w.unmount();
    });

    it(`retiring, ${name}: said, never a retired monitor`, async () => {
      apiMock.POST.mockImplementation(answer);
      const w = await mountView();
      await w.get('[data-testid="retire-monitor"]').trigger("click");
      await w.get('[data-testid="retire-confirm-yes"]').trigger("click");
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(lifecycleLine(w).text()).toBe(said || "The action did not complete.");
      w.unmount();
    });
  }

  for (const [name, body, sentence] of MANAGED.slice(0, 1)) {
    it(`retiring, 409 managed_by_file, ${name}: said in words`, async () => {
      apiMock.POST.mockResolvedValue({ error: body, response: { ok: false, status: 409 } });
      const w = await mountView();
      await w.get('[data-testid="retire-monitor"]').trigger("click");
      await w.get('[data-testid="retire-confirm-yes"]').trigger("click");
      await settle();
      expect(lifecycleLine(w).text()).toBe(sentence);
      w.unmount();
    });
  }
});
