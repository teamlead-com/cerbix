import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import NewMonitorView from "@/views/NewMonitorView.vue";

// iter-0232 round 5, item 5 (D-0297's amendment of func-multi-region-quorum.md): the server creates a
// multi-region set in ONE request and ONE transaction — POST /api/v1/projects/{projectID}/monitor-sets
// — whole or not at all. The wizard sends that one request: the members with no channel, the quorum
// composite with the chosen ones, and the quorum; the server sets the composite's children, mode and
// quorum. A refusal is said with the member it names ("geo2: …", "Quorum composite: …"), nothing was
// created, nothing is removed with a DELETE, and the form keeps its values.
//
// Item 19: a create answered 2xx without a monitor's id created nothing the form can open: it says the
// create failed and stays.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const push = vi.hoisted(() => vi.fn());
const routeState = vi.hoisted(() => ({ params: {} as Record<string, string>, query: {} as Record<string, string> }));
vi.mock("vue-router", () => ({
  useRoute: () => routeState,
  useRouter: () => ({ push, replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true, isOrgAdmin: () => true, isGlobalAdmin: false }),
}));
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ load: () => Promise.resolve() }) }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  const ws = reactive({
    init: () => Promise.resolve(),
    orgId: "oA",
    projectId: "pA",
    orgName: "Acme",
    projectName: "alpha",
    projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
    transitionPending: false,
    transitionError: "",
  });
  return { useWorkspace: () => ws };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

const CHANNELS = "/api/v1/projects/{projectID}/notification-channels";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const SETS = "/api/v1/projects/{projectID}/monitor-sets";
const OPS = "0191c2a4-7f3e-4c1b-9a2d-0000000000c1";
const PAGER = "0191c2a4-7f3e-4c1b-9a2d-0000000000c2";

const ok = (data: unknown) => ({ data, error: undefined, response: new Response(null, { status: 200 }) });
const refusal = (status: number, error: unknown) => ({ data: undefined, error, response: new Response(null, { status }) });

let calls: { method: string; path: string; params: Record<string, string>; body: Obj | undefined }[] = [];
let scripted: Record<string, unknown[]> = {};

function defaultAnswer(method: string, path: string): unknown {
  if (path === CHANNELS) {
    return ok([
      { id: OPS, name: "alpha-ops", type: "slack" },
      { id: PAGER, name: "alpha-pager", type: "webhook" },
    ]);
  }
  if (path === "/api/v1/regions") {
    return ok({ regions: [{ name: "core", live: true }, { name: "geo1", live: true }, { name: "geo2", live: true }] });
  }
  if (path === "/api/v1/monitor-defaults") return ok(undefined);
  if (method === "POST" && path === SETS) {
    return ok({ composite: { id: "m-group", type: "composite" }, members: [{ id: "m-geo1" }, { id: "m-geo2" }] });
  }
  if (method === "POST" && path === MONITORS) return ok({ id: "m-1" });
  if (method === "DELETE") return ok(undefined);
  return ok([]);
}

function call(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> }; body?: Obj }) => {
    calls.push({ method, path, params: opts?.params?.path ?? {}, body: opts?.body });
    const queue = scripted[`${method} ${path}`];
    if (queue && queue.length) {
      const next = queue.shift();
      return next instanceof Error ? Promise.reject(next) : Promise.resolve(next);
    }
    return Promise.resolve(defaultAnswer(method, path));
  };
}

async function mountView() {
  const w = mount(NewMonitorView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
type W = Awaited<ReturnType<typeof mountView>>;

const nameInput = (w: W) => w.find('input[placeholder="payments-callback"]');
async function fillHttp(w: W, name = "alpha-api") {
  await nameInput(w).setValue(name);
  await w.find('input[placeholder="https://api.internal/health"]').setValue("https://a.example.com/");
}
async function check(w: W, channelName: string) {
  const label = w.findAll("label").find((l) => l.text().includes(channelName));
  expect(label, `the channel ${channelName} is offered`).toBeTruthy();
  await label!.find('input[type="checkbox"]').setValue(true);
}
async function multiRegion(w: W, regions: string[]) {
  const toggle = w.findAll('button[role="switch"]').find((b) => b.attributes("aria-checked") === "false")!;
  await toggle.trigger("click");
  for (const region of regions) {
    await w.findAll("button").find((b) => b.text().trim() === region)!.trigger("click");
  }
}
async function submit(w: W) {
  await w.find("form").trigger("submit");
  await flushPromises();
}

const sets = () => calls.filter((c) => c.method === "POST" && c.path === SETS);
const creates = () => calls.filter((c) => c.method === "POST" && c.path === MONITORS);
const deletes = () => calls.filter((c) => c.method === "DELETE");
const errorText = (w: W) => w.findAll("div.text-down").filter((d) => d.attributes("data-testid") === undefined).map((d) => d.text()).join(" | ");

async function setUp() {
  const w = await mountView();
  await fillHttp(w);
  await check(w, "alpha-ops");
  await multiRegion(w, ["geo1", "geo2"]);
  return w;
}

// The form as it was: the name, the switch on, both regions chosen and the plan said.
function expectFormKept(w: W) {
  expect((nameInput(w).element as HTMLInputElement).value).toBe("alpha-api");
  const plan = w.findAll("p").find((p) => p.text().startsWith("Will create:"));
  expect(plan, "the set's plan is still shown").toBeTruthy();
  expect(plan!.text()).toContain("alpha-api @ geo1");
  expect(plan!.text()).toContain("alpha-api @ geo2");
}

beforeEach(() => {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  push.mockReset();
  calls = [];
  scripted = {};
  routeState.params = {};
  routeState.query = {};
  apiMock.GET.mockImplementation(call("GET"));
  apiMock.POST.mockImplementation(call("POST"));
  apiMock.PUT.mockImplementation(call("PUT"));
  apiMock.PATCH.mockImplementation(call("PATCH"));
  apiMock.DELETE.mockImplementation(call("DELETE"));
});

describe("a multi-region set is created in one request (iter-0232 round 5, item 5)", () => {
  it("sends one request with the members, the composite and the quorum; no monitor create, no DELETE; the composite opens", async () => {
    const w = await setUp();
    await submit(w);

    expect(sets()).toHaveLength(1);
    expect(creates(), "no monitor is created on its own").toEqual([]);
    expect(deletes()).toEqual([]);
    const { params, body } = sets()[0];
    expect(params).toEqual({ projectID: "pA" });
    expect(Object.keys(body!).sort()).toEqual(["composite", "members", "quorum"]);
    expect(body!.quorum).toBe(2);
    expect(body!.members.map((m: Obj) => [m.name, m.region, m.type, m.notification_channel_ids])).toEqual([
      ["alpha-api @ geo1", "geo1", "http", []],
      ["alpha-api @ geo2", "geo2", "http", []],
    ]);
    expect(body!.composite.type).toBe("composite");
    expect(body!.composite.name).toBe("alpha-api");
    expect(body!.composite.notification_channel_ids).toEqual([OPS]);
    expect(body!.composite.config ?? {}, "the server sets the composite's children, mode and quorum").toEqual({});
    expect(push).toHaveBeenCalledTimes(1);
    expect(JSON.stringify(push.mock.calls[0][0])).toContain("m-group");
    expect(errorText(w)).toBe("");
  });

  it("a refused member is said with its region; nothing is deleted, the form keeps its values, and Create sends the same set again", async () => {
    scripted[`POST ${SETS}`] = [refusal(400, { error: "monitor: target is required for http monitors", member: 1 })];
    const w = await setUp();
    await submit(w);

    expect(errorText(w)).toBe("geo2: monitor: target is required for http monitors");
    expect(deletes()).toEqual([]);
    expect(creates()).toEqual([]);
    expect(push).not.toHaveBeenCalled();
    expectFormKept(w);

    await submit(w);
    expect(sets()).toHaveLength(2);
    expect(sets()[1].body).toEqual(sets()[0].body);
    expect(push).toHaveBeenCalledTimes(1);
  });

  it("a refused composite is said as the quorum composite's", async () => {
    scripted[`POST ${SETS}`] = [refusal(400, { error: "routing reference is not in this project", member: "composite" })];
    const w = await setUp();
    await submit(w);

    expect(errorText(w)).toBe("Quorum composite: routing reference is not in this project");
    expect(deletes()).toEqual([]);
    expect(push).not.toHaveBeenCalled();
    expectFormKept(w);
  });

  it("a refusal of the set itself says the server's sentence", async () => {
    scripted[`POST ${SETS}`] = [refusal(400, { error: "two members of a set have the same region" })];
    const w = await setUp();
    await submit(w);

    expect(errorText(w)).toBe("two members of a set have the same region");
    expect(push).not.toHaveBeenCalled();
    expectFormKept(w);
  });

  it("a refusal without a body, and a 2xx without the composite, say the set could not be created", async () => {
    scripted[`POST ${SETS}`] = [refusal(502, undefined), ok({})];
    const w = await setUp();
    await submit(w);
    expect(errorText(w)).toBe("Could not create the multi-region set.");
    expect(push).not.toHaveBeenCalled();

    await submit(w);
    expect(errorText(w)).toBe("Could not create the multi-region set.");
    expect(push).not.toHaveBeenCalled();
    expect(deletes()).toEqual([]);
    expectFormKept(w);
  });

  it("a request that got no answer says the server could not be reached", async () => {
    scripted[`POST ${SETS}`] = [new TypeError("Failed to fetch")];
    const w = await setUp();
    await submit(w);

    expect(errorText(w)).toBe("Could not reach the server.");
    expect(push).not.toHaveBeenCalled();
    expect(deletes()).toEqual([]);
    expectFormKept(w);
  });
});

describe("a create answered 2xx without an id (iter-0232 round 5, item 19)", () => {
  it("says the create failed in the form's error place and does not navigate", async () => {
    scripted[`POST ${MONITORS}`] = [ok({})];
    const w = await mountView();
    await fillHttp(w);
    await submit(w);

    expect(creates()).toHaveLength(1);
    expect(errorText(w)).toBe("Could not create the monitor.");
    expect(push).not.toHaveBeenCalled();
    expect((nameInput(w).element as HTMLInputElement).value).toBe("alpha-api");
  });
});
