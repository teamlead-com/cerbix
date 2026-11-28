import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { describe, expect, it, vi } from "vitest";

import IncidentDetailView from "@/views/IncidentDetailView.vue";

// FR-044 I10 (func-alert-text-bounds.md §3 D1, §8): an incident update's body, 10,000 code points of
// the value as sent. An update has no door that edits it (§4.1), so there is no old value to keep.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { id: "inc1" } }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true, telephonyEnabled: false }) }));
const workspaceMock = reactive({
  init: () => Promise.resolve(),
  orgId: "o1",
  projectId: "p1",
  orgName: "Org A",
  projectName: "Project A",
  transitionPending: false,
  transitionError: "",
  transition: { generation: 0, pendingOrgId: "", error: "", failedOrgId: "" },
});
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => workspaceMock }));
vi.mock("@/stores/ui", () => ({ useUi: () => ({ takeIncidentNotice: () => "" }) }));

const EMOJI = "🙂";
const INCIDENT = { id: "inc1", project_id: "p1", title: "checkout-http is down", status: "investigating", impact: "major", source: "manual", started_at: "2026-08-17T10:14:07Z" };

async function mountView() {
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.GET.mockImplementation((path: string) => {
    if (path.endsWith("/updates")) return Promise.resolve({ data: [] });
    if (path.endsWith("/postmortem")) return Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } });
    if (path.endsWith("/phone-activity")) return Promise.resolve({ data: { deliveries: [] } });
    return Promise.resolve({ data: INCIDENT });
  });
  apiMock.POST.mockResolvedValue({ data: {} });
  const w = mount(IncidentDetailView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
type W = Awaited<ReturnType<typeof mountView>>;
const updates = () => apiMock.POST.mock.calls.filter((c) => String(c[0]).endsWith("/updates"));
const box = (w: W) => w.get('[data-testid="update-body"]');
const post = (w: W) => w.get('[data-testid="update-post"]');

describe("IncidentDetailView update body bound", () => {
  it("a body of 10,000 emoji code points is posted", async () => {
    const w = await mountView();
    await box(w).setValue(EMOJI.repeat(10000));
    await flushPromises();
    expect(w.find('[data-testid="update-body-bound-error"]').exists()).toBe(false);
    await post(w).trigger("click");
    await flushPromises();
    expect(updates()).toHaveLength(1);
    expect(updates()[0][1].body.body).toBe(EMOJI.repeat(10000));
  });

  it("10,001 code points: the sentence where the composer shows its errors; neither Post nor Resolve sends it", async () => {
    const w = await mountView();
    await box(w).setValue(EMOJI.repeat(10001));
    await flushPromises();
    expect(w.get('[data-testid="update-body-bound-error"]').text()).toBe("Body must be at most 10000 characters");
    expect(post(w).attributes("disabled")).toBeDefined();
    await post(w).trigger("click");
    const resolve = w.findAll("button").find((b) => b.text().trim() === "Resolve")!;
    expect(resolve.attributes("disabled")).toBeDefined();
    await resolve.trigger("click");
    await flushPromises();
    expect(updates()).toHaveLength(0);
  });
});
