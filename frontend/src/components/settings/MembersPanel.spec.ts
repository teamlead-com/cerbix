import { flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import MembersPanel from "@/components/settings/MembersPanel.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";

// iter-0155 extracted the audit row into AuditRows so the instance trail and this org trail share ONE
// grammar. That refactor had no regression guard at all — this is it, written when the gap was noticed
// rather than after it cost something. What it pins is the org panel's own contract through the shared
// component: it reads the ORG endpoint, renders its own vocabulary, and marks a removal as destructive.
const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const audit = [
  { id: "e1", org_id: "o1", action: "member.add", target: "viewer", actor_name: "Ada", via_token: false, created_at: new Date().toISOString() },
  { id: "e2", org_id: "o1", action: "member.remove", target: "user x", actor_name: "", actor_email: "", via_token: false, created_at: new Date().toISOString() },
];

beforeEach(() => {
  setActivePinia(createPinia());
  const ws = useWorkspace();
  ws.orgId = "o1";
  ws.projectId = "p1";
  // isOrgAdmin reads the store's own memberships list and wants the ORG-level role, not a project one.
  const s = useSession();
  s.memberships = [{ org_id: "o1", role: "org_admin" }] as never;
  apiMock.GET.mockReset();
  apiMock.GET.mockImplementation(async (path: string) => {
    // The panel calls ws.init() first, which re-reads the org list — an empty answer there would
    // clear ws.orgId and the members read would bail before the audit trail is ever fetched.
    if (path === "/api/v1/organizations") return { data: [{ id: "o1", slug: "acme", name: "Acme" }] };
    if (path === "/api/v1/organizations/{orgID}/projects") return { data: [{ id: "p1", slug: "api", name: "API" }] };
    if (path === "/api/v1/organizations/{orgID}/audit") return { data: audit };
    if (path === "/api/v1/organizations/{orgID}/members") return { data: [] };
    return { data: [] };
  });
});

// sec-hardening-2 H-1: a client-credentials identity is badged `machine`; humans carry no badge.
describe("MembersPanel kind badge", () => {
  it("badges machine members only", async () => {
    apiMock.GET.mockImplementation(async (path: string) => {
      if (path === "/api/v1/organizations") return { data: [{ id: "o1", slug: "acme", name: "Acme" }] };
      if (path === "/api/v1/organizations/{orgID}/projects") return { data: [{ id: "p1", slug: "api", name: "API" }] };
      if (path === "/api/v1/organizations/{orgID}/members")
        return {
          data: [
            { id: "m1", user_id: "u1", org_id: "o1", role: "viewer", email: "ada@example.com", display_name: "Ada", kind: "human" },
            { id: "m2", user_id: "u2", org_id: "o1", role: "viewer", email: "9f1c@clients", display_name: "ci-deployer", kind: "machine" },
          ],
        };
      return { data: [] };
    });
    const w = mount(MembersPanel);
    await flushPromises();
    const badges = w.findAll('[data-testid="kind-badge"]');
    expect(badges).toHaveLength(1);
    expect(badges[0].text()).toBe("machine");
  });
});

describe("MembersPanel audit trail", () => {
  it("reads the ORG endpoint and renders its own vocabulary through the shared rows", async () => {
    const w = mount(MembersPanel);
    await flushPromises();

    const paths = apiMock.GET.mock.calls.map((c) => c[0]);
    expect(paths).toContain("/api/v1/organizations/{orgID}/audit");
    // The org panel must never reach the instance listing — that is a global-admin surface.
    expect(paths.some((p: string) => p.includes("/admin/audit"))).toBe(false);

    const rows = w.findAll('[data-testid="audit-row"]');
    expect(rows).toHaveLength(2);
    expect(rows[0].text()).toContain("added a member");
    // An actor that cannot be resolved reads as itself, never as a borrowed human name.
    expect(rows[1].text()).toContain("machine");
    // A removal carries the destructive dot; an addition does not.
    expect(rows[1].html()).toContain("bg-down");
    expect(rows[0].html()).toContain("bg-accent");
  });
});

// FR-041b, mock §7a: an acknowledgement and a snooze by phone are project audit rows and read in the
// org trail with the approved words. The `via=` suffix is part of the target and is shown as it
// comes, in the mono target; an in-app acknowledgement has none.
describe("MembersPanel audit trail · phone actions (FR-041b)", () => {
  it("words incident.snooze and incident.acknowledge, the target with its via= as it comes", async () => {
    const now = new Date().toISOString();
    const rows = [
      { id: "p1", org_id: "o1", action: "incident.snooze", target: "incident 0b5c7f42-6a1d-4e2b-9c3e-7d8f1a2b3c4d · snoozed 30m · via=voice", actor_name: "Ada Park", via_token: false, created_at: now },
      { id: "p2", org_id: "o1", action: "incident.acknowledge", target: "incident 5e0d2c91-3b7a-4f68-8d1e-2a9c6b4f0e73 · acknowledged · via=sms", actor_name: "Chen Li", via_token: false, created_at: now },
      { id: "p3", org_id: "o1", action: "incident.acknowledge", target: "incident 9a41e6b0-7c25-4d93-b8f2-1e6d0c3a5b47 · acknowledged", actor_name: "Ada Park", via_token: false, created_at: now },
    ];
    apiMock.GET.mockImplementation(async (path: string) => {
      if (path === "/api/v1/organizations") return { data: [{ id: "o1", slug: "acme", name: "Acme" }] };
      if (path === "/api/v1/organizations/{orgID}/projects") return { data: [{ id: "p1", slug: "api", name: "API" }] };
      if (path === "/api/v1/organizations/{orgID}/audit") return { data: rows };
      return { data: [] };
    });
    const w = mount(MembersPanel);
    await flushPromises();

    const got = w.findAll('[data-testid="audit-row"]').map((r) => r.text().replace(/\s+/g, " "));
    expect(got).toHaveLength(3);
    expect(got[0]).toContain("Ada Park snoozed an incident's escalation · incident 0b5c7f42-6a1d-4e2b-9c3e-7d8f1a2b3c4d · snoozed 30m · via=voice");
    expect(got[1]).toContain("Chen Li acknowledged an incident · incident 5e0d2c91-3b7a-4f68-8d1e-2a9c6b4f0e73 · acknowledged · via=sms");
    expect(got[2]).toContain("Ada Park acknowledged an incident · incident 9a41e6b0-7c25-4d93-b8f2-1e6d0c3a5b47 · acknowledged");
    expect(got[2]).not.toContain("via=");
    // neither is a removal
    for (const r of w.findAll('[data-testid="audit-row"]')) expect(r.html()).toContain("bg-accent");
  });
});

// FR-041c §6.5, mock §7c: a project's own provider block is a project audit row in the org trail,
// with the approved words; its removal carries the destructive dot, its change and its regenerate
// do not. The targets are the server's, shown as they come.
describe("MembersPanel audit trail · a project's own provider (FR-041c)", () => {
  it("words project.telephony.update, .delete and .routes.regenerate; only the removal is destructive", async () => {
    const now = new Date().toISOString();
    const rows = [
      { id: "t1", org_id: "o1", action: "project.telephony.routes.regenerate", target: "telephony routes · project prod", actor_name: "Dara Okafor", via_token: false, created_at: now },
      { id: "t2", org_id: "o1", action: "project.telephony.delete", target: "telephony · project staging", actor_name: "Dara Okafor", via_token: false, created_at: now },
      { id: "t3", org_id: "o1", action: "project.telephony.update", target: "telephony · project prod", actor_name: "Dara Okafor", via_token: false, created_at: now },
    ];
    apiMock.GET.mockImplementation(async (path: string) => {
      if (path === "/api/v1/organizations") return { data: [{ id: "o1", slug: "acme", name: "Acme" }] };
      if (path === "/api/v1/organizations/{orgID}/projects") return { data: [{ id: "p1", slug: "api", name: "API" }] };
      if (path === "/api/v1/organizations/{orgID}/audit") return { data: rows };
      return { data: [] };
    });
    const w = mount(MembersPanel);
    await flushPromises();

    const found = w.findAll('[data-testid="audit-row"]');
    const got = found.map((r) => r.text().replace(/\s+/g, " "));
    expect(got).toHaveLength(3);
    expect(got[0]).toContain("Dara Okafor regenerated a project's inbound phone URLs · telephony routes · project prod");
    expect(got[1]).toContain("Dara Okafor removed a project's own telephony settings · telephony · project staging");
    expect(got[2]).toContain("Dara Okafor changed a project's telephony settings · telephony · project prod");
    expect(found[0].html()).toContain("bg-accent");
    expect(found[1].html()).toContain("bg-down");
    expect(found[2].html()).toContain("bg-accent");
  });
});

// iter-0229 J: every action the server writes is worded (the vocabulary is @/lib/auditActions, shared
// with the instance panel, and internal/web/auditlabels_test.go keeps it complete). Before, a status
// page, a project deletion, a webhook switch or an SLA target read as its raw name. An action the SPA
// does not know still reads as itself rather than being hidden.
describe("MembersPanel audit trail · every server action is worded (iter-0229 J)", () => {
  it("words the status page, project, webhook, SLA, incident, monitor and gate actions; an unknown action reads as itself", async () => {
    const now = new Date().toISOString();
    const row = (id: string, action: string, target: string) => ({ id, org_id: "o1", action, target, actor_name: "Ada", via_token: false, created_at: now });
    const rows = [
      row("j1", "statuspage.create", "page acme · id s1 · visibility public"),
      row("j2", "statuspage.update", "page acme · id s1 · changed: title"),
      row("j3", "statuspage.delete", "page acme · id s1"),
      row("j4", "statuspage.component.create", "page acme · component c1 · API"),
      row("j5", "statuspage.component.update", "page acme · component c1 · API · changed: name"),
      row("j6", "statuspage.component.delete", "page acme · component c1 · API"),
      row("j7", "statuspage.component.converted", "component=c1 page=s1 from=manual to=monitor actor=Ada"),
      row("j8", "subscriber.remove", "page acme"),
      row("j9", "project.delete", "p1"),
      row("j10", "webhook.toggle", "https://hooks.example.com/x → enabled=false"),
      row("j11", "project.sla_target_clear", "api 30d"),
      row("j12", "incident.postmortem", "incident i1 · postmortem created"),
      row("j13", "monitor.delete", "monitor m1"),
      row("j14", "gate.override.create", "service=s1"),
      row("j15", "frobnicate.widget", "w1"),
    ];
    apiMock.GET.mockImplementation(async (path: string) => {
      if (path === "/api/v1/organizations") return { data: [{ id: "o1", slug: "acme", name: "Acme" }] };
      if (path === "/api/v1/organizations/{orgID}/projects") return { data: [{ id: "p1", slug: "api", name: "API" }] };
      if (path === "/api/v1/organizations/{orgID}/audit") return { data: rows };
      return { data: [] };
    });
    const w = mount(MembersPanel);
    await flushPromises();

    const found = w.findAll('[data-testid="audit-row"]');
    const got = found.map((r) => r.text().replace(/\s+/g, " "));
    expect(got).toHaveLength(rows.length);
    expect(got[0]).toContain("Ada created a status page · page acme · id s1 · visibility public");
    expect(got[1]).toContain("Ada changed a status page · page acme");
    expect(got[2]).toContain("Ada deleted a status page · page acme");
    expect(got[3]).toContain("Ada added a status page component · page acme");
    expect(got[4]).toContain("Ada changed a status page component · page acme");
    expect(got[5]).toContain("Ada removed a status page component · page acme");
    expect(got[6]).toContain("Ada changed the source of a status page component · component=c1");
    expect(got[7]).toContain("Ada removed a status page subscriber · page acme");
    expect(got[8]).toContain("Ada deleted a project · p1");
    expect(got[9]).toContain("Ada paused or resumed an incident webhook · https://hooks.example.com/x");
    expect(got[10]).toContain("Ada cleared a project's SLA target · api 30d");
    expect(got[11]).toContain("Ada saved an incident's postmortem · incident i1");
    expect(got[12]).toContain("Ada deleted a monitor · monitor m1");
    expect(got[13]).toContain("Ada overrode a release gate · service=s1");
    // No known action reads as its raw name …
    for (let i = 0; i < rows.length - 1; i++) expect(got[i]).not.toContain(rows[i].action);
    // … and an unknown one is shown as it comes, not hidden.
    expect(got[14]).toContain("Ada frobnicate.widget · w1");
    // Deletions and removals carry the destructive dot; creations and changes do not.
    for (const i of [2, 5, 7, 8, 12]) expect(found[i].html()).toContain("bg-down");
    for (const i of [0, 1, 3, 4, 6, 9, 10, 11, 13, 14]) expect(found[i].html()).toContain("bg-accent");
  });
});
