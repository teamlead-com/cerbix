import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ProjectGatePolicy from "@/components/settings/ProjectGatePolicy.vue";

// iter-0220 review: Settings → Project → Release gate with no project, and requests that throw.
// What is pinned: with an empty project id the panel sends nothing and shows an empty state (never
// "Loading policy…" for ever, never a Configure button); a read, a Save or a Delete that throws
// always ends its flag and says so. Answers are promises the test settles by hand (the model is
// ProjectGatePolicyScope.spec.ts).

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  pid: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
function deferredCall(method: string) {
  return (_path: string, opts?: { params?: { path?: { projectID?: string } } }) =>
    new Promise((resolve, reject) => {
      pending.push({ method, pid: opts?.params?.path?.projectID ?? "", resolve, reject });
    });
}
function take(method: string, pid: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.pid === pid);
  expect(i, `a pending ${method} for ${pid}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown) => ({ data, response: { status: 200 } });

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

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.PUT.mockImplementation(deferredCall("PUT"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
  vi.spyOn(window, "confirm").mockReturnValue(true);
});

const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
async function mountOn(pid: string) {
  const w = mount(ProjectGatePolicy, { props: { projectId: pid, canManage: true } });
  await flushPromises();
  return w;
}

describe("ProjectGatePolicy · no project (iter-0220 review)", () => {
  it("with no project it sends no request and shows the empty state, not Loading policy… or a Configure button", async () => {
    const w = await mountOn("");
    expect(apiMock.GET, "nothing is read for an empty project id").not.toHaveBeenCalled();
    expect(vm(w).loading).toBe(false);
    expect(w.text()).not.toContain("Loading policy…");
    expect(has(w, "project-gate-no-project")).toBe(true);
    expect(has(w, "project-gate-configure"), "nothing to configure without a project").toBe(false);
  });

  it("a switch to no project while A's read is out: no request for the empty id, and A's late answer leaves the empty state", async () => {
    const w = await mountOn("pA");
    const readA = take("GET", "pA");
    await w.setProps({ projectId: "" });
    expect(apiMock.GET, "only A was ever read").toHaveBeenCalledTimes(1);
    readA.resolve(ok(POLICY));
    await flushPromises();
    expect(vm(w).policy).toBeNull();
    expect(vm(w).loading).toBe(false);
    expect(has(w, "project-gate-no-project")).toBe(true);
    expect(w.text()).not.toContain("alice@example.com");
  });
});

describe("ProjectGatePolicy · requests that throw (iter-0220 review)", () => {
  it("a read that throws ends Loading policy… and says the policy could not be loaded", async () => {
    const w = await mountOn("pA");
    take("GET", "pA").reject(new TypeError("Failed to fetch"));
    await flushPromises();
    expect(vm(w).loading, "never stuck on Loading policy…").toBe(false);
    expect(w.text()).toContain("Could not load the project gate policy.");
  });

  it("a Save that throws ends Saving… and says the policy could not be saved", async () => {
    const w = await mountOn("pA");
    take("GET", "pA").resolve(ok(POLICY));
    await flushPromises();
    await w.get('[data-testid="project-gate-configure"]').trigger("click");
    await w.find("form").trigger("submit");
    await flushPromises();
    expect(vm(w).saving).toBe(true);
    take("PUT", "pA").reject(new TypeError("Failed to fetch"));
    await flushPromises();
    expect(vm(w).saving, "never stuck on Saving…").toBe(false);
    expect(vm(w).editing, "the draft stays open to try again").toBe(true);
    expect(w.text()).toContain("Could not save the project gate policy.");
  });

  it("a Delete that throws ends Deleting… and says the policy could not be deleted", async () => {
    const w = await mountOn("pA");
    take("GET", "pA").resolve(ok(POLICY));
    await flushPromises();
    await w.findAll("button").find((b) => b.text() === "Delete project policy")!.trigger("click");
    await flushPromises();
    expect(vm(w).deleting).toBe(true);
    take("DELETE", "pA").reject(new TypeError("Failed to fetch"));
    await flushPromises();
    expect(vm(w).deleting, "never stuck on Deleting…").toBe(false);
    expect(w.text()).toContain("Could not delete the project gate policy.");
  });
});
