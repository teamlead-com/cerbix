import { flushPromises, mount } from "@vue/test-utils";
import { describe, expect, it, vi } from "vitest";

import NewMonitorView from "@/views/NewMonitorView.vue";

// FR-044 I10 (func-alert-text-bounds.md §3 D1/D3, §8) against the REAL monitor form: the name is
// counted in code points of the value the form sends (trimmed), a changed over-long name is refused
// with D2's sentence where the form shows its errors and Create/Save stays disabled, an old over-long
// name sent back as loaded saves (the server keeps it) with the hint under the field, and the
// multi-region wizard checks the longest `<name> @ <region>` it will create.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
const routeMock = vi.hoisted(() => ({ params: {} as Record<string, string> }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ query: {}, params: routeMock.params }),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true, isOrgAdmin: () => true, isGlobalAdmin: false }),
}));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => ({
    init: () => Promise.resolve(),
    orgId: "o1",
    projectId: "p1",
    orgName: "Acme",
    projectName: "API",
    projects: [{ id: "p1", name: "API", slug: "api" }],
  }),
}));
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ load: () => Promise.resolve() }) }));

const EMOJI = "🙂";
const SENTENCE = "Name must be at most 120 characters";
const HINT = "This name is longer than 120 characters. Shorten it to change it.";
const OLD_LONG = "legacy-" + "x".repeat(150); // stored before FR-044, over the limit even trimmed

interface Setup {
  editMonitor?: Record<string, unknown>;
  regions?: { name: string; live: boolean }[];
}

async function mountForm(setup: Setup = {}) {
  routeMock.params = setup.editMonitor ? { id: String(setup.editMonitor.id) } : {};
  for (const fn of Object.values(apiMock)) fn.mockReset();
  apiMock.GET.mockImplementation(async (path: string) => {
    if (path === "/api/v1/monitors/{monitorID}") return { data: setup.editMonitor };
    if (path === "/api/v1/regions") return { data: { regions: setup.regions ?? [{ name: "core", live: true }] } };
    if (path === "/api/v1/monitor-defaults") return { data: {} };
    return { data: [] };
  });
  let n = 0;
  apiMock.POST.mockImplementation(async (path: string) =>
    path === "/api/v1/projects/{projectID}/monitor-sets" ? { data: { composite: { id: `new-${++n}` }, members: [] } } : { data: { id: `new-${++n}` } },
  );
  apiMock.PATCH.mockImplementation(async () => ({ data: { id: setup.editMonitor?.id } }));
  apiMock.DELETE.mockResolvedValue({});
  const w = mount(NewMonitorView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
  return w;
}
type W = Awaited<ReturnType<typeof mountForm>>;

const nameInput = (w: W) => w.find('input[placeholder="payments-callback"]');
const boundError = (w: W) => w.find('[data-testid="monitor-name-bound-error"]');
const boundHint = (w: W) => w.find('[data-testid="monitor-name-bound-hint"]');
const submitButton = (w: W) => w.findAll("button").find((b) => /^(Create monitor|Save changes)/i.test(b.text().trim()))!;
async function setTarget(w: W, v: string) {
  await w.find('input[placeholder="https://api.internal/health"]').setValue(v);
}
async function submit(w: W) {
  await flushPromises();
  await w.find("form").trigger("submit");
  await flushPromises();
}
const createBodies = () =>
  apiMock.POST.mock.calls.filter((c) => c[0] === "/api/v1/projects/{projectID}/monitors").map((c) => c[1].body as Record<string, unknown>);
// A multi-region set is one request (iter-0232 round 5): its members and its composite, as one list.
const setBodies = () =>
  apiMock.POST.mock.calls
    .filter((c) => c[0] === "/api/v1/projects/{projectID}/monitor-sets")
    .flatMap((c) => {
      const b = c[1].body as { members: Record<string, unknown>[]; composite: Record<string, unknown> };
      return [...b.members, b.composite];
    });

const EDIT = {
  id: "m-old",
  name: OLD_LONG,
  type: "http",
  target: "https://api.internal/health",
  method: "GET",
  interval_seconds: 60,
  timeout_seconds: 10,
  retries: 0,
  failure_threshold: 1,
  region: "core",
  enabled: true,
  tags: [],
};

describe("monitor name bound (create)", () => {
  it("counts code points: an emoji name of 120 is created", async () => {
    const w = await mountForm();
    await nameInput(w).setValue(EMOJI.repeat(120));
    await setTarget(w, "https://api.internal/health");
    await flushPromises();
    expect(boundError(w).exists()).toBe(false);
    expect(submitButton(w).attributes("disabled")).toBeUndefined();
    await submit(w);
    expect(createBodies()[0]?.name).toBe(EMOJI.repeat(120));
  });

  it("blocks 121 code points with the sentence and does not submit", async () => {
    const w = await mountForm();
    await nameInput(w).setValue(EMOJI.repeat(121));
    await setTarget(w, "https://api.internal/health");
    await flushPromises();
    expect(boundError(w).text()).toBe(SENTENCE);
    expect(submitButton(w).attributes("disabled")).toBeDefined();
    await submit(w);
    expect(createBodies()).toHaveLength(0);
  });
});

describe("monitor name bound (edit, D3)", () => {
  it("saves an untouched old over-long name, with the hint under the field and no refusal", async () => {
    const w = await mountForm({ editMonitor: EDIT });
    expect((nameInput(w).element as HTMLInputElement).value).toBe(OLD_LONG);
    expect(boundHint(w).text()).toBe(HINT);
    expect(boundError(w).exists()).toBe(false);
    await submit(w);
    expect(apiMock.PATCH).toHaveBeenCalledTimes(1);
    expect(apiMock.PATCH.mock.calls[0][1].body.name).toBe(OLD_LONG);
  });

  it("keeps the hint, not a refusal, when the name is typed over and typed back (white space at the ends aside)", async () => {
    const w = await mountForm({ editMonitor: EDIT });
    await nameInput(w).setValue(OLD_LONG + "y");
    await flushPromises();
    expect(boundError(w).text()).toBe(SENTENCE);
    await nameInput(w).setValue(`  ${OLD_LONG} `);
    await flushPromises();
    expect(boundError(w).exists()).toBe(false);
    expect(boundHint(w).text()).toBe(HINT);
    await submit(w);
    expect(apiMock.PATCH).toHaveBeenCalledTimes(1);
  });

  it("blocks a changed over-long name with the sentence and does not save", async () => {
    const w = await mountForm({ editMonitor: EDIT });
    await nameInput(w).setValue(OLD_LONG.slice(0, -1) + "z");
    await flushPromises();
    expect(boundError(w).text()).toBe(SENTENCE);
    expect(boundHint(w).exists()).toBe(false);
    expect(submitButton(w).attributes("disabled")).toBeDefined();
    await submit(w);
    expect(apiMock.PATCH).not.toHaveBeenCalled();
  });

  it("saves a shortened name without hint or refusal", async () => {
    const w = await mountForm({ editMonitor: EDIT });
    await nameInput(w).setValue("legacy");
    await flushPromises();
    expect(boundError(w).exists()).toBe(false);
    expect(boundHint(w).exists()).toBe(false);
    await submit(w);
    expect(apiMock.PATCH.mock.calls[0][1].body.name).toBe("legacy");
  });
});

describe("monitor name bound (multi-region wizard)", () => {
  const REGIONS = [
    { name: "core", live: true },
    { name: "eu-west-1", live: true }, // " @ eu-west-1" is 12 code points
  ];

  async function wizard(name: string) {
    const w = await mountForm({ regions: REGIONS });
    await nameInput(w).setValue(name);
    await setTarget(w, "https://api.internal/health");
    const section = w.findAll("section").find((s) => s.text().includes("Multi-region set"))!;
    await section.find('button[role="switch"]').trigger("click");
    await flushPromises();
    for (const r of REGIONS) {
      const b = w.findAll("button").find((x) => x.text().trim() === r.name)!;
      await b.trigger("click");
    }
    await flushPromises();
    return w;
  }

  it("checks the longest created name, not the typed one", async () => {
    // 109 + " @ eu-west-1" = 121: the typed name fits, the eu-west-1 member would not.
    const w = await wizard("m".repeat(109));
    expect(boundError(w).text()).toBe(SENTENCE);
    expect(submitButton(w).attributes("disabled")).toBeDefined();
    await submit(w);
    expect(createBodies()).toHaveLength(0);
    expect(setBodies()).toHaveLength(0);
  });

  it("creates the set when the longest created name is exactly 120 code points", async () => {
    const w = await wizard(EMOJI.repeat(108));
    expect(boundError(w).exists()).toBe(false);
    await submit(w);
    expect(createBodies()).toHaveLength(0);
    const names = setBodies().map((b) => b.name);
    expect(names).toContain(`${EMOJI.repeat(108)} @ eu-west-1`);
    expect(names).toContain(EMOJI.repeat(108));
  });
});
