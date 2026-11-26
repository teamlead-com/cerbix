import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { describe, expect, it, vi } from "vitest";

import EscalationView from "@/views/EscalationView.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";

// FR-044 I10 (func-alert-text-bounds.md §3 D1/D3, §8): an escalation policy's and an on-call
// schedule's name, 120 code points, on create (POST) and on edit (PUT of the whole object). An old
// over-long name left as loaded saves, with the hint under the name; a changed one is refused.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), PUT: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));

const EMOJI = "🙂";
const SENTENCE = "Name must be at most 120 characters";
const HINT = "This name is longer than 120 characters. Shorten it to change it.";
const OLD_LONG = "legacy-" + "x".repeat(150);

function mountView(opts: { policyName?: string; scheduleName?: string } = {}) {
  const pinia = createPinia();
  setActivePinia(pinia);
  const ws = useWorkspace();
  ws.orgId = "org-a";
  ws.projectId = "project-a";
  ws.loaded = true;
  const session = useSession();
  session.user = { id: "user-a", is_global_admin: true } as typeof session.user;
  for (const fn of Object.values(apiMock)) fn.mockReset();
  const policy = { id: "pol-1", project_id: "project-a", name: opts.policyName ?? "primary policy", repeat_last: false, steps: [{ after_seconds: 0, targets: [{ type: "channel", id: "ch-1" }] }] };
  const schedule = { id: "sch-1", project_id: "project-a", name: opts.scheduleName ?? "primary rotation", shift_seconds: 604800, anchor_at: "2026-03-01T00:00:00Z", participants: ["ch-1"] };
  apiMock.GET.mockImplementation((path: string) => {
    if (path.endsWith("/escalation-policies")) return Promise.resolve({ data: [policy] });
    if (path.endsWith("/oncall-schedules")) return Promise.resolve({ data: [schedule] });
    if (path.endsWith("/notification-channels")) return Promise.resolve({ data: [{ id: "ch-1", name: "pager" }] });
    return Promise.resolve({ data: [] });
  });
  apiMock.PUT.mockResolvedValue({ data: {} });
  apiMock.POST.mockResolvedValue({ data: {} });
  return mount(EscalationView, { global: { plugins: [pinia], stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
}

const policyName = (w: VueWrapper) => w.get('input[placeholder="Policy name (e.g. payments on-call)"]');
const scheduleName = (w: VueWrapper) => w.get('input[placeholder="Schedule name (e.g. primary rotation)"]');
const forms = (w: VueWrapper) => w.findAll("form");
const policyForm = (w: VueWrapper) => forms(w)[0];
const scheduleForm = (w: VueWrapper) => forms(w)[1];
async function editOf(w: VueWrapper, header: string) {
  for (const b of w.findAll("button")) {
    if (b.text().trim() !== "Edit") continue;
    await b.trigger("click");
    await flushPromises();
    if (w.text().includes(header)) return;
  }
  throw new Error(`no Edit opened ${header}`);
}
const putsTo = (part: string) => apiMock.PUT.mock.calls.filter((c) => String(c[0]).includes(part));
const postsTo = (part: string) => apiMock.POST.mock.calls.filter((c) => String(c[0]).includes(part));

describe("escalation policy name bound", () => {
  it("an emoji name of 120 code points is created", async () => {
    const w = mountView();
    await flushPromises();
    await policyName(w).setValue(EMOJI.repeat(120));
    // the default draft step needs a target
    await w.findAll("button").find((b) => b.text() === "+ target")!.trigger("click");
    await flushPromises();
    expect(w.find('[data-testid="policy-name-bound-error"]').exists()).toBe(false);
    await policyForm(w).trigger("submit");
    await flushPromises();
    expect(postsTo("escalation-policies")[0]?.[1].body.name).toBe(EMOJI.repeat(120));
  });

  it("121 code points: the sentence where the form shows its errors, and nothing is sent", async () => {
    const w = mountView();
    await flushPromises();
    await policyName(w).setValue(EMOJI.repeat(121));
    await w.findAll("button").find((b) => b.text() === "+ target")!.trigger("click");
    await flushPromises();
    expect(w.get('[data-testid="policy-name-bound-error"]').text()).toBe(SENTENCE);
    await policyForm(w).trigger("submit");
    await flushPromises();
    expect(postsTo("escalation-policies")).toHaveLength(0);
  });

  it("saves an old over-long name left as loaded, with the hint; a changed one is blocked", async () => {
    const w = mountView({ policyName: OLD_LONG });
    await flushPromises();
    await editOf(w, "Edit policy:");
    expect(w.get('[data-testid="policy-name-bound-hint"]').text()).toBe(HINT);
    await policyName(w).setValue(OLD_LONG + "!");
    await flushPromises();
    expect(w.get('[data-testid="policy-name-bound-error"]').text()).toBe(SENTENCE);
    await policyForm(w).trigger("submit");
    await flushPromises();
    expect(putsTo("escalation-policies")).toHaveLength(0);

    await policyName(w).setValue(`  ${OLD_LONG}`);
    await flushPromises();
    expect(w.find('[data-testid="policy-name-bound-error"]').exists()).toBe(false);
    expect(w.get('[data-testid="policy-name-bound-hint"]').text()).toBe(HINT);
    await policyForm(w).trigger("submit");
    await flushPromises();
    expect(putsTo("escalation-policies")).toHaveLength(1);
    expect(putsTo("escalation-policies")[0][1].body.name).toBe(OLD_LONG);
  });
});

describe("on-call schedule name bound", () => {
  it("an emoji name of 120 code points is created", async () => {
    const w = mountView();
    await flushPromises();
    await scheduleName(w).setValue(EMOJI.repeat(120));
    await scheduleForm(w).find('input[type="checkbox"]').setValue(true);
    await flushPromises();
    expect(w.find('[data-testid="schedule-name-bound-error"]').exists()).toBe(false);
    await scheduleForm(w).trigger("submit");
    await flushPromises();
    expect(postsTo("oncall-schedules")[0]?.[1].body.name).toBe(EMOJI.repeat(120));
  });

  it("121 code points: the sentence where the form shows its errors, and nothing is sent", async () => {
    const w = mountView();
    await flushPromises();
    await scheduleName(w).setValue(EMOJI.repeat(121));
    await scheduleForm(w).find('input[type="checkbox"]').setValue(true);
    await flushPromises();
    expect(w.get('[data-testid="schedule-name-bound-error"]').text()).toBe(SENTENCE);
    await scheduleForm(w).trigger("submit");
    await flushPromises();
    expect(postsTo("oncall-schedules")).toHaveLength(0);
  });

  it("saves an old over-long name left as loaded, with the hint; a changed one is blocked", async () => {
    const w = mountView({ scheduleName: OLD_LONG });
    await flushPromises();
    await editOf(w, "Edit schedule:");
    expect(w.get('[data-testid="schedule-name-bound-hint"]').text()).toBe(HINT);
    await scheduleName(w).setValue("y" + OLD_LONG);
    await flushPromises();
    expect(w.get('[data-testid="schedule-name-bound-error"]').text()).toBe(SENTENCE);
    await scheduleForm(w).trigger("submit");
    await flushPromises();
    expect(putsTo("oncall-schedules")).toHaveLength(0);

    await scheduleName(w).setValue(OLD_LONG);
    await flushPromises();
    await scheduleForm(w).trigger("submit");
    await flushPromises();
    expect(putsTo("oncall-schedules")).toHaveLength(1);
    expect(putsTo("oncall-schedules")[0][1].body.name).toBe(OLD_LONG);
  });
});
