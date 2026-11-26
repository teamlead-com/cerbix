import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import ServiceAlerting from "@/components/ServiceAlerting.vue";

// iter-0223 review round 2, finding 1: the panel's context generation moves ONLY at a change of
// project or service and at unmount. Two operations of the SAME context — the declaration save, the
// policy save and the policy list — must not invalidate each other: each ends its own busy flag and
// applies its own answer whichever starts or answers first, and a late policy list still lands after
// a save. A context change still drops all of them (ServiceAlertingReview1.spec.ts).

const apiMock = vi.hoisted(() => ({ PATCH: vi.fn(), GET: vi.fn(), PUT: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  path: string;
  params: Record<string, string>;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
let calls: { method: string; path: string; params: Record<string, string> }[] = [];
const STATE = "/api/v1/projects/{projectID}/services/{serviceID}/alerting/state";
const POLICIES = "/api/v1/projects/{projectID}/escalation-policies";
const ALERTING = "/api/v1/projects/{projectID}/services/{serviceID}/alerting";
const POLICY = "/api/v1/projects/{projectID}/services/{serviceID}/escalation-policy";

let heldPolicies = false;
function call(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const params = opts?.params?.path ?? {};
    calls.push({ method, path, params });
    if (method === "GET" && path === STATE) return Promise.resolve({ data: { live: { armed: true }, burn: { armed: true } } });
    if (method === "GET" && path === POLICIES && !heldPolicies) {
      return Promise.resolve({ data: [{ id: `pol-${params.projectID}`, name: `policy of ${params.projectID}`, steps: [] }] });
    }
    return new Promise((resolve) => pending.push({ method, path, params, resolve }));
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && (p.params.serviceID ?? p.params.projectID) === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}

const mapping = { degraded: "minor", down: "major", unknown: "none" };
const decl = (confirm: number) => ({
  owns_paging: true,
  page_on: ["down"],
  page_on_unknown: false,
  confirm_evaluations: confirm,
  renotify_seconds: 0,
  impact_by_state: { ...mapping },
});

const vm = (w: VueWrapper) => w.vm as unknown as Obj;
let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  calls = [];
  heldPolicies = false;
  apiMock.GET.mockImplementation(call("GET"));
  apiMock.PATCH.mockImplementation(call("PATCH"));
  apiMock.PUT.mockImplementation(call("PUT"));
});
afterEach(() => {
  w?.unmount();
  w = null;
});

async function mountPanel(): Promise<VueWrapper> {
  w = mount(ServiceAlerting, {
    props: {
      projectId: "p1",
      serviceId: "s1",
      canWrite: true,
      alerting: decl(2),
      state: null,
      managedBy: "",
      escalationPolicyId: "",
    },
  });
  await flushPromises();
  return w;
}
async function startSave(v: VueWrapper): Promise<Pending> {
  await v.get('[data-testid="alerting-confirm"]').setValue("5");
  await v.get('[data-testid="alerting-save"]').trigger("click");
  await flushPromises();
  return take("PATCH", ALERTING, "s1");
}
async function startPolicySave(v: VueWrapper, viaVm = false): Promise<Pending> {
  // With the list still held the select has no option to pick, so the draft is set directly.
  if (viaVm) vm(v).policyDraft = "pol-p1";
  else await v.get('[data-testid="alerting-escalation-select"]').setValue("pol-p1");
  await v.vm.$nextTick();
  await v.get('[data-testid="alerting-escalation-save"]').trigger("click");
  await flushPromises();
  return take("PUT", POLICY, "s1");
}
const stateReadsAfter = (n: number) => calls.slice(n).filter((c) => c.method === "GET" && c.path === STATE);

type Form = "declaration" | "policy";
const orders: { first: Form; answeredFirst: Form }[] = [
  { first: "declaration", answeredFirst: "declaration" },
  { first: "declaration", answeredFirst: "policy" },
  { first: "policy", answeredFirst: "policy" },
  { first: "policy", answeredFirst: "declaration" },
];

describe("ServiceAlerting · review 2 finding 1: two forms of the same service saved one during the other", () => {
  for (const { first, answeredFirst } of orders) {
    it(`${first} save started first, ${answeredFirst} answered first: each ends its own busy flag and applies its own answer`, async () => {
      const v = await mountPanel();
      const started: Record<Form, Pending> = {} as Record<Form, Pending>;
      if (first === "declaration") {
        started.declaration = await startSave(v);
        started.policy = await startPolicySave(v);
      } else {
        started.policy = await startPolicySave(v);
        started.declaration = await startSave(v);
      }
      expect(vm(v).saving).toBe(true);
      expect(vm(v).policySaving).toBe(true);

      const answer: Record<Form, () => void> = {
        declaration: () => started.declaration.resolve({ data: { ...decl(2), confirm_evaluations: 5 } }),
        policy: () => started.policy.resolve({ data: { escalation_policy_id: "pol-p1" } }),
      };
      const n = calls.length;
      answer[answeredFirst]();
      await flushPromises();
      answer[answeredFirst === "declaration" ? "policy" : "declaration"]();
      await flushPromises();

      expect(vm(v).saving, "the declaration form is not busy for ever").toBe(false);
      expect(vm(v).policySaving, "the policy form is not busy for ever").toBe(false);
      expect(v.emitted("saved"), "the declaration save applied its answer").toEqual([[{ ...decl(2), confirm_evaluations: 5 }]]);
      expect(v.emitted("policy-saved"), "the policy save applied its answer").toEqual([["pol-p1"]]);
      expect(vm(v).draft.confirm_evaluations).toBe(5);
      expect(vm(v).policyDraft).toBe("pol-p1");
      expect(stateReadsAfter(n).length, "the declaration save re-read coverage").toBe(1);
    });
  }

  it("a refusal of one form shows on that form while the other form's save still succeeds", async () => {
    const v = await mountPanel();
    const patch = await startSave(v);
    const put = await startPolicySave(v);
    patch.resolve({ error: { error: "confirm_evaluations out of range" } });
    await flushPromises();
    put.resolve({ data: { escalation_policy_id: "pol-p1" } });
    await flushPromises();
    expect(v.get('[data-testid="alerting-error"]').text()).toContain("confirm_evaluations out of range");
    expect(v.emitted("policy-saved")).toEqual([["pol-p1"]]);
    expect(vm(v).saving).toBe(false);
    expect(vm(v).policySaving).toBe(false);
  });
});

describe("ServiceAlerting · review 2 finding 1: the policy list is not dropped by a save", () => {
  for (const when of ["after the save answered", "while the save is still in flight"] as const) {
    it(`a late policy list answered ${when} (declaration save) still lands`, async () => {
      heldPolicies = true;
      const v = await mountPanel();
      const list = take("GET", POLICIES, "p1");
      const patch = await startSave(v);
      if (when === "after the save answered") {
        patch.resolve({ data: { ...decl(2), confirm_evaluations: 5 } });
        await flushPromises();
      }
      list.resolve({ data: [{ id: "pol-p1", name: "policy of p1", steps: [] }] });
      await flushPromises();
      if (when !== "after the save answered") {
        patch.resolve({ data: { ...decl(2), confirm_evaluations: 5 } });
        await flushPromises();
      }
      expect((vm(v).policies as Obj[]).map((p) => p.id)).toEqual(["pol-p1"]);
      expect(vm(v).saving).toBe(false);
      expect(v.emitted("saved")).toHaveLength(1);
    });

    it(`a late policy list answered ${when} (policy save) still lands`, async () => {
      heldPolicies = true;
      const v = await mountPanel();
      const list = take("GET", POLICIES, "p1");
      const put = await startPolicySave(v, true);
      if (when === "after the save answered") {
        put.resolve({ data: { escalation_policy_id: "pol-p1" } });
        await flushPromises();
      }
      list.resolve({ data: [{ id: "pol-p1", name: "policy of p1", steps: [] }] });
      await flushPromises();
      if (when !== "after the save answered") {
        put.resolve({ data: { escalation_policy_id: "pol-p1" } });
        await flushPromises();
      }
      expect((vm(v).policies as Obj[]).map((p) => p.id)).toEqual(["pol-p1"]);
      expect(vm(v).policySaving).toBe(false);
      expect(v.emitted("policy-saved")).toEqual([["pol-p1"]]);
    });
  }

  it("a failed late policy list still says so after a save happened meanwhile", async () => {
    heldPolicies = true;
    const v = await mountPanel();
    const list = take("GET", POLICIES, "p1");
    const patch = await startSave(v);
    patch.resolve({ data: { ...decl(2), confirm_evaluations: 5 } });
    await flushPromises();
    list.resolve({ error: { error: "boom" } });
    await flushPromises();
    expect(v.get('[data-testid="alerting-escalation-error"]').text()).toContain("could not load escalation policies");
  });
});

describe("ServiceAlerting · review 2 finding 1: a context change still drops every operation", () => {
  it("a declaration save, a policy save and the policy list all pending across a project change: none lands", async () => {
    heldPolicies = true;
    const v = await mountPanel();
    const list = take("GET", POLICIES, "p1");
    const patch = await startSave(v);
    const put = await startPolicySave(v, true);

    await v.setProps({ projectId: "p2", serviceId: "s9", alerting: decl(4), escalationPolicyId: "" });
    await flushPromises();
    expect(vm(v).saving).toBe(false);
    expect(vm(v).policySaving).toBe(false);
    const listP2 = take("GET", POLICIES, "p2");
    const n = calls.length;

    patch.resolve({ data: { ...decl(2), confirm_evaluations: 5 } });
    put.resolve({ data: { escalation_policy_id: "pol-p1" } });
    list.resolve({ data: [{ id: "pol-p1", name: "policy of p1", steps: [] }] });
    await flushPromises();
    expect(v.emitted("saved")).toBeUndefined();
    expect(v.emitted("policy-saved")).toBeUndefined();
    expect(vm(v).draft.confirm_evaluations).toBe(4);
    expect(vm(v).policyDraft).toBe("");
    expect(vm(v).policies).toEqual([]);
    expect(stateReadsAfter(n)).toEqual([]);

    listP2.resolve({ data: [{ id: "pol-p2", name: "policy of p2", steps: [] }] });
    await flushPromises();
    expect((vm(v).policies as Obj[]).map((p) => p.id)).toEqual(["pol-p2"]);
  });
});
