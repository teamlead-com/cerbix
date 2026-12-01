import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Component } from "vue";

import AgentTokensPanel from "@/components/settings/AgentTokensPanel.vue";
import MembersPanel from "@/components/settings/MembersPanel.vue";
import ProjectMembersPanel from "@/components/settings/ProjectMembersPanel.vue";
import SecretsPanel from "@/components/settings/SecretsPanel.vue";
import UsersPanel from "@/components/settings/UsersPanel.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";

// iter-0230 (D-0295) E: the self-loading panels of the Settings tabs. Each already caught a rejected
// read; but a read REFUSED by the server said "you need … rights" whatever the refusal was — a 500
// included — and a refusal whose body was empty (the client then answers no `error`) was drawn as an
// empty list. Now only a 403 is about rights; any other failure is said with the sentence the panel
// already had for a rejected read, in the same error line; and the empty state is never shown in its
// place. The organization's audit log (MembersPanel) had no catch and drew a refused read as "No
// recorded changes yet."; it now says it could not be read in the audit block itself.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown = { error: "database unavailable" }) => ({ data: undefined, error, response: { ok: false, status } });
const emptyFail = (status: number) => ({ data: undefined, error: undefined, response: { ok: false, status } });

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}

/** The workspace's own reads answer; `read` answers the panel's. */
function answer(path: string, read: () => Promise<unknown>, extra: Record<string, () => Promise<unknown>> = {}) {
  apiMock.GET.mockImplementation(async (p: string) => {
    if (p === "/api/v1/organizations") return ok([{ id: "o1", slug: "acme", name: "Acme" }]);
    if (p === "/api/v1/organizations/{orgID}/projects") return ok([{ id: "p1", slug: "api", name: "API" }]);
    if (p === path) return read();
    if (extra[p]) return extra[p]();
    return ok([]);
  });
}

let w: VueWrapper | null = null;
beforeEach(() => {
  setActivePinia(createPinia());
  const ws = useWorkspace();
  ws.orgId = "o1";
  ws.projectId = "p1";
  const s = useSession();
  s.user = { id: "me", email: "me@example.com", is_global_admin: true } as never;
  s.memberships = [{ org_id: "o1", role: "org_admin" }] as never;
  for (const f of Object.values(apiMock)) f.mockReset();
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});

const PANELS: { name: string; panel: Component; path: string; failed: string; rights: string; empty: string }[] = [
  { name: "Users", panel: UsersPanel, path: "/api/v1/admin/users", failed: "Could not load users.", rights: "You need global-admin rights to view users.", empty: "No users yet." },
  {
    name: "Agent tokens",
    panel: AgentTokensPanel,
    path: "/api/v1/agent-tokens",
    failed: "Could not load agent tokens.",
    rights: "You need global-admin rights to manage agent tokens.",
    empty: "No agent tokens yet.",
  },
  {
    name: "Members",
    panel: MembersPanel,
    path: "/api/v1/organizations/{orgID}/members",
    failed: "Could not load members.",
    rights: "You need org-admin rights to view members.",
    empty: "No members yet.",
  },
  {
    name: "Project members",
    panel: ProjectMembersPanel,
    path: "/api/v1/projects/{projectID}/members",
    failed: "Could not load the project's members.",
    rights: "You need project-admin rights to manage this project's members.",
    empty: "No project members yet.",
  },
  {
    name: "Secrets",
    panel: SecretsPanel,
    path: "/api/v1/projects/{projectID}/secrets",
    failed: "Could not load the project's secrets.",
    rights: "You need access to this project to view its secrets.",
    empty: "No secrets yet.",
  },
];

describe("Settings panels: a refused list read is an error, and only a 403 is about rights (iter-0230 E)", () => {
  for (const p of PANELS) {
    const cases: { name: string; read: () => Promise<unknown>; want: string }[] = [
      { name: "refused with 500", read: async () => fail(500), want: p.failed },
      { name: "refused with an empty 502", read: async () => emptyFail(502), want: p.failed },
      { name: "rejected (fetch threw)", read: () => Promise.reject(new TypeError("Failed to fetch")), want: p.failed },
      { name: "refused with 403", read: async () => fail(403, { error: "forbidden" }), want: p.rights },
    ];
    for (const c of cases) {
      it(`${p.name}: the read ${c.name} says "${c.want}" and shows no empty list`, async () => {
        answer(p.path, c.read);
        w = mount(p.panel);
        await settle();
        expect(unhandled, "no unhandled rejection").toEqual([]);
        expect(w.text()).toContain(c.want);
        expect(w.text(), "no empty state in place of the error").not.toContain(p.empty);
      });
    }
  }
});

const AUDIT = "/api/v1/organizations/{orgID}/audit";
const MEMBERS = "/api/v1/organizations/{orgID}/members";
const ADA = { id: "m1", user_id: "u1", org_id: "o1", role: "viewer", email: "ada@example.com", display_name: "Ada", kind: "human" };
const entries = (n: number) =>
  Array.from({ length: n }, (_, i) => ({ id: `e${i}`, org_id: "o1", action: "member.add", target: `t${i}`, actor_name: "Ada", via_token: false, created_at: new Date().toISOString() }));

describe("MembersPanel: a failed audit read is said in the audit block, never as no changes (iter-0230 E)", () => {
  const failures: { name: string; read: () => Promise<unknown> }[] = [
    { name: "rejected (fetch threw)", read: () => Promise.reject(new TypeError("Failed to fetch")) },
    { name: "refused with 500", read: async () => fail(500) },
    { name: "refused with an empty 502", read: async () => emptyFail(502) },
  ];
  for (const f of failures) {
    it(`the audit read ${f.name}: the block says so, the members stay`, async () => {
      answer(AUDIT, f.read, { [MEMBERS]: async () => ok([ADA]) });
      w = mount(MembersPanel);
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w.get('[data-testid="audit-empty"]').text()).toBe("Could not load the audit log.");
      expect(w.text(), "no claim that nothing changed").not.toContain("No recorded changes yet.");
      expect(w.text(), "the members are shown").toContain("ada@example.com");
      expect(w.text(), "the members' error line says nothing").not.toContain("Could not load members.");
    });
  }

  it("a failed Show more says so in the block instead of keeping a window it could not read", async () => {
    let calls = 0;
    answer(AUDIT, async () => (++calls === 1 ? ok(entries(30)) : Promise.reject(new TypeError("Failed to fetch"))), { [MEMBERS]: async () => ok([ADA]) });
    w = mount(MembersPanel);
    await settle();
    expect(w.findAll('[data-testid="audit-row"]')).toHaveLength(30);
    await w.get('[data-testid="audit-more"]').trigger("click");
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(w.get('[data-testid="audit-empty"]').text()).toBe("Could not load the audit log.");
  });
});
