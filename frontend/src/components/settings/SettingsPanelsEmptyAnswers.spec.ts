import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Component } from "vue";

import AgentTokensPanel from "@/components/settings/AgentTokensPanel.vue";
import InstanceAuditPanel from "@/components/settings/InstanceAuditPanel.vue";
import MembersPanel from "@/components/settings/MembersPanel.vue";
import ProjectGatePolicy from "@/components/settings/ProjectGatePolicy.vue";
import SecretsPanel from "@/components/settings/SecretsPanel.vue";
import UsersPanel from "@/components/settings/UsersPanel.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";

// iter-0230 (D-0295) round 2.
//
// P2-3: a 2xx answer WITHOUT a body is not a read. The self-loading Settings panels drew it as their
// empty state — "No users yet.", "No agent tokens yet.", "No members yet.", "No secrets yet.", "No
// recorded changes yet.", "No instance-level actions recorded yet." — and the project's release gate as
// "no project policy". Each now says it could not be loaded, with the sentence and in the line it
// already has for a rejected read.
//
// P3-3: the organization's audit log ("Show more") applies only its newest read: an older read that
// answers after a newer one — a refusal or a success — changes nothing.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
/** A 2xx answer with no body: the client gives neither `data` nor `error`. */
const emptyOk = () => ({ data: undefined, error: undefined, response: { ok: true, status: 200 } });

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}

/** The workspace's own reads answer; `read` answers the panel's. */
function answer(path: string, read: (opts?: unknown) => Promise<unknown>, extra: Record<string, (opts?: unknown) => Promise<unknown>> = {}) {
  apiMock.GET.mockImplementation(async (p: string, opts?: unknown) => {
    if (p === "/api/v1/organizations") return ok([{ id: "o1", slug: "acme", name: "Acme" }]);
    if (p === "/api/v1/organizations/{orgID}/projects") return ok([{ id: "p1", slug: "api", name: "API" }]);
    if (p === path) return read(opts);
    if (extra[p]) return extra[p](opts);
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

const PANELS: { name: string; panel: Component; path: string; failed: string; empty: string }[] = [
  { name: "Users", panel: UsersPanel, path: "/api/v1/admin/users", failed: "Could not load users.", empty: "No users yet." },
  { name: "Agent tokens", panel: AgentTokensPanel, path: "/api/v1/agent-tokens", failed: "Could not load agent tokens.", empty: "No agent tokens yet." },
  { name: "Members", panel: MembersPanel, path: "/api/v1/organizations/{orgID}/members", failed: "Could not load members.", empty: "No members yet." },
  { name: "Secrets", panel: SecretsPanel, path: "/api/v1/projects/{projectID}/secrets", failed: "Could not load the project's secrets.", empty: "No secrets yet." },
];

describe("Settings panels: a 2xx answer without a body is a refused read, never an empty list (iter-0230 round 2, P2-3)", () => {
  for (const p of PANELS) {
    it(`${p.name}: a 200 without a body says "${p.failed}" and shows no empty list`, async () => {
      answer(p.path, async () => emptyOk());
      w = mount(p.panel);
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w.text()).toContain(p.failed);
      expect(w.text(), "no empty state in place of the error").not.toContain(p.empty);
    });
  }

  it("MembersPanel: an audit read answered 200 without a body is said in the audit block", async () => {
    answer("/api/v1/organizations/{orgID}/audit", async () => emptyOk(), {
      "/api/v1/organizations/{orgID}/members": async () => ok([ADA]),
    });
    w = mount(MembersPanel);
    await settle();
    expect(w.get('[data-testid="audit-empty"]').text()).toBe("Could not load the audit log.");
    expect(w.text(), "the members are shown").toContain("ada@example.com");
  });

  it("InstanceAuditPanel: a 200 without a body is said in the error line, never as nothing recorded", async () => {
    apiMock.GET.mockImplementation(async () => emptyOk());
    w = mount(InstanceAuditPanel);
    await settle();
    expect(w.find('[data-testid="instance-audit-error"]').exists(), "the error line").toBe(true);
    expect(w.get('[data-testid="instance-audit-error"]').text()).toBe("Could not load the instance audit trail.");
    expect(w.text()).not.toContain("No instance-level actions recorded yet.");
  });

  it("ProjectGatePolicy: a 200 without a body says it could not be loaded, never that no default is configured", async () => {
    apiMock.GET.mockImplementation(async () => emptyOk());
    w = mount(ProjectGatePolicy, { props: { projectId: "p1", canManage: true } });
    await settle();
    expect(w.text()).toContain("Could not load the project gate policy.");
    expect(w.text(), "no claim that the project has no default").not.toContain("No project default is configured.");
  });
});

// ── P3-3: the organization's audit log applies only its newest read ─────────────────────────────
const AUDIT = "/api/v1/organizations/{orgID}/audit";
const MEMBERS = "/api/v1/organizations/{orgID}/members";
const ADA = { id: "m1", user_id: "u1", org_id: "o1", role: "viewer", email: "ada@example.com", display_name: "Ada", kind: "human" };
const entries = (n: number) =>
  Array.from({ length: n }, (_, i) => ({ id: `e${i}`, org_id: "o1", action: "member.add", target: `t${i}`, actor_name: "Ada", via_token: false, created_at: new Date().toISOString() }));

describe("MembersPanel: only the newest audit read is applied (iter-0230 round 2, P3-3)", () => {
  /** The first read (30 rows) answers at once; every later read waits for the test, by its limit. */
  function deferredAudit() {
    const held = new Map<number, { resolve: (v: unknown) => void; reject: (e: unknown) => void }>();
    answer(
      AUDIT,
      (opts) => {
        const limit = (opts as { params: { query: { limit: number } } }).params.query.limit;
        if (limit === 30) return Promise.resolve(ok(entries(30)));
        return new Promise((resolve, reject) => held.set(limit, { resolve, reject }));
      },
      { [MEMBERS]: async () => ok([ADA]) },
    );
    return held;
  }
  /** Two "Show more" clicks before the first answers: 30 → 100, then 100 → 500. */
  async function twoClicks(v: VueWrapper) {
    const more = v.get('[data-testid="audit-more"]').element as HTMLButtonElement;
    more.click();
    more.click();
    await flushPromises();
  }
  const rows = (v: VueWrapper) => v.findAll('[data-testid="audit-row"]').length;

  it("the first click's read refused after the second click's read answered changes nothing", async () => {
    const held = deferredAudit();
    w = mount(MembersPanel);
    await settle();
    expect(rows(w)).toBe(30);
    await twoClicks(w);
    expect([...held.keys()], "two reads in flight").toEqual([100, 500]);
    held.get(500)!.resolve(ok(entries(120)));
    await settle();
    expect(rows(w)).toBe(120);
    held.get(100)!.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(w.text(), "the older failure is not said over the newer answer").not.toContain("Could not load the audit log.");
    expect(rows(w), "the newer window stays").toBe(120);
  });

  it("the first click's read answering after the second click's read answered changes nothing", async () => {
    const held = deferredAudit();
    w = mount(MembersPanel);
    await settle();
    await twoClicks(w);
    held.get(500)!.resolve(ok(entries(120)));
    await settle();
    held.get(100)!.resolve(ok(entries(100)));
    await settle();
    expect(rows(w), "the older, narrower window does not replace the newer one").toBe(120);
  });
});
