import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import EscalationView from "@/views/EscalationView.vue";

// iter-0223: On-call & escalation across a project or organization switch. Policies, schedules, their
// overrides, the channels they target and the monitors that use them all belong to ONE project. What is
// pinned: on a switch the previous project's lists, composers, confirmations and messages are dropped at
// once and the new project is read; no answer, error or `finally` of a request sent for the previous
// project (a read, a saved policy or schedule, a delete, a vacation cover) changes the current one; a
// failed read ends the loading; with no project nothing is requested. Answers are resolved by hand.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsHolder.value }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  path: string;
  key: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const CHANNELS = "/api/v1/projects/{projectID}/notification-channels";
const POLICIES = "/api/v1/projects/{projectID}/escalation-policies";
const SCHEDULES = "/api/v1/projects/{projectID}/oncall-schedules";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const OVERRIDES = "/api/v1/oncall-schedules/{scheduleID}/overrides";
const CURRENT = "/api/v1/oncall-schedules/{scheduleID}/current";
const POLICY = "/api/v1/escalation-policies/{policyID}";
const SCHEDULE = "/api/v1/oncall-schedules/{scheduleID}";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.projectID ?? p.scheduleID ?? p.policyID ?? p.overrideID ?? "", resolve, reject });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const count = (method: string, path: string, key: string) => pending.filter((p) => p.method === method && p.path === path && p.key === key).length;
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { ok: false, status } });

const channel = (id: string, name: string) => ({ id, name });
const policy = (id: string, name: string, ch: string) => ({ id, name, repeat_last: false, steps: [{ after_seconds: 0, targets: [{ type: "channel", id: ch }] }] });
const schedule = (id: string, name: string, ch: string) => ({ id, name, shift_seconds: 604800, anchor_at: "2026-03-01T00:00:00Z", participants: [ch] });

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const names = (list: Obj[]) => list.map((x) => x.name);
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const button = (w: VueWrapper, text: string) => w.findAll("button").find((b) => norm(b.text()) === text)!;

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  wsHolder.value = reactive({ init: () => Promise.resolve(), orgId: "oA", projectId: "pA", orgName: "Acme", projectName: "alpha" });
  for (const m of ["GET", "POST", "PUT", "PATCH", "DELETE"] as const) apiMock[m].mockImplementation(deferredCall(m));
});
afterEach(() => {
  w?.unmount();
  w = null;
});

async function mountView(): Promise<VueWrapper> {
  w = mount(EscalationView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
/** Answers one project's whole read: lists, then each schedule's overrides and current on-call. */
async function answer(pid: string, tag: string, opts: { override?: boolean } = {}) {
  take("GET", CHANNELS, pid).resolve(ok([channel(`ch-${tag}`, `${tag}-pager`)]));
  take("GET", POLICIES, pid).resolve(ok([policy(`pol-${tag}`, `${tag}-policy`, `ch-${tag}`)]));
  take("GET", SCHEDULES, pid).resolve(ok([schedule(`sch-${tag}`, `${tag}-rotation`, `ch-${tag}`)]));
  take("GET", MONITORS, pid).resolve(ok([{ id: `m-${tag}`, name: `${tag}-http`, escalation_policy_id: `pol-${tag}` }]));
  await flushPromises();
  take("GET", OVERRIDES, `sch-${tag}`).resolve(
    ok(opts.override ? [{ id: `ov-${tag}`, channel_id: `ch-${tag}`, starts_at: "2026-03-01T00:00:00Z", ends_at: "2026-03-02T00:00:00Z" }] : []),
  );
  take("GET", CURRENT, `sch-${tag}`).resolve(ok({ channel_id: `ch-${tag}` }));
  await flushPromises();
}
/** The workspace commits organization B with its own project, as `selectOrg` does: the project
 * first emptied, then the organization and its project published in one patch. */
async function switchToB() {
  ws().projectId = "";
  await flushPromises();
  Object.assign(ws(), { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta" });
  await flushPromises();
}

describe("EscalationView · a switch drops the previous project at once (iter-0223)", () => {
  it("A's policies, schedules, channels, composers, confirmations and messages go before B answers, and B is read", async () => {
    const v = await mountView();
    await answer("pA", "a", { override: true });
    expect(names(vm(v).policies)).toEqual(["a-policy"]);
    expect(v.text()).toContain("a-rotation");
    vm(v).startEditPolicy(vm(v).policies[0]);
    vm(v).policyError = "policy refused for A";
    vm(v).startEditSchedule(vm(v).schedules[0]);
    vm(v).scheduleError = "schedule refused for A";
    vm(v).confirmDeletePolicyId = "pol-a";
    vm(v).confirmDeleteScheduleId = "sch-a";
    vm(v).ovDraft("sch-a").channel_id = "ch-a";
    vm(v).error = "something about A";
    await flushPromises();

    await switchToB();
    expect(vm(v).policies).toEqual([]);
    expect(vm(v).schedules).toEqual([]);
    expect(vm(v).channels).toEqual([]);
    expect(vm(v).projectMonitors).toEqual([]);
    expect(vm(v).overrides).toEqual({});
    expect(vm(v).onCallNow).toEqual({});
    expect(Object.keys(vm(v).ovForm)).toEqual([]);
    expect(vm(v).editingPolicyId).toBe("");
    expect(vm(v).policyForm.name).toBe("");
    expect(vm(v).policyError).toBe("");
    expect(vm(v).editingScheduleId).toBe("");
    expect(vm(v).scheduleForm.name).toBe("");
    expect(vm(v).scheduleForm.participants).toEqual([]);
    expect(vm(v).scheduleError).toBe("");
    expect(vm(v).confirmDeletePolicyId).toBe("");
    expect(vm(v).confirmDeleteScheduleId).toBe("");
    expect(vm(v).error).toBe("");
    expect(v.text()).not.toContain("a-policy");
    expect(v.text()).not.toContain("a-rotation");
    expect(vm(v).loading).toBe(true);

    await answer("pB", "b");
    expect(vm(v).loading).toBe(false);
    expect(names(vm(v).policies)).toEqual(["b-policy"]);
    expect(v.text()).toContain("b-rotation");
  });

  it("a project switch inside the organization reads the new project", async () => {
    const v = await mountView();
    await answer("pA", "a");
    ws().projectId = "pA2";
    await flushPromises();
    expect(vm(v).policies).toEqual([]);
    await answer("pA2", "a2");
    expect(names(vm(v).policies)).toEqual(["a2-policy"]);
  });
});

describe("EscalationView · late answers of the previous project (iter-0223)", () => {
  it("A → B with answers in reverse order (B, then A): A's lists never land on B", async () => {
    const v = await mountView();
    const a = [CHANNELS, POLICIES, SCHEDULES, MONITORS].map((p) => take("GET", p, "pA"));
    await switchToB();
    await answer("pB", "b");
    a[0].resolve(ok([channel("ch-a", "a-pager")]));
    a[1].resolve(ok([policy("pol-a", "a-policy", "ch-a")]));
    a[2].resolve(ok([schedule("sch-a", "a-rotation", "ch-a")]));
    a[3].resolve(ok([]));
    await flushPromises();
    expect(names(vm(v).policies)).toEqual(["b-policy"]);
    expect(names(vm(v).schedules)).toEqual(["b-rotation"]);
    expect(names(vm(v).channels)).toEqual(["b-pager"]);
    expect(count("GET", OVERRIDES, "sch-a"), "no override read for A's schedule").toBe(0);
    expect(vm(v).loading).toBe(false);
  });

  it("A's schedule overrides and on-call answer after the switch and never land on B", async () => {
    const v = await mountView();
    take("GET", CHANNELS, "pA").resolve(ok([channel("ch-a", "a-pager")]));
    take("GET", POLICIES, "pA").resolve(ok([]));
    take("GET", SCHEDULES, "pA").resolve(ok([schedule("sch-a", "a-rotation", "ch-a")]));
    take("GET", MONITORS, "pA").resolve(ok([]));
    await flushPromises();
    const ovA = take("GET", OVERRIDES, "sch-a");
    const curA = take("GET", CURRENT, "sch-a");
    await switchToB();
    await answer("pB", "b");
    ovA.resolve(ok([{ id: "ov-a", channel_id: "ch-a", starts_at: "2026-03-01T00:00:00Z", ends_at: "2026-03-02T00:00:00Z" }]));
    curA.resolve(ok({ channel_id: "ch-a" }));
    await flushPromises();
    expect(Object.keys(vm(v).overrides)).toEqual(["sch-b"]);
    expect(Object.keys(vm(v).onCallNow)).toEqual(["sch-b"]);
  });

  it("a previous project's load that ends first does not end the current one's loading", async () => {
    const v = await mountView();
    const a = [CHANNELS, POLICIES, SCHEDULES, MONITORS].map((p) => take("GET", p, "pA"));
    await switchToB();
    for (const p of a) p.resolve(ok([]));
    await flushPromises();
    expect(vm(v).loading, "B is still loading").toBe(true);
    expect(v.text()).toContain("Loading…");
    await answer("pB", "b");
    expect(vm(v).loading).toBe(false);
  });

  it("a previous project's failed load shows no error on B and does not end B's loading", async () => {
    const v = await mountView();
    const a = [CHANNELS, POLICIES, SCHEDULES, MONITORS].map((p) => take("GET", p, "pA"));
    await switchToB();
    a[0].reject(new Error("network down"));
    await flushPromises();
    expect(vm(v).error).toBe("");
    expect(vm(v).loading).toBe(true);
    await answer("pB", "b");
    expect(vm(v).loading).toBe(false);
    expect(vm(v).error).toBe("");
  });

  it("a failed load of the current project ends the loading and says so", async () => {
    const v = await mountView();
    take("GET", CHANNELS, "pA").reject(new Error("network down"));
    for (const p of [POLICIES, SCHEDULES, MONITORS]) take("GET", p, "pA").resolve(ok([]));
    await flushPromises();
    expect(vm(v).loading).toBe(false);
    expect(vm(v).error).not.toBe("");
  });

  it("with no project selected nothing is requested and the empty state is shown", async () => {
    ws().projectId = "";
    const v = await mountView();
    expect(apiMock.GET).not.toHaveBeenCalled();
    expect(vm(v).loading).toBe(false);
    expect(v.text()).toContain("No policies yet.");
    expect(v.text()).toContain("No schedules yet.");
  });
});

describe("EscalationView · mutations started for A (iter-0223)", () => {
  async function fillPolicy(v: VueWrapper, name: string) {
    await v.get('input[placeholder="Policy name (e.g. payments on-call)"]').setValue(name);
    await button(v, "+ target").trigger("click");
    await flushPromises();
  }

  it("a policy created for A that is refused after the switch shows no error on B and keeps B's draft", async () => {
    const v = await mountView();
    await answer("pA", "a");
    await fillPolicy(v, "alpha ladder");
    await v.findAll("form")[0].trigger("submit");
    await flushPromises();
    const postA = take("POST", POLICIES, "pA");
    expect(vm(v).savingPolicy).toBe(true);

    await switchToB();
    expect(vm(v).savingPolicy).toBe(false);
    await answer("pB", "b");
    await v.get('input[placeholder="Policy name (e.g. payments on-call)"]').setValue("beta draft");
    postA.resolve(fail(400, { error: "refused for A" }));
    await flushPromises();
    expect(vm(v).policyError).toBe("");
    expect(v.text()).not.toContain("refused for A");
    expect(vm(v).policyForm.name).toBe("beta draft");
  });

  it("a policy created for A that succeeds after the switch neither resets B's draft nor re-reads", async () => {
    const v = await mountView();
    await answer("pA", "a");
    await fillPolicy(v, "alpha ladder");
    await v.findAll("form")[0].trigger("submit");
    await flushPromises();
    const postA = take("POST", POLICIES, "pA");
    await switchToB();
    await answer("pB", "b");
    await v.get('input[placeholder="Policy name (e.g. payments on-call)"]').setValue("beta draft");
    postA.resolve(ok({ id: "pol-new" }));
    await flushPromises();
    expect(vm(v).policyForm.name).toBe("beta draft");
    expect(count("GET", POLICIES, "pB"), "no extra read").toBe(0);
    expect(vm(v).loading).toBe(false);
  });

  it("an edit of A's policy that answers after the switch does not end B's Saving…", async () => {
    const v = await mountView();
    await answer("pA", "a");
    vm(v).startEditPolicy(vm(v).policies[0]);
    await flushPromises();
    await v.findAll("form")[0].trigger("submit");
    await flushPromises();
    const putA = take("PUT", POLICY, "pol-a");
    await switchToB();
    await answer("pB", "b");
    await fillPolicy(v, "beta ladder");
    await v.findAll("form")[0].trigger("submit");
    await flushPromises();
    expect(vm(v).savingPolicy).toBe(true);
    putA.resolve(ok({}));
    await flushPromises();
    expect(vm(v).savingPolicy, "B's create still owns Saving…").toBe(true);
    expect(vm(v).policyForm.name).toBe("beta ladder");
  });

  it("a schedule created for A that is refused after the switch shows no error on B", async () => {
    const v = await mountView();
    await answer("pA", "a");
    await v.get('input[placeholder="Schedule name (e.g. primary rotation)"]').setValue("alpha rotation");
    await v.findAll("form")[1].find('input[type="checkbox"]').setValue(true);
    await v.findAll("form")[1].trigger("submit");
    await flushPromises();
    const postA = take("POST", SCHEDULES, "pA");
    await switchToB();
    await answer("pB", "b");
    postA.resolve(fail(400, { error: "schedule refused for A" }));
    await flushPromises();
    expect(vm(v).scheduleError).toBe("");
    expect(vm(v).savingSchedule).toBe(false);
  });

  it("a delete of A's policy that answers after the switch does not close B's confirmation or re-read", async () => {
    const v = await mountView();
    await answer("pA", "a");
    vm(v).confirmDeletePolicyId = "pol-a";
    await flushPromises();
    await button(v, "Confirm delete").trigger("click");
    await flushPromises();
    const delA = take("DELETE", POLICY, "pol-a");
    await switchToB();
    await answer("pB", "b");
    vm(v).confirmDeletePolicyId = "pol-b";
    await flushPromises();
    delA.resolve(ok(undefined));
    await flushPromises();
    expect(vm(v).confirmDeletePolicyId).toBe("pol-b");
    expect(count("GET", POLICIES, "pB")).toBe(0);
  });

  it("a delete of A's schedule that answers after the switch does not close B's confirmation", async () => {
    const v = await mountView();
    await answer("pA", "a");
    vm(v).confirmDeleteScheduleId = "sch-a";
    await flushPromises();
    await button(v, "Confirm delete").trigger("click");
    await flushPromises();
    const delA = take("DELETE", SCHEDULE, "sch-a");
    await switchToB();
    await answer("pB", "b");
    vm(v).confirmDeleteScheduleId = "sch-b";
    await flushPromises();
    delA.resolve(ok(undefined));
    await flushPromises();
    expect(vm(v).confirmDeleteScheduleId).toBe("sch-b");
  });

  it("a vacation cover added on A's schedule that answers after the switch does not re-read or touch B", async () => {
    const v = await mountView();
    await answer("pA", "a");
    Object.assign(vm(v).ovDraft("sch-a"), { channel_id: "ch-a", starts_at: "2026-03-01T09:00", ends_at: "2026-03-02T09:00" });
    void vm(v).addOverride("sch-a");
    await flushPromises();
    const postA = take("POST", OVERRIDES, "sch-a");
    await switchToB();
    await answer("pB", "b");
    Object.assign(vm(v).ovDraft("sch-b"), { channel_id: "ch-b" });
    postA.resolve(ok({ id: "ov-a" }));
    await flushPromises();
    expect(count("GET", POLICIES, "pB"), "no extra read").toBe(0);
    expect(vm(v).loading).toBe(false);
    expect(Object.keys(vm(v).ovForm)).toEqual(["sch-b"]);
    expect(vm(v).ovForm["sch-b"].channel_id).toBe("ch-b");
  });

  it("a vacation cover removed on A's schedule that answers after the switch does not re-read", async () => {
    const v = await mountView();
    await answer("pA", "a", { override: true });
    void vm(v).deleteOverride("ov-a");
    await flushPromises();
    const delA = take("DELETE", "/api/v1/oncall-overrides/{overrideID}", "ov-a");
    await switchToB();
    await answer("pB", "b");
    delA.resolve(ok(undefined));
    await flushPromises();
    expect(count("GET", POLICIES, "pB"), "no extra read").toBe(0);
    expect(vm(v).loading).toBe(false);
  });
});
