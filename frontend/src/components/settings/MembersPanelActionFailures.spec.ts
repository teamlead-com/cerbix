import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import MembersPanel from "@/components/settings/MembersPanel.vue";
import ProjectMembersPanel from "@/components/settings/ProjectMembersPanel.vue";

// iter-0232 (D-0297) item 9: a role change and a removal on the organization's and on a project's
// Members panel. Both had no `catch`, so a rejected request was an unhandled rejection that said
// nothing; and a removal checked only `res.error`, which the client leaves unset for a refusal with
// an EMPTY body — so such a refusal removed the row as if the member were gone. Now each says its
// failure in the panel's action line, a refusal with an empty body is a refusal, a failed removal
// keeps the row, and a failed role change reads the list again (the <select> back to what the server
// has) without clearing what it just said.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ isOrgAdmin: () => true, user: { id: "u-admin" } }),
}));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  const ws = reactive({ init: () => Promise.resolve(), orgId: "oA", orgName: "Acme", projectId: "pA", projectName: "alpha", projects: [{ id: "pA", name: "alpha", slug: "alpha" }] });
  return { useWorkspace: () => ws };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  path: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
function deferredCall(method: string) {
  return (path: string) =>
    new Promise((resolve, reject) => {
      pending.push({ method, path, resolve, reject });
    });
}
function take(method: string, path: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path);
  expect(i, `a pending ${method} ${path}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { ok: false, status } });
/** A non-2xx answer whose body was empty: the client then answers no `error` at all. */
const emptyFail = (status: number) => ({ data: undefined, error: undefined, response: { ok: false, status } });
const rejected = () => new TypeError("Failed to fetch");

type Answer = { name: string; answer: (p: Pending) => void; server?: string };
const FAILURES: Answer[] = [
  { name: "refused with the server's sentence", answer: (p) => p.resolve(fail(409, { error: "the last org admin cannot be changed" })), server: "the last org admin cannot be changed" },
  { name: "refused with an empty 502", answer: (p) => p.resolve(emptyFail(502)) },
  { name: "refused with an empty 403", answer: (p) => p.resolve(emptyFail(403)) },
  { name: "rejected (fetch threw)", answer: (p) => p.reject(rejected()) },
];

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  for (const m of ["GET", "POST", "PATCH", "DELETE"] as const) apiMock[m].mockImplementation(deferredCall(m));
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
let w: VueWrapper | null = null;
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});
const vm = (x: VueWrapper) => x.vm as unknown as Obj;

// ── The organization's panel ────────────────────────────────────────────────────────────────────
const ORG_MEMBERS = "/api/v1/organizations/{orgID}/members";
const ORG_MEMBER = "/api/v1/organizations/{orgID}/members/{membershipID}";
const ORG_AUDIT = "/api/v1/organizations/{orgID}/audit";
const ADA = { id: "m-ada", user_id: "u-ada", org_id: "oA", role: "viewer", email: "ada@example.com", display_name: "ada", kind: "human" };

async function mountOrgPanel(): Promise<VueWrapper> {
  w = mount(MembersPanel);
  await settle();
  take("GET", ORG_MEMBERS).resolve(ok([ADA]));
  await settle();
  take("GET", ORG_AUDIT).resolve(ok([]));
  await settle();
  return w;
}

describe("MembersPanel: a failed role change or removal is said and changes nothing (iter-0232 item 9)", () => {
  for (const f of FAILURES) {
    it(`a role change ${f.name}: the action line says so after the list is read again`, async () => {
      const v = await mountOrgPanel();
      void vm(v).changeRole(vm(v).members[0], "editor");
      f.answer(take("PATCH", ORG_MEMBER));
      await settle();
      // The re-read that puts the <select> back to what the server has.
      take("GET", ORG_MEMBERS).resolve(ok([ADA]));
      await settle();
      take("GET", ORG_AUDIT).resolve(ok([]));
      await settle();
      const want = f.server ?? "Could not change the role.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).actionError).toBe(want);
      expect(v.text()).toContain(want);
      expect(vm(v).members.map((m: Obj) => m.role), "the role is as the server has it").toEqual(["viewer"]);
    });

    it(`a removal ${f.name}: the action line says so and the member stays`, async () => {
      const v = await mountOrgPanel();
      void vm(v).removeMember(vm(v).members[0]);
      f.answer(take("DELETE", ORG_MEMBER));
      await settle();
      const want = f.server ?? "Could not remove the member.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).actionError).toBe(want);
      expect(v.text()).toContain(want);
      expect(vm(v).members.map((m: Obj) => m.id), "the member is still listed").toEqual(["m-ada"]);
    });
  }

  it("a removal answered 204 removes the member", async () => {
    const v = await mountOrgPanel();
    void vm(v).removeMember(vm(v).members[0]);
    take("DELETE", ORG_MEMBER).resolve({ data: undefined, error: undefined, response: { ok: true, status: 204 } });
    await settle();
    expect(vm(v).actionError).toBe("");
    expect(vm(v).members).toEqual([]);
  });
});

// ── A project's panel ───────────────────────────────────────────────────────────────────────────
const P_MEMBERS = "/api/v1/projects/{projectID}/members";
const P_MEMBER = "/api/v1/projects/{projectID}/members/{membershipID}";
const BOB = { id: "m-bob", user_id: "u-bob", org_id: "oA", project_id: "pA", role: "viewer", email: "bob@example.com", display_name: "bob" };

async function mountProjectPanel(): Promise<VueWrapper> {
  w = mount(ProjectMembersPanel);
  await settle();
  take("GET", P_MEMBERS).resolve(ok({ members: [BOB], inherited: [] }));
  await settle();
  return w;
}

describe("ProjectMembersPanel: a failed role change or removal is said and changes nothing (iter-0232 item 9)", () => {
  for (const f of FAILURES) {
    it(`a role change ${f.name}: the action line says so after the list is read again`, async () => {
      const v = await mountProjectPanel();
      void vm(v).changeRole(vm(v).members[0], "editor");
      f.answer(take("PATCH", P_MEMBER));
      await settle();
      take("GET", P_MEMBERS).resolve(ok({ members: [BOB], inherited: [] }));
      await settle();
      const want = f.server ?? "Could not change the role.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).actionError).toBe(want);
      expect(v.text()).toContain(want);
      expect(vm(v).members.map((m: Obj) => m.role), "the role is as the server has it").toEqual(["viewer"]);
    });

    it(`a removal ${f.name}: the action line says so and the member stays`, async () => {
      const v = await mountProjectPanel();
      void vm(v).removeMember(vm(v).members[0]);
      f.answer(take("DELETE", P_MEMBER));
      await settle();
      const want = f.server ?? "Could not remove the member.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).actionError).toBe(want);
      expect(v.text()).toContain(want);
      expect(vm(v).members.map((m: Obj) => m.id), "the member is still listed").toEqual(["m-bob"]);
    });
  }

  it("a removal answered 204 removes the member", async () => {
    const v = await mountProjectPanel();
    void vm(v).removeMember(vm(v).members[0]);
    take("DELETE", P_MEMBER).resolve({ data: undefined, error: undefined, response: { ok: true, status: 204 } });
    await settle();
    expect(vm(v).actionError).toBe("");
    expect(vm(v).members).toEqual([]);
  });
});
