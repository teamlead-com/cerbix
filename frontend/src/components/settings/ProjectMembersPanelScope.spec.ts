import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ProjectMembersPanel from "@/components/settings/ProjectMembersPanel.vue";

// iter-0220: Settings → Project → Members across a switch of organization (which always changes the
// project) or of project. What is pinned: no answer, no error and no end of the loading flag from a
// request of a previous project changes the current one; on a switch the previous project's members,
// notes and invite draft are dropped at once, before the new answer; a role change, a removal or an
// invite sent for A that answers after the switch changes nothing of B — and never reports a change
// of the user's own membership for B. Every answer is a promise the test resolves by hand, in reverse
// order (the model is ProjectTelephonyPanelScope.spec.ts).

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ user: { id: "me" } }),
}));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) wsHolder.value = reactive({ init: () => Promise.resolve(), orgId: "oA", projectId: "pA", projectName: "alpha" });
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  path: string;
  pid: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: { projectID?: string } } }) =>
    new Promise((resolve, reject) => {
      pending.push({ method, path, pid: opts?.params?.path?.projectID ?? "", resolve, reject });
    });
}
function take(method: string, path: string, pid: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.pid === pid);
  expect(i, `a pending ${method} ${path} for ${pid}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const MEMBERS = "/api/v1/projects/{projectID}/members";
const MEMBER = "/api/v1/projects/{projectID}/members/{membershipID}";
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { ok: false, status } });

const member = (id: string, pid: string, user: string) => ({ id, user_id: user, org_id: "o", project_id: pid, role: "viewer", email: `${user}@example.com`, display_name: user });
const listOf = (pid: string, ...users: string[]) => ({ members: users.map((u, i) => member(`m-${pid}-${i}`, pid, u)), inherited: [] });

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  wsHolder.value = null;
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
  apiMock.PATCH.mockImplementation(deferredCall("PATCH"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
});

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const names = (w: VueWrapper) => (vm(w).members as Obj[]).map((m) => m.display_name);
async function mountPanel() {
  const w = mount(ProjectMembersPanel);
  await flushPromises();
  return w;
}
/** An organization switch: the workspace commits B's organization and B's project together. */
async function switchToB() {
  Object.assign(ws(), { orgId: "oB", projectId: "pB", projectName: "beta" });
  await flushPromises();
}

describe("ProjectMembersPanel · an organization switch (iter-0220)", () => {
  it("switching drops A's members, notes and invite draft at once, before B answers", async () => {
    const w = await mountPanel();
    take("GET", MEMBERS, "pA").resolve(ok(listOf("pA", "ada")));
    await flushPromises();
    vm(w).actionError = "refused for A";
    vm(w).showInvite = true;
    vm(w).invite.email = "for-a@example.com";
    vm(w).inviteError = "refused for A";
    await flushPromises();

    await switchToB();
    expect(vm(w).members).toEqual([]);
    expect(vm(w).actionError).toBe("");
    expect(vm(w).showInvite).toBe(false);
    expect(vm(w).invite.email).toBe("");
    expect(vm(w).inviteError).toBe("");
    expect(w.text()).not.toContain("ada@example.com");
    expect(vm(w).loading).toBe(true);
    take("GET", MEMBERS, "pB").resolve(ok(listOf("pB", "bob")));
    await flushPromises();
    expect(names(w)).toEqual(["bob"]);
  });

  it("A → B with answers in reverse order (B, then A): A's late list, refusal or failure never lands on B", async () => {
    const w = await mountPanel();
    const readA = take("GET", MEMBERS, "pA");
    await switchToB();
    take("GET", MEMBERS, "pB").resolve(ok(listOf("pB", "bob")));
    await flushPromises();
    readA.resolve(ok(listOf("pA", "ada")));
    await flushPromises();
    expect(names(w), "B's members stay").toEqual(["bob"]);

    // B → A → B: A's second read fails after B's has answered.
    Object.assign(ws(), { orgId: "oA", projectId: "pA" });
    await flushPromises();
    const readA2 = take("GET", MEMBERS, "pA");
    await switchToB();
    take("GET", MEMBERS, "pB").resolve(ok(listOf("pB", "bob")));
    await flushPromises();
    readA2.resolve(fail(403, { error: "forbidden" }));
    await flushPromises();
    expect(vm(w).error, "no refusal of A on B").toBe("");
    expect(names(w)).toEqual(["bob"]);
  });

  it("a previous project's load that ends first does not end the current one's loading", async () => {
    const w = await mountPanel();
    const readA = take("GET", MEMBERS, "pA");
    await switchToB();
    readA.reject(new Error("network"));
    await flushPromises();
    expect(vm(w).loading, "B is still loading").toBe(true);
    expect(vm(w).error, "no failure of A on B").toBe("");
    take("GET", MEMBERS, "pB").resolve(ok(listOf("pB", "bob")));
    await flushPromises();
    expect(vm(w).loading).toBe(false);
  });

  it("the user's own role change for A that answers after the switch reports no self-change for B", async () => {
    const w = await mountPanel();
    take("GET", MEMBERS, "pA").resolve(ok({ members: [member("m-me", "pA", "me")], inherited: [] }));
    await flushPromises();
    await w.get('[data-testid="project-member-role"]').setValue("editor");
    await flushPromises();
    const patchA = take("PATCH", MEMBER, "pA");

    await switchToB();
    take("GET", MEMBERS, "pB").resolve(ok(listOf("pB", "bob")));
    await flushPromises();
    patchA.resolve(ok({ ...member("m-me", "pA", "me"), role: "editor" }));
    await flushPromises();
    expect(w.emitted("self-changed"), "no self-change reported for B").toBeUndefined();
  });

  it("a removal refused for A after the switch leaves no note on B", async () => {
    const w = await mountPanel();
    take("GET", MEMBERS, "pA").resolve(ok(listOf("pA", "ada")));
    await flushPromises();
    await w.get('[data-testid="project-member-remove"]').trigger("click");
    await w.get('[data-testid="project-member-confirm-remove"]').trigger("click");
    await flushPromises();
    const delA = take("DELETE", MEMBER, "pA");

    await switchToB();
    take("GET", MEMBERS, "pB").resolve(ok(listOf("pB", "bob")));
    await flushPromises();
    delA.resolve(fail(403, { error: "refused for A" }));
    await flushPromises();
    expect(vm(w).actionError).toBe("");
    expect(w.text()).not.toContain("refused for A");
  });

  it("an invite sent for A that answers after the switch keeps B's own draft and Sending flag", async () => {
    const w = await mountPanel();
    take("GET", MEMBERS, "pA").resolve(ok(listOf("pA", "ada")));
    await flushPromises();
    vm(w).showInvite = true;
    vm(w).invite.email = "for-a@example.com";
    await flushPromises();
    void vm(w).sendInvite();
    await flushPromises();
    const inviteA = take("POST", MEMBERS, "pA");

    await switchToB();
    expect(vm(w).inviting).toBe(false);
    take("GET", MEMBERS, "pB").resolve(ok(listOf("pB", "bob")));
    await flushPromises();
    vm(w).showInvite = true;
    vm(w).invite.email = "for-b@example.com";
    void vm(w).sendInvite();
    await flushPromises();
    const inviteB = take("POST", MEMBERS, "pB");

    inviteA.resolve(fail(400, { error: "refused for A" }));
    await flushPromises();
    expect(vm(w).inviteError).toBe("");
    expect(vm(w).inviting, "B's invite is still in flight").toBe(true);
    expect(vm(w).invite.email).toBe("for-b@example.com");
    inviteB.resolve(fail(400, { error: "refused for B" }));
    await flushPromises();
    expect(vm(w).inviteError).toBe("refused for B");
    expect(vm(w).inviting).toBe(false);
  });
});
