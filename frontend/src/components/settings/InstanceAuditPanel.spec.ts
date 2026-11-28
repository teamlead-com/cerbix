import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import InstanceAuditPanel from "@/components/settings/InstanceAuditPanel.vue";

// The instance audit panel (iter-0155, mock approved by the owner). What is worth pinning is not the
// markup — that is AuditRows, shared with the org trail on purpose — but the four judgements the mock
// records: it reads the ADMIN endpoint (never the org listing with a wider filter), an unresolvable
// actor reads as "machine" instead of borrowing a human's name, a failed read says so instead of
// rendering an empty history, and the window widens on demand rather than cutting silently at 30.
const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const entry = (over: Record<string, unknown> = {}) => ({
  id: "a1",
  org_id: "",
  action: "user.global_admin",
  target: "ada@example.com",
  actor_name: "Grace Hopper",
  via_token: false,
  created_at: new Date().toISOString(),
  ...over,
});

beforeEach(() => {
  apiMock.GET.mockReset();
});

describe("InstanceAuditPanel", () => {
  it("reads the instance endpoint and never an org listing", async () => {
    apiMock.GET.mockResolvedValue({ data: [entry()] });
    const w = mount(InstanceAuditPanel);
    await flushPromises();

    const paths = apiMock.GET.mock.calls.map((c) => c[0]);
    expect(paths).toContain("/api/v1/admin/audit");
    expect(paths.some((p: string) => p.includes("organizations"))).toBe(false);
    expect(w.findAll('[data-testid="audit-row"]')).toHaveLength(1);
    expect(w.text()).toContain("granted or revoked global admin");
    expect(w.find('[data-testid="instance-chip"]').text()).toBe("instance");
  });

  it("renders an unresolvable actor as machine, not as a borrowed name", async () => {
    apiMock.GET.mockResolvedValue({
      data: [entry({ id: "a2", action: "outbox.replay", target: "e-4471", actor_name: "", actor_email: "" })],
    });
    const w = mount(InstanceAuditPanel);
    await flushPromises();

    const row = w.find('[data-testid="audit-row"]').text();
    expect(row).toContain("machine");
    expect(row).toContain("replayed a dead outbox event");
  });

  it("states a failed read instead of showing an empty history", async () => {
    apiMock.GET.mockResolvedValue({ error: { error: "forbidden" } });
    const w = mount(InstanceAuditPanel);
    await flushPromises();

    expect(w.find('[data-testid="instance-audit-error"]').exists()).toBe(true);
    // An empty trail and an unreadable one are different facts and must not share a rendering.
    expect(w.find('[data-testid="audit-empty"]').exists()).toBe(false);
  });

  it("says the trail is empty when it is", async () => {
    apiMock.GET.mockResolvedValue({ data: [] });
    const w = mount(InstanceAuditPanel);
    await flushPromises();

    expect(w.find('[data-testid="audit-empty"]').text()).toContain("No instance-level actions recorded yet.");
    expect(w.find('[data-testid="audit-more"]').exists()).toBe(false);
  });

  it("widens the window on demand instead of cutting at 30", async () => {
    apiMock.GET.mockResolvedValue({ data: Array.from({ length: 30 }, (_, i) => entry({ id: `a${i}` })) });
    const w = mount(InstanceAuditPanel);
    await flushPromises();

    const first = apiMock.GET.mock.calls[0][1].params.query.limit;
    expect(first).toBe(30);
    expect(w.find('[data-testid="audit-more"]').exists()).toBe(true);

    await w.find('[data-testid="audit-more"]').trigger("click");
    await flushPromises();
    expect(apiMock.GET.mock.calls[1][1].params.query.limit).toBe(100);
  });
});

// FR-041b, mock §7b: Regenerate URLs is a global admin's row in the instance trail, with the approved
// words; its target names the instance, never a key. Beside it, part (a)'s telephony settings change.
describe("InstanceAuditPanel · telephony (FR-041b)", () => {
  it("words telephony.routes.regenerate and settings.telephony.update", async () => {
    apiMock.GET.mockResolvedValue({
      data: [
        entry({ id: "t1", action: "telephony.routes.regenerate", target: "telephony routes · instance", actor_name: "Root Admin" }),
        entry({ id: "t2", action: "settings.telephony.update", target: "", actor_name: "Root Admin" }),
      ],
    });
    const w = mount(InstanceAuditPanel);
    await flushPromises();

    const rows = w.findAll('[data-testid="audit-row"]').map((r) => r.text().replace(/\s+/g, " "));
    expect(rows[0]).toContain("Root Admin regenerated the inbound phone URLs · telephony routes · instance");
    expect(rows[1]).toContain("Root Admin changed the telephony settings");
    for (const r of w.findAll('[data-testid="audit-row"]')) expect(r.html()).toContain("bg-accent");
  });
});

// iter-0229 J: the instance trail shows every org-less action the server writes — an organization's
// deletion, a person's own phone number, a machine account turned into a person — worded from the same
// shared vocabulary as the org trail; an action the SPA does not know reads as itself.
describe("InstanceAuditPanel · every server action is worded (iter-0229 J)", () => {
  it("words org.delete, user.phone.*, user.kind_human and the telephony settings; an unknown action reads as itself", async () => {
    apiMock.GET.mockResolvedValue({
      data: [
        entry({ id: "i1", action: "org.delete", target: "o-77" }),
        entry({ id: "i2", action: "user.phone.set", target: "user u1" }),
        entry({ id: "i3", action: "user.phone.verify", target: "user u1" }),
        entry({ id: "i4", action: "user.phone.delete", target: "user u1" }),
        entry({ id: "i5", action: "user.kind_human", target: "ci@example.com · user u2" }),
        entry({ id: "i6", action: "settings.telephony.update", target: "telephony" }),
        entry({ id: "i7", action: "frobnicate.instance", target: "x" }),
      ],
    });
    const w = mount(InstanceAuditPanel);
    await flushPromises();

    const found = w.findAll('[data-testid="audit-row"]');
    const got = found.map((r) => r.text().replace(/\s+/g, " "));
    expect(got).toHaveLength(7);
    expect(got[0]).toContain("Grace Hopper deleted an organization · o-77");
    expect(got[1]).toContain("Grace Hopper set their phone number · user u1");
    expect(got[2]).toContain("Grace Hopper verified their phone number · user u1");
    expect(got[3]).toContain("Grace Hopper removed their phone number · user u1");
    expect(got[4]).toContain("Grace Hopper turned from a machine account into a person on sign-in · ci@example.com");
    expect(got[5]).toContain("Grace Hopper changed the telephony settings · telephony");
    for (let i = 0; i < 6; i++) expect(got[i]).not.toMatch(/org\.delete|user\.phone|user\.kind_human|settings\.telephony/);
    expect(got[6]).toContain("Grace Hopper frobnicate.instance · x");
    for (const i of [0, 3]) expect(found[i].html()).toContain("bg-down");
    for (const i of [1, 2, 4, 5, 6]) expect(found[i].html()).toContain("bg-accent");
  });
});
