import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Component } from "vue";

import { api } from "@/api/client";
import AgentTokensPanel from "@/components/settings/AgentTokensPanel.vue";
import InstanceAuditPanel from "@/components/settings/InstanceAuditPanel.vue";
import MembersPanel from "@/components/settings/MembersPanel.vue";
import SecretsPanel from "@/components/settings/SecretsPanel.vue";
import UsersPanel from "@/components/settings/UsersPanel.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";

// iter-0230 (D-0295) round 2, the coordinator's regression (`make dev-test`, admin.spec.ts: "Invite
// member" detached for good). The Go API writes an EMPTY list as JSON `null` (a nil slice), which the
// client answers as `data === null`; only a 2xx with no body at all is `data === undefined`. A `null`
// list is the empty list — the panel's empty state, no error line, its add or invite control — while a
// body-less 2xx stays a refused read. These cases go through the real client (openapi-fetch) with real
// `Response`s, so the two answers are told apart exactly as in the browser.

const fetchHolder = vi.hoisted(() => ({ route: null as null | ((url: URL) => Response) }));
vi.mock("@/api/client", async () => {
  const createClient = (await vi.importActual<typeof import("openapi-fetch")>("openapi-fetch")).default;
  return {
    api: createClient({
      baseUrl: "http://cerbix.test",
      fetch: async (req: Request) => fetchHolder.route!(new URL(req.url)),
    }),
  };
});

const JSON_HEADERS = { "Content-Type": "application/json" };
const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200, headers: JSON_HEADERS });
/** What the Go API writes for an empty list: the JSON literal `null`. */
const jsonNull = () => new Response("null", { status: 200, headers: JSON_HEADERS });
/** A 2xx with no body at all. */
const bodiless = () => new Response(null, { status: 200, headers: { "Content-Length": "0" } });

const ADA = { id: "m1", user_id: "u1", org_id: "o1", role: "viewer", email: "ada@example.com", display_name: "Ada", kind: "human" };
/** The workspace's own reads answer; `answers` answer the panel's, by path; anything else is `[]`. */
function serve(answers: Record<string, () => Response>) {
  fetchHolder.route = (url) => {
    const p = url.pathname;
    if (answers[p]) return answers[p]();
    if (p === "/api/v1/organizations") return json([{ id: "o1", slug: "acme", name: "Acme" }]);
    if (p === "/api/v1/organizations/o1/projects") return json([{ id: "p1", slug: "api", name: "API" }]);
    return json([]);
  };
}

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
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
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
});
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const hasButton = (v: VueWrapper, text: string) => v.findAll("button").some((b) => norm(b.text()).includes(text));

describe("the mock is the client's: `null` and no body are two different answers", () => {
  it("a JSON null body is `data === null`; a body-less 2xx is `data === undefined`", async () => {
    serve({ "/api/v1/agent-tokens": jsonNull });
    const a = await api.GET("/api/v1/agent-tokens", {});
    expect(a.data).toBeNull();
    serve({ "/api/v1/agent-tokens": bodiless });
    const b = await api.GET("/api/v1/agent-tokens", {});
    expect(b.data).toBeUndefined();
    expect(b.error).toBeUndefined();
    expect(b.response.ok).toBe(true);
  });
});

const PANELS: { name: string; panel: Component; path: string; failed: string; empty: string; add?: string; extra?: Record<string, () => Response> }[] = [
  { name: "Users", panel: UsersPanel, path: "/api/v1/admin/users", failed: "Could not load users.", empty: "No users yet." },
  { name: "Agent tokens", panel: AgentTokensPanel, path: "/api/v1/agent-tokens", failed: "Could not load agent tokens.", empty: "No agent tokens yet.", add: "Issue token" },
  { name: "Members", panel: MembersPanel, path: "/api/v1/organizations/o1/members", failed: "Could not load members.", empty: "No members yet.", add: "Invite member" },
  { name: "Secrets", panel: SecretsPanel, path: "/api/v1/projects/p1/secrets", failed: "Could not load the project's secrets.", empty: "No secrets yet.", add: "Add secret" },
  {
    name: "Members' audit log",
    panel: MembersPanel,
    path: "/api/v1/organizations/o1/audit",
    failed: "Could not load the audit log.",
    empty: "No recorded changes yet.",
    add: "Invite member",
    extra: { "/api/v1/organizations/o1/members": () => json([ADA]) },
  },
  { name: "Instance audit", panel: InstanceAuditPanel, path: "/api/v1/admin/audit", failed: "Could not load the instance audit trail.", empty: "No instance-level actions recorded yet." },
];

describe("Settings panels: a list answered with JSON null is the empty list (iter-0230 round 2)", () => {
  for (const p of PANELS) {
    it(`${p.name}: a 200 with a null body shows "${p.empty}" and no error${p.add ? `, with "${p.add}"` : ""}`, async () => {
      serve({ ...p.extra, [p.path]: jsonNull });
      w = mount(p.panel);
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w.text(), "no error line").not.toContain(p.failed);
      expect(w.text()).toContain(p.empty);
      if (p.add) expect(hasButton(w, p.add), `the "${p.add}" control`).toBe(true);
    });

    it(`${p.name}: a 200 with no body at all is still a refused read`, async () => {
      serve({ ...p.extra, [p.path]: bodiless });
      w = mount(p.panel);
      await settle();
      expect(w.text()).toContain(p.failed);
      expect(w.text()).not.toContain(p.empty);
    });
  }
});
