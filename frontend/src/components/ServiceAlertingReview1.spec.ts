import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import ServiceAlerting from "@/components/ServiceAlerting.vue";

// iter-0223 review round 1, finding 7 (ServiceAlerting part): a change of project or service, and
// the unmount, move the panel's generation on, so a pending answer of the previous context (the
// declaration save, which also arms or disarms paging; the policy save; the policy list) changes
// nothing: no draft, no error, no busy flag, no emit, no follow-up read.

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
async function startPolicySave(v: VueWrapper): Promise<Pending> {
  await v.get('[data-testid="alerting-escalation-select"]').setValue("pol-p1");
  await v.get('[data-testid="alerting-escalation-save"]').trigger("click");
  await flushPromises();
  return take("PUT", POLICY, "s1");
}
const stateReadsAfter = (n: number) => calls.slice(n).filter((c) => c.method === "GET" && c.path === STATE);

describe("ServiceAlerting · review 1 finding 7: a declaration save of the previous context", () => {
  it("answered after a service change: no emit, no draft, no busy flag, no re-read for the old service", async () => {
    const v = await mountPanel();
    const save = await startSave(v);
    expect(vm(v).saving).toBe(true);

    await v.setProps({ serviceId: "s2", alerting: decl(3) });
    await flushPromises();
    expect(vm(v).saving, "the new service's form is not busy with the old one's save").toBe(false);
    const n = calls.length;

    save.resolve({ data: { ...decl(2), confirm_evaluations: 5 } });
    await flushPromises();
    expect(v.emitted("saved")).toBeUndefined();
    expect(vm(v).draft.confirm_evaluations).toBe(3);
    expect(stateReadsAfter(n)).toEqual([]);
  });

  it("refused after a project change: the error is not shown on the new project's service", async () => {
    const v = await mountPanel();
    const save = await startSave(v);
    await v.setProps({ projectId: "p2", serviceId: "s9", alerting: decl(4) });
    await flushPromises();
    save.resolve({ error: { error: "refused for s1" } });
    await flushPromises();
    expect(v.find('[data-testid="alerting-error"]').exists()).toBe(false);
    expect(vm(v).saving).toBe(false);
  });

  it("answered after unmount: no follow-up read is sent", async () => {
    const v = await mountPanel();
    const save = await startSave(v);
    v.unmount();
    w = null;
    const n = calls.length;
    save.resolve({ data: { ...decl(2), confirm_evaluations: 5 } });
    await flushPromises();
    expect(stateReadsAfter(n)).toEqual([]);
  });
});

describe("ServiceAlerting · review 1 finding 7: the escalation policy of the previous context", () => {
  it("a policy save answered after a service change emits nothing and leaves the new draft alone", async () => {
    const v = await mountPanel();
    const put = await startPolicySave(v);
    expect(vm(v).policySaving).toBe(true);

    await v.setProps({ serviceId: "s2", alerting: decl(3), escalationPolicyId: "" });
    await flushPromises();
    expect(vm(v).policySaving).toBe(false);
    expect(vm(v).policyDraft, "the new service's stored policy").toBe("");

    put.resolve({ data: { escalation_policy_id: "pol-p1" } });
    await flushPromises();
    expect(v.emitted("policy-saved")).toBeUndefined();
    expect(vm(v).policyDraft).toBe("");
  });

  it("a refused policy save answered after a service change shows no error", async () => {
    const v = await mountPanel();
    const put = await startPolicySave(v);
    await v.setProps({ serviceId: "s2", alerting: decl(3) });
    await flushPromises();
    put.resolve({ error: { error: "owner_not_in_project" } });
    await flushPromises();
    expect(v.find('[data-testid="alerting-escalation-error"]').exists()).toBe(false);
  });

  it("a project change reads the new project's policies, and the old project's late list never lands", async () => {
    heldPolicies = true;
    const v = await mountPanel();
    const listP1 = take("GET", POLICIES, "p1");

    await v.setProps({ projectId: "p2", serviceId: "s9", alerting: decl(3) });
    await flushPromises();
    const listP2 = take("GET", POLICIES, "p2");
    listP2.resolve({ data: [{ id: "pol-p2", name: "policy of p2", steps: [] }] });
    await flushPromises();
    listP1.resolve({ data: [{ id: "pol-p1", name: "policy of p1", steps: [] }] });
    await flushPromises();
    expect((vm(v).policies as Obj[]).map((p) => p.id)).toEqual(["pol-p2"]);
  });

  it("without a change of context a policy save still emits what the server stored", async () => {
    const v = await mountPanel();
    const put = await startPolicySave(v);
    put.resolve({ data: { escalation_policy_id: "pol-p1" } });
    await flushPromises();
    expect(v.emitted("policy-saved")).toEqual([["pol-p1"]]);
    expect(vm(v).policySaving).toBe(false);
  });
});
