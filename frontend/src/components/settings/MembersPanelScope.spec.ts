import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import MembersPanel from "@/components/settings/MembersPanel.vue";

// iter-0220: Settings → Members across an organization switch. What is pinned: no answer, no error
// and no end of the loading flag from a request of a previous organization changes the current one;
// on a switch the previous organization's members, audit rows, notes and invite draft are dropped
// at once, before the new answer; a role change, a removal or an invite sent for A that answers
// after the switch to B changes nothing of B. Every answer here is a promise the test resolves by
// hand, in the order the case needs (the model is ProjectTelephonyPanelScope.spec.ts).

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ isOrgAdmin: () => true, user: { id: "u-admin" } }),
}));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({ init: () => Promise.resolve(), orgId: "oA", orgName: "Acme", projects: [{ id: "pA", name: "alpha", slug: "alpha" }] });
      }
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

// ── Hand-resolved answers ───────────────────────────────────────────────────────────────────────
interface Pending {
  method: string;
  path: string;
  org: string;
  body: unknown;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: { orgID?: string } }; body?: unknown }) =>
    new Promise((resolve, reject) => {
      pending.push({ method, path, org: opts?.params?.path?.orgID ?? "", body: opts?.body, resolve, reject });
    });
}
/** The first request still waiting for `method path` of organization `org`, taken off the list. */
function take(method: string, path: string, org: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.org === org);
  expect(i, `a pending ${method} ${path} for ${org}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const MEMBERS = "/api/v1/organizations/{orgID}/members";
const MEMBER = "/api/v1/organizations/{orgID}/members/{membershipID}";
const AUDIT = "/api/v1/organizations/{orgID}/audit";
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { ok: false, status } });

const member = (id: string, org: string, name: string) => ({ id, user_id: `u-${id}`, org_id: org, role: "viewer", email: `${name}@example.com`, display_name: name, kind: "human" });
const A_MEMBERS = [member("m-a1", "oA", "ada")];
const B_MEMBERS = [member("m-b1", "oB", "bob")];
const auditOf = (org: string, who: string) => [{ id: `e-${org}`, org_id: org, action: "member.add", target: who, actor_name: who, via_token: false, created_at: new Date().toISOString() }];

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
const memberNames = (w: VueWrapper) => (vm(w).members as Obj[]).map((m) => m.display_name);

async function mountPanel(): Promise<VueWrapper> {
  const w = mount(MembersPanel);
  await flushPromises();
  return w;
}
/** Answers the members read and then the audit read of `org` that are waiting. */
async function answerLoad(org: string, list: unknown[], who: string) {
  take("GET", MEMBERS, org).resolve(ok(list));
  await flushPromises();
  take("GET", AUDIT, org).resolve(ok(auditOf(org, who)));
  await flushPromises();
}
async function switchTo(org: string) {
  ws().orgId = org;
  await flushPromises();
}

describe("MembersPanel · an organization switch (iter-0220)", () => {
  it("switching drops A's members, audit rows, notes and invite draft at once, before B answers", async () => {
    const w = await mountPanel();
    await answerLoad("oA", A_MEMBERS, "ada");
    expect(w.text()).toContain("ada@example.com");
    // A refused role change leaves a note; an invite draft is open with one of A's projects.
    vm(w).actionError = "Could not change the role.";
    vm(w).showInvite = true;
    vm(w).invite.email = "new@example.com";
    vm(w).invite.project_id = "pA";
    vm(w).inviteError = "Could not add the member.";
    vm(w).confirmRemoveId = "m-a1";
    await flushPromises();

    await switchTo("oB");
    expect(vm(w).members, "no member of A").toEqual([]);
    expect(vm(w).audit, "no audit row of A").toEqual([]);
    expect(vm(w).actionError).toBe("");
    expect(vm(w).confirmRemoveId).toBe("");
    expect(vm(w).showInvite).toBe(false);
    expect(vm(w).invite.email).toBe("");
    expect(vm(w).invite.project_id).toBe("");
    expect(vm(w).inviteError).toBe("");
    expect(w.text()).not.toContain("ada@example.com");
    expect(vm(w).loading, "B is loading").toBe(true);

    await answerLoad("oB", B_MEMBERS, "bob");
    expect(memberNames(w)).toEqual(["bob"]);
  });

  it("A → B with answers in reverse order (B, then A): A's late members never replace B's and no audit of A is read", async () => {
    const w = await mountPanel();
    // A's members read is still out when the user moves on to B.
    await switchTo("oB");
    await answerLoad("oB", B_MEMBERS, "bob");
    expect(memberNames(w)).toEqual(["bob"]);

    take("GET", MEMBERS, "oA").resolve(ok(A_MEMBERS));
    await flushPromises();
    expect(memberNames(w), "B's members stay").toEqual(["bob"]);
    expect(w.text()).not.toContain("ada@example.com");
    expect(pending.some((p) => p.path === AUDIT && p.org === "oA"), "no audit read of A after the switch").toBe(false);
    expect((vm(w).audit as Obj[]).map((e) => e.org_id)).toEqual(["oB"]);
    expect(vm(w).loading).toBe(false);
  });

  it("A's audit that answers after B's leaves B's audit rows", async () => {
    const w = await mountPanel();
    take("GET", MEMBERS, "oA").resolve(ok(A_MEMBERS));
    await flushPromises();
    // A's audit read is out when the user moves on.
    await switchTo("oB");
    await answerLoad("oB", B_MEMBERS, "bob");
    take("GET", AUDIT, "oA").resolve(ok(auditOf("oA", "ada")));
    await flushPromises();
    expect((vm(w).audit as Obj[]).map((e) => e.org_id)).toEqual(["oB"]);
    expect(memberNames(w)).toEqual(["bob"]);
  });

  it("a previous organization's load that ends first does not end the current one's loading", async () => {
    const w = await mountPanel();
    await switchTo("oB");
    // A answers while B's read is still out.
    take("GET", MEMBERS, "oA").resolve(ok(A_MEMBERS));
    await flushPromises();
    expect(vm(w).loading, "B is still loading").toBe(true);
    expect(memberNames(w)).toEqual([]);
    expect(w.text()).not.toContain("No members yet.");
    await answerLoad("oB", B_MEMBERS, "bob");
    expect(vm(w).loading).toBe(false);
    expect(memberNames(w)).toEqual(["bob"]);
  });

  it("a late error of A — a refusal or a network failure — does not appear on B", async () => {
    const w = await mountPanel();
    await switchTo("oB");
    await answerLoad("oB", B_MEMBERS, "bob");
    take("GET", MEMBERS, "oA").resolve(fail(403, { error: "forbidden" }));
    await flushPromises();
    expect(vm(w).error, "no refusal of A on B").toBe("");
    expect(w.text()).not.toContain("You need org-admin rights to view members.");
    expect(memberNames(w)).toEqual(["bob"]);

    // B → C → B: C's members read fails on the network after B's second read has answered.
    await switchTo("oC");
    await switchTo("oB");
    await answerLoad("oB", B_MEMBERS, "bob");
    take("GET", MEMBERS, "oC").reject(new Error("network"));
    await flushPromises();
    expect(vm(w).error).toBe("");
    expect(w.text()).not.toContain("Could not load members.");
    expect(memberNames(w)).toEqual(["bob"]);
  });

  it("a role change sent for A that is refused after the switch leaves no note on B and reads nothing again", async () => {
    const w = await mountPanel();
    await answerLoad("oA", A_MEMBERS, "ada");
    await w.get("tbody select").setValue("editor");
    await flushPromises();
    const patchA = take("PATCH", MEMBER, "oA");

    await switchTo("oB");
    await answerLoad("oB", B_MEMBERS, "bob");
    patchA.resolve(fail(403, { error: "forbidden for A" }));
    await flushPromises();
    expect(vm(w).actionError, "no note of A on B").toBe("");
    expect(w.text()).not.toContain("forbidden for A");
    expect(pending.filter((p) => p.path === MEMBERS), "no re-read triggered by A's answer").toEqual([]);
    expect(memberNames(w)).toEqual(["bob"]);
  });

  it("an invite sent for A that answers after the switch keeps B's own draft, flag and note", async () => {
    const w = await mountPanel();
    await answerLoad("oA", A_MEMBERS, "ada");
    vm(w).showInvite = true;
    vm(w).invite.email = "for-a@example.com";
    await flushPromises();
    void vm(w).sendInvite();
    await flushPromises();
    const inviteA = take("POST", MEMBERS, "oA");
    expect(vm(w).inviting).toBe(true);

    await switchTo("oB");
    expect(vm(w).inviting, "A's invite is not B's").toBe(false);
    await answerLoad("oB", B_MEMBERS, "bob");
    // The user starts an invite in B while A's is still out.
    vm(w).showInvite = true;
    vm(w).invite.email = "for-b@example.com";
    await flushPromises();

    inviteA.resolve(ok(member("m-a2", "oA", "for-a")));
    await flushPromises();
    expect(vm(w).invite.email, "B's draft stays").toBe("for-b@example.com");
    expect(vm(w).showInvite).toBe(true);
    expect(pending.filter((p) => p.path === MEMBERS), "no re-read triggered by A's answer").toEqual([]);
    expect(memberNames(w)).toEqual(["bob"]);
  });

  it("an invite sent for A that is refused after the switch leaves no note on B", async () => {
    const w = await mountPanel();
    await answerLoad("oA", A_MEMBERS, "ada");
    vm(w).showInvite = true;
    vm(w).invite.email = "for-a@example.com";
    await flushPromises();
    const sent = vm(w).sendInvite();
    await flushPromises();
    const inviteA = take("POST", MEMBERS, "oA");
    await switchTo("oB");
    await answerLoad("oB", B_MEMBERS, "bob");
    vm(w).showInvite = true;
    vm(w).invite.email = "for-b@example.com";
    void vm(w).sendInvite();
    await flushPromises();
    const inviteB = take("POST", MEMBERS, "oB");

    inviteA.resolve(fail(400, { error: "refused for A" }));
    await sent;
    await flushPromises();
    expect(vm(w).inviteError).toBe("");
    expect(vm(w).inviting, "B's invite is still in flight").toBe(true);
    inviteB.resolve(fail(400, { error: "refused for B" }));
    await flushPromises();
    expect(vm(w).inviteError).toBe("refused for B");
    expect(vm(w).inviting).toBe(false);
  });
});

// iter-0230 (D-0295) E: the audit read now says when it failed (the audit block's line); a failure of a
// read made for the organization just left is dropped as its answer is.
describe("MembersPanel · a failed audit read across an organization switch (iter-0230 E)", () => {
  it("A's audit read rejected after the switch to B shows nothing on B", async () => {
    const w = await mountPanel();
    take("GET", MEMBERS, "oA").resolve(ok(A_MEMBERS));
    await flushPromises();
    const auditA = take("GET", AUDIT, "oA");
    await switchTo("oB");
    await answerLoad("oB", B_MEMBERS, "bob");
    auditA.reject(new TypeError("Failed to fetch"));
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
    await flushPromises();
    expect(vm(w).auditError, "A's failure is not shown on B").toBe("");
    expect(w.text()).not.toContain("Could not load the audit log.");
    expect((vm(w).audit as Obj[]).map((e) => e.org_id)).toEqual(["oB"]);
  });

  it("A's audit read refused after the switch to B shows nothing on B", async () => {
    const w = await mountPanel();
    take("GET", MEMBERS, "oA").resolve(ok(A_MEMBERS));
    await flushPromises();
    const auditA = take("GET", AUDIT, "oA");
    await switchTo("oB");
    await answerLoad("oB", B_MEMBERS, "bob");
    auditA.resolve(fail(500, { error: "database unavailable" }));
    await flushPromises();
    expect(w.text()).not.toContain("Could not load the audit log.");
    expect((vm(w).audit as Obj[]).map((e) => e.org_id)).toEqual(["oB"]);
  });

  it("B's audit failure is cleared by the switch to C", async () => {
    const w = await mountPanel();
    await answerLoad("oA", A_MEMBERS, "ada");
    await switchTo("oB");
    take("GET", MEMBERS, "oB").resolve(ok(B_MEMBERS));
    await flushPromises();
    take("GET", AUDIT, "oB").resolve(fail(500, { error: "database unavailable" }));
    await flushPromises();
    expect(w.text()).toContain("Could not load the audit log.");
    await switchTo("oC");
    expect(w.text(), "dropped at once with B's rows").not.toContain("Could not load the audit log.");
  });
});
