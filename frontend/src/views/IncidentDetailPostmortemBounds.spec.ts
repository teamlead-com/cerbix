import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { describe, expect, it, vi } from "vitest";

import { serializePostmortem } from "@/lib/postmortem";
import { POSTMORTEM_MAX, textLength } from "@/lib/textBounds";
import IncidentDetailView from "@/views/IncidentDetailView.vue";

// FR-046 I10 (func-field-bounds.md §3 D1/D3, §4.3): a postmortem's body, 100,000 code points of the text
// the form sends — `serializePostmortem(pm)`, its section headings included. A stored postmortem over the
// limit can be saved only when what the form would send equals what was loaded after trimming both, and
// then the hint is shown; otherwise the form refuses with the ordinary sentence, which names the card,
// "Postmortem" (§10 item 6) — the API's own answer still says `body`.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn() }));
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
const SENTENCE = "Postmortem must be at most 100000 characters";
const HINT = "This postmortem is longer than 100000 characters. Shorten it to change it.";
const HEAD = "## Summary\n\n"; // what serializePostmortem puts before the summary
const INCIDENT = {
  id: "inc1",
  project_id: "p1",
  title: "checkout-http is down",
  status: "resolved",
  impact: "major",
  source: "manual",
  started_at: "2026-08-17T10:14:07Z",
  resolved_at: "2026-08-17T11:14:07Z",
};

async function mountView(storedBody?: string) {
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.PUT.mockReset();
  apiMock.GET.mockImplementation((path: string) => {
    if (path.endsWith("/updates")) return Promise.resolve({ data: [] });
    if (path.endsWith("/postmortem"))
      return Promise.resolve(
        storedBody === undefined ? { error: { error: "not found" }, response: { ok: false, status: 404 } } : { data: { body: storedBody, author: "ada@example.com", published_at: "2026-08-17T12:00:00Z" } },
      );
    if (path.endsWith("/phone-activity")) return Promise.resolve({ data: { deliveries: [] } });
    return Promise.resolve({ data: INCIDENT });
  });
  apiMock.PUT.mockImplementation((_p: string, init: { body: { body: string } }) =>
    Promise.resolve({ data: { body: init.body.body, author: "ada@example.com", published_at: "2026-08-17T12:00:00Z" } }),
  );
  const w = mount(IncidentDetailView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
type W = Awaited<ReturnType<typeof mountView>>;
const button = (w: W, label: string) => w.findAll("button").find((b) => b.text().trim() === label);
const summary = (w: W) => w.get('textarea[placeholder="What happened, in a sentence or two."]');
const rootCause = (w: W) => w.get('textarea[placeholder="Why it happened."]');
const error = (w: W) => w.find('[data-testid="postmortem-bound-error"]');
const hint = (w: W) => w.find('[data-testid="postmortem-bound-hint"]');

describe("the postmortem's serialised length", () => {
  it("counts the section headings the form adds", () => {
    const pm = { summary: "a", rootCause: "b", resolution: "", actionItems: "" };
    expect(serializePostmortem(pm)).toBe("## Summary\n\na\n\n## Root cause\n\nb");
    expect(textLength(serializePostmortem({ summary: "p".repeat(POSTMORTEM_MAX - HEAD.length), rootCause: "", resolution: "", actionItems: "" }))).toBe(
      POSTMORTEM_MAX,
    );
  });
});

describe("IncidentDetailView postmortem bound — a new postmortem", () => {
  it("a serialised body of exactly 100,000 code points is published", async () => {
    const w = await mountView();
    await summary(w).setValue(EMOJI.repeat(POSTMORTEM_MAX - HEAD.length));
    await flushPromises();
    expect(error(w).exists()).toBe(false);
    await button(w, "Publish postmortem")!.trigger("click");
    await flushPromises();
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect(apiMock.PUT.mock.calls[0][1].body.body).toBe(HEAD + EMOJI.repeat(POSTMORTEM_MAX - HEAD.length));
  });

  it("one more — here a second section's heading — is refused with the sentence, and nothing is sent", async () => {
    const w = await mountView();
    await summary(w).setValue("p".repeat(POSTMORTEM_MAX - HEAD.length));
    await rootCause(w).setValue("x");
    await flushPromises();
    expect(error(w).text()).toBe(SENTENCE);
    expect(hint(w).exists()).toBe(false);
    expect(button(w, "Publish postmortem")!.attributes("disabled")).toBeDefined();
    await button(w, "Publish postmortem")!.trigger("click");
    await flushPromises();
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });
});

describe("IncidentDetailView postmortem bound — an old over-long postmortem (D3)", () => {
  const OLD = `${HEAD}${"p".repeat(POSTMORTEM_MAX + 10)}`;

  it("saves it unchanged — also stored with other white space at its ends — with the hint", async () => {
    const w = await mountView(`${OLD}\n\n`);
    await button(w, "Edit")!.trigger("click");
    await flushPromises();
    expect(hint(w).text()).toBe(HINT);
    expect(error(w).exists()).toBe(false);
    await button(w, "Save postmortem")!.trigger("click");
    await flushPromises();
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect(apiMock.PUT.mock.calls[0][1].body.body).toBe(OLD);
  });

  it("refuses it changed to another over-long text", async () => {
    const w = await mountView(OLD);
    await button(w, "Edit")!.trigger("click");
    await flushPromises();
    await rootCause(w).setValue("and one more thing");
    await flushPromises();
    expect(error(w).text()).toBe(SENTENCE);
    expect(hint(w).exists()).toBe(false);
    await button(w, "Save postmortem")!.trigger("click");
    await flushPromises();
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });

  it("saves it shortened within the limit", async () => {
    const w = await mountView(OLD);
    await button(w, "Edit")!.trigger("click");
    await flushPromises();
    await summary(w).setValue("short now");
    await flushPromises();
    expect(error(w).exists()).toBe(false);
    expect(hint(w).exists()).toBe(false);
    await button(w, "Save postmortem")!.trigger("click");
    await flushPromises();
    expect(apiMock.PUT.mock.calls[0][1].body.body).toBe(`${HEAD}short now`);
  });

  it("refuses a free-form one, which the form would send with a heading added — not what was loaded", async () => {
    const legacy = "p".repeat(POSTMORTEM_MAX + 10);
    const w = await mountView(legacy);
    await button(w, "Edit")!.trigger("click");
    await flushPromises();
    expect(error(w).text()).toBe(SENTENCE);
    expect(hint(w).exists()).toBe(false);
    await button(w, "Save postmortem")!.trigger("click");
    await flushPromises();
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });
});
