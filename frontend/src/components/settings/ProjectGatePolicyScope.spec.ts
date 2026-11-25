import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ProjectGatePolicy from "@/components/settings/ProjectGatePolicy.vue";

// iter-0220: Settings → Project → Release gate across a switch of organization (which always changes
// the project) or of project. What is pinned: no answer, no error and no end of a flag from a request
// of a previous project changes the current one; on a switch the previous project's policy, open
// draft and base revision are dropped at once, so the next Save carries only the current project's.
// Every answer is a promise the test resolves by hand, in reverse order (the model is
// ProjectTelephonyPanelScope.spec.ts).

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  pid: string;
  body: unknown;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
function deferredCall(method: string) {
  return (_path: string, opts?: { params?: { path?: { projectID?: string } }; body?: unknown }) =>
    new Promise((resolve) => {
      pending.push({ method, pid: opts?.params?.path?.projectID ?? "", body: opts?.body, resolve });
    });
}
function take(method: string, pid: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.pid === pid);
  expect(i, `a pending ${method} for ${pid}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown) => ({ data, response: { status: 200 } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { status } });

const CLAUSES = { budget_exhausted: "block", budget_consumed: "warn", page_burn_firing: "block", ticket_burn_firing: "warn", service_incident_open: "warn" };
const policyOf = (revision: number, updatedBy: string) => ({
  schema_version: 1,
  window: "30d",
  clauses: CLAUSES,
  budget_consumed_percent: 90,
  max_seal_lag_seconds: 900,
  unknown_behavior: "warn",
  revision,
  updated_at: "2026-09-01T10:00:00Z",
  updated_by: updatedBy,
});
const A_POLICY = policyOf(7, "alice@example.com");
const B_POLICY = policyOf(2, "bob@example.com");

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.PUT.mockImplementation(deferredCall("PUT"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
});

const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const tid = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`);
async function mountOn(pid: string) {
  const w = mount(ProjectGatePolicy, { props: { projectId: pid, canManage: true } });
  await flushPromises();
  return w;
}

describe("ProjectGatePolicy · a project switch (iter-0220)", () => {
  it("switching drops A's policy and open draft at once, so B's Save sends B's revision and never A's", async () => {
    const w = await mountOn("pA");
    take("GET", "pA").resolve(ok(A_POLICY));
    await flushPromises();
    await tid(w, "project-gate-configure").trigger("click");
    expect(vm(w).editing).toBe(true);
    expect(vm(w).baseRevision).toBe(7);

    await w.setProps({ projectId: "pB" });
    expect(vm(w).policy, "no policy of A").toBeNull();
    expect(vm(w).editing, "A's draft is closed").toBe(false);
    expect(vm(w).baseRevision).toBeNull();
    expect(w.text()).not.toContain("alice@example.com");
    take("GET", "pB").resolve(ok(B_POLICY));
    await flushPromises();
    await tid(w, "project-gate-configure").trigger("click");
    await w.find("form").trigger("submit");
    await flushPromises();
    const putB = take("PUT", "pB");
    expect((putB.body as Obj).expected_revision).toBe(2);
  });

  it("A → B with answers in reverse order (B, then A): A's late policy or refusal never lands on B and A's end does not end B's loading", async () => {
    const w = await mountOn("pA");
    const readA = take("GET", "pA");
    await w.setProps({ projectId: "pB" });
    readA.resolve(fail(500, { error: "internal" }));
    await flushPromises();
    expect(vm(w).loading, "B is still loading").toBe(true);
    expect(vm(w).unavailable, "no failure of A on B").toBe("");

    take("GET", "pB").resolve(ok(B_POLICY));
    await flushPromises();
    expect(vm(w).policy.revision).toBe(2);
    expect(vm(w).loading).toBe(false);
  });

  it("A's late policy does not replace B's", async () => {
    const w = await mountOn("pA");
    const readA = take("GET", "pA");
    await w.setProps({ projectId: "pB" });
    take("GET", "pB").resolve(ok(B_POLICY));
    await flushPromises();
    readA.resolve(ok(A_POLICY));
    await flushPromises();
    expect(vm(w).policy.revision).toBe(2);
    expect(w.text()).not.toContain("alice@example.com");
  });

  it("a Save of A refused after the switch leaves no error or conflict on B and does not end B's Saving…", async () => {
    const w = await mountOn("pA");
    take("GET", "pA").resolve(ok(A_POLICY));
    await flushPromises();
    await tid(w, "project-gate-configure").trigger("click");
    await w.find("form").trigger("submit");
    await flushPromises();
    const putA = take("PUT", "pA");

    await w.setProps({ projectId: "pB" });
    take("GET", "pB").resolve(ok(B_POLICY));
    await flushPromises();
    await tid(w, "project-gate-configure").trigger("click");
    await w.find("form").trigger("submit");
    await flushPromises();
    const putB = take("PUT", "pB");

    putA.resolve(fail(409, { error: "revision_conflict" }));
    await flushPromises();
    expect(vm(w).error, "no error of A on B").toBe("");
    expect(vm(w).conflict).toBe(false);
    expect(vm(w).saving, "B's Save is still in flight").toBe(true);
    putB.resolve(ok({ revision: 3 }));
    await flushPromises();
    expect(vm(w).saving).toBe(false);
  });
});
