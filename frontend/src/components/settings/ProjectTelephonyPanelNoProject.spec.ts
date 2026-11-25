import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ProjectTelephonyPanel from "@/components/settings/ProjectTelephonyPanel.vue";

// iter-0220 review: Settings → Project → Telephony with no project (an organization without
// projects, or the workspace still resolving). What is pinned: nothing is read and the panel says
// there is no project — never "Reading usage…" for an answer that is never asked for. Answers are
// promises the test settles by hand (the model is ProjectTelephonyPanelScope.spec.ts).

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ user: { id: "u1", email: "dara@example.com" }, telephonyEnabled: true, fetchMe: vi.fn(async () => {}) }),
}));

interface Pending {
  path: string;
  pid: string;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
const READ = "/api/v1/projects/{projectID}/telephony";
const USAGE = "/api/v1/projects/{projectID}/telephony/usage";

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  apiMock.GET.mockImplementation(
    (path: string, opts?: { params?: { path?: { projectID?: string } } }) =>
      new Promise((resolve) => pending.push({ path, pid: opts?.params?.path?.projectID ?? "", resolve })),
  );
});

const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
const usage = {
  month: "2026-11",
  resets_at: "2026-12-01T00:00:00Z",
  sms_segments: { used: 11, limit: null, warned: null },
  call_minutes: { used: 0, limit: null, warned: null },
};

describe("ProjectTelephonyPanel · no project (iter-0220 review)", () => {
  for (const role of [
    { name: "a project admin", canWrite: true, canManage: true },
    { name: "a reader", canWrite: false, canManage: false },
  ]) {
    it(`for ${role.name}, an empty project id reads nothing and shows the no-project state, not Reading usage…`, async () => {
      const w = mount(ProjectTelephonyPanel, { props: { projectId: "", canWrite: role.canWrite, canManage: role.canManage } });
      await flushPromises();
      expect(apiMock.GET).not.toHaveBeenCalled();
      expect(w.text()).not.toContain("Reading usage…");
      expect(w.text()).not.toContain("Loading…");
      expect(has(w, "project-telephony-no-project")).toBe(true);
    });
  }

  it("a switch to no project while A's reads are out: A's late answers leave the no-project state", async () => {
    const w = mount(ProjectTelephonyPanel, { props: { projectId: "pA", canWrite: true, canManage: true } });
    await flushPromises();
    const outstanding = [...pending];
    pending = [];
    await w.setProps({ projectId: "" });
    await flushPromises();
    for (const p of outstanding) p.resolve({ data: p.path === USAGE ? usage : undefined, response: { status: p.path === READ ? 403 : 200 } });
    await flushPromises();
    expect(pending, "nothing is read for the empty id").toEqual([]);
    expect(w.text()).not.toContain("Reading usage…");
    expect(has(w, "project-telephony-no-project")).toBe(true);
  });
});
