import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import NewIncidentView from "@/views/NewIncidentView.vue";

// FR-044 I10 (func-alert-text-bounds.md §3 D1, §8): an incident's title, 200 code points of the
// trimmed value the form sends, and its opening update's body, 10,000 code points as sent. An incident
// has no door that edits either (§4.1), so there is no old value to keep.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({ useRouter: () => ({ push: vi.fn() }) }));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => ({
    init: () => Promise.resolve(),
    orgId: "org-a",
    orgName: "Example Organization",
    projectId: "project-a",
    projectName: "Project A",
    projects: [{ id: "project-a", name: "Project A" }],
  }),
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));

const EMOJI = "🙂";

async function mountView() {
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.GET.mockResolvedValue({ data: [] });
  apiMock.POST.mockResolvedValue({ data: { id: "inc-1" } });
  const w = mount(NewIncidentView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
type W = Awaited<ReturnType<typeof mountView>>;
const title = (w: W) => w.get('input[placeholder="Elevated API latency"]');
const body = (w: W) => w.get("textarea");
const submitButton = (w: W) => w.get('button[type="submit"]');
async function submit(w: W) {
  await w.get("form").trigger("submit");
  await flushPromises();
}

describe("NewIncidentView title and body bounds", () => {
  beforeEach(() => vi.clearAllMocks());

  it("an emoji title of 200 and a body of 10,000 code points are sent", async () => {
    const w = await mountView();
    await title(w).setValue(EMOJI.repeat(200));
    await body(w).setValue(EMOJI.repeat(10000));
    await flushPromises();
    expect(w.find('[data-testid="incident-title-bound-error"]').exists()).toBe(false);
    expect(w.find('[data-testid="incident-body-bound-error"]').exists()).toBe(false);
    await submit(w);
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    const sent = apiMock.POST.mock.calls[0][1].body;
    expect(sent.title).toBe(EMOJI.repeat(200));
    expect(sent.body).toBe(EMOJI.repeat(10000));
  });

  it("a title of 201 code points: the sentence, and nothing is sent", async () => {
    const w = await mountView();
    await title(w).setValue(EMOJI.repeat(201));
    await flushPromises();
    expect(w.get('[data-testid="incident-title-bound-error"]').text()).toBe("Title must be at most 200 characters");
    expect(submitButton(w).attributes("disabled")).toBeDefined();
    await submit(w);
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it("a body of 10,001 code points: the sentence, and nothing is sent", async () => {
    const w = await mountView();
    await title(w).setValue("Elevated API latency");
    await body(w).setValue(EMOJI.repeat(10001));
    await flushPromises();
    expect(w.get('[data-testid="incident-body-bound-error"]').text()).toBe("Body must be at most 10000 characters");
    expect(submitButton(w).attributes("disabled")).toBeDefined();
    await submit(w);
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it("counts the body as sent: white space is not trimmed off a body", async () => {
    const w = await mountView();
    await title(w).setValue("Elevated API latency");
    await body(w).setValue(" " + "b".repeat(10000));
    await flushPromises();
    expect(w.get('[data-testid="incident-body-bound-error"]').text()).toBe("Body must be at most 10000 characters");
  });
});
