import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ProjectGatePolicy from "@/components/settings/ProjectGatePolicy.vue";

// iter-0232 (D-0297) item 10: Settings → Project → Release gate after a read of the project's policy
// that failed. The panel said so in its body, but its header still claimed "no project policy" and
// offered an enabled "Configure policy" — whose editor would then have sent a new policy with no base
// revision over whatever the project holds. After a failed read the header makes no claim about the
// policy, the button is disabled, and the editor cannot be opened; a read that succeeds afterwards
// gives both back. A 404 is the one answer that means "no project policy" and keeps both.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
function deferredCall(method: string) {
  return () =>
    new Promise((resolve, reject) => {
      pending.push({ method, resolve, reject });
    });
}
function take(method: string): Pending {
  const i = pending.findIndex((p) => p.method === method);
  expect(i, `a pending ${method}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.PUT.mockImplementation(deferredCall("PUT"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
});

const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
async function mountOn(pid: string) {
  const w = mount(ProjectGatePolicy, { props: { projectId: pid, canManage: true } });
  await flushPromises();
  return w;
}

const POLICY = {
  schema_version: 1,
  window: "30d",
  clauses: { budget_exhausted: "block", budget_consumed: "warn", page_burn_firing: "block", ticket_burn_firing: "warn", service_incident_open: "warn" },
  budget_consumed_percent: 90,
  max_seal_lag_seconds: 900,
  unknown_behavior: "warn",
  revision: 7,
  updated_at: "2026-09-01T10:00:00Z",
  updated_by: "alice@example.com",
};

const FAILED_READS: { name: string; answer: (p: Pending) => void; want: string }[] = [
  { name: "a 500 with the server's code", answer: (p) => p.resolve({ error: { error: "internal error" }, response: { status: 500 } }), want: "internal error" },
  { name: "an empty 502", answer: (p) => p.resolve({ error: undefined, response: { status: 502 } }), want: "The server answered HTTP 502." },
  { name: "a 200 without a body", answer: (p) => p.resolve({ data: undefined, response: { status: 200 } }), want: "Could not load the project gate policy." },
  { name: "a rejected request", answer: (p) => p.reject(new TypeError("Failed to fetch")), want: "Could not load the project gate policy." },
];

describe("ProjectGatePolicy · a failed read (iter-0232 item 10)", () => {
  for (const f of FAILED_READS) {
    it(`${f.name}: the error is shown, no "no project policy", and Configure is disabled`, async () => {
      const w = await mountOn("pA");
      f.answer(take("GET"));
      await flushPromises();
      expect(w.text(), "the read's failure is said").toContain(f.want);
      expect(w.text(), "no claim that the project has no policy").not.toContain("no project policy");
      expect(has(w, "project-gate-source"), "no policy chip at all").toBe(false);
      const configure = w.get('[data-testid="project-gate-configure"]');
      expect(configure.attributes("disabled"), "Configure is disabled").toBeDefined();
      vm(w).openEditor();
      await flushPromises();
      expect(vm(w).editing, "the editor does not open").toBe(false);
      expect(apiMock.PUT, "nothing is saved").not.toHaveBeenCalled();
    });
  }

  it("a read that succeeds afterwards gives the chip and the button back", async () => {
    const w = await mountOn("pA");
    take("GET").resolve({ error: undefined, response: { status: 502 } });
    await flushPromises();
    vm(w).load();
    take("GET").resolve({ data: POLICY, response: { status: 200 } });
    await flushPromises();
    expect(w.get('[data-testid="project-gate-source"]').text()).toBe("project policy");
    expect(w.get('[data-testid="project-gate-configure"]').attributes("disabled")).toBeUndefined();
  });

  it("a 404 is no project policy: the chip says so and Configure opens a new policy", async () => {
    const w = await mountOn("pA");
    take("GET").resolve({ error: { error: "not found" }, response: { status: 404 } });
    await flushPromises();
    expect(w.get('[data-testid="project-gate-source"]').text()).toBe("no project policy");
    expect(w.get('[data-testid="project-gate-configure"]').attributes("disabled")).toBeUndefined();
    await w.get('[data-testid="project-gate-configure"]').trigger("click");
    expect(vm(w).editing).toBe(true);
  });
});
