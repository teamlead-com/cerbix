import { flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import SlaView from "@/views/SlaView.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";

// FR-046 I10 (func-field-bounds.md §3 D1/D2, §4.3): a maintenance window's reason, 500 code points of the
// value as sent (the form sends it as typed). A window has no door that edits its reason, so there is
// no old value to keep.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot /><slot name='actions' /></div>" },
}));

const EMOJI = "🙂";

async function openForm() {
  for (const method of Object.values(apiMock)) method.mockReset();
  apiMock.GET.mockImplementation(() => Promise.resolve({ data: [] }));
  apiMock.POST.mockImplementation((_p: string, init: { body: Record<string, unknown> }) => Promise.resolve({ data: { id: "mw-1", ...init.body } }));
  const pinia = createPinia();
  setActivePinia(pinia);
  const ws = useWorkspace();
  ws.orgId = "org-a";
  ws.projectId = "project-a";
  ws.loaded = true;
  const session = useSession();
  session.user = { id: "user-a", is_global_admin: true } as typeof session.user;
  const w = mount(SlaView, { global: { plugins: [pinia] } });
  await flushPromises();
  await w.findAll("button").find((b) => b.text() === "Schedule window")!.trigger("click");
  await flushPromises();
  const [starts, ends] = w.findAll('input[type="datetime-local"]');
  await starts.setValue("2030-01-01T10:00");
  await ends.setValue("2030-01-01T11:00");
  return w;
}
type W = Awaited<ReturnType<typeof openForm>>;
const reason = (w: W) => w.get('input[placeholder="Database upgrade"]');
const schedule = (w: W) => w.findAll("button").find((b) => b.text() === "Schedule")!;
const posts = () => apiMock.POST.mock.calls.filter((c) => String(c[0]).endsWith("/maintenance"));

describe("SlaView maintenance reason bound", () => {
  beforeEach(() => vi.clearAllMocks());

  it("a reason of 500 emoji is scheduled", async () => {
    const w = await openForm();
    await reason(w).setValue(EMOJI.repeat(500));
    await flushPromises();
    expect(w.find('[data-testid="maint-reason-bound-error"]').exists()).toBe(false);
    await schedule(w).trigger("click");
    await flushPromises();
    expect(posts()).toHaveLength(1);
    expect(posts()[0][1].body.reason).toBe(EMOJI.repeat(500));
  });

  it("501: the server's sentence where the form shows its errors, and nothing is sent", async () => {
    const w = await openForm();
    await reason(w).setValue(EMOJI.repeat(501));
    await flushPromises();
    expect(w.get('[data-testid="maint-reason-bound-error"]').text()).toBe("Reason must be at most 500 characters");
    expect(schedule(w).attributes("disabled")).toBeDefined();
    await schedule(w).trigger("click");
    await flushPromises();
    expect(posts()).toHaveLength(0);
  });
});
