import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import NewMonitorView from "@/views/NewMonitorView.vue";

// iter-0232 round 4, item 7: creating a monitor writes the monitor, its dependencies and its channel
// links in ONE transaction on the server, so the form sends the chosen channels IN the create request
// (`notification_channel_ids`) and links nothing afterwards. A multi-region set sends every member's
// and the quorum composite's channels in their own create requests (the members none, the composite —
// which carries the alerts — the chosen ones). Nothing a create made is removed with a DELETE: the audit
// trail never holds a `monitor.create` followed by a `monitor.delete` of the form's own doing. Since
// round 5 (item 5) the set is one request (POST …/monitor-sets), created by the server whole or not at all. Editing
// stays PATCH + link calls, and a link that fails keeps the form open on the edit page.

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
const MONITOR = "/api/v1/monitors/{monitorID}";
const LINKS = "/api/v1/monitors/{monitorID}/notifications";
const LINK = "/api/v1/monitors/{monitorID}/notifications/{channelID}";
const OPS = "0191c2a4-7f3e-4c1b-9a2d-0000000000c1";
const PAGER = "0191c2a4-7f3e-4c1b-9a2d-0000000000c2";

const ok = (data: unknown) => ({ data, error: undefined, response: new Response(null, { status: 200 }) });
const refusal = (status: number, error: unknown) => ({ data: undefined, error, response: new Response(null, { status }) });

let calls: { method: string; path: string; params: Record<string, string>; body: Obj | undefined }[] = [];
// Per "METHOD path": the answers given in order; past the list, the default.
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
  if (method === "GET" && path === MONITOR) {
    return ok({ id: "m-edit", project_id: "pA", name: "alpha-api", type: "http", target: "https://a.example.com/", method: "GET" });
  }
  if (method === "GET" && path === LINKS) return ok([{ id: OPS, name: "alpha-ops", type: "slack" }]);
  if (method === "POST" && path === MONITORS) return ok({ id: `m-${calls.filter((c) => c.method === "POST" && c.path === MONITORS).length}` });
  if (method === "POST" && path === SETS) return ok({ composite: { id: "m-group" }, members: [{ id: "m-geo1" }, { id: "m-geo2" }] });
  if (method === "PATCH" && path === MONITOR) return ok({ id: "m-edit" });
  if (method === "POST" && path === LINKS) return ok({});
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

async function fillHttp(w: W, name = "alpha-api") {
  await w.find('input[placeholder="payments-callback"]').setValue(name);
  await w.find('input[placeholder="https://api.internal/health"]').setValue("https://a.example.com/");
}
async function check(w: W, channelName: string, on = true) {
  const label = w.findAll("label").find((l) => l.text().includes(channelName));
  expect(label, `the channel ${channelName} is offered`).toBeTruthy();
  await label!.find('input[type="checkbox"]').setValue(on);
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

const creates = () => calls.filter((c) => c.method === "POST" && c.path === MONITORS);
const linkCalls = () => calls.filter((c) => c.path === LINKS && c.method !== "GET").concat(calls.filter((c) => c.path === LINK));
const deletes = () => calls.filter((c) => c.method === "DELETE");
const errorText = (w: W) => w.findAll("div.text-down").filter((d) => d.attributes("data-testid") === undefined).map((d) => d.text()).join(" | ");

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

describe("creating a monitor sends its channels in the create request (iter-0232 round 4, item 7)", () => {
  it("one create carries the chosen channels; no link request and no DELETE follow; the monitor opens", async () => {
    const w = await mountView();
    await fillHttp(w);
    await check(w, "alpha-ops");
    await check(w, "alpha-pager");
    await submit(w);

    expect(creates()).toHaveLength(1);
    expect([...(creates()[0].body?.notification_channel_ids ?? [])].sort()).toEqual([OPS, PAGER].sort());
    expect(linkCalls(), "no link request after a create").toEqual([]);
    expect(deletes(), "no DELETE after a create").toEqual([]);
    expect(push).toHaveBeenCalledTimes(1);
    expect(errorText(w)).toBe("");
  });

  it("without a chosen channel the create says so with an empty list", async () => {
    const w = await mountView();
    await fillHttp(w);
    await submit(w);

    expect(creates()).toHaveLength(1);
    expect(creates()[0].body?.notification_channel_ids).toEqual([]);
    expect(linkCalls()).toEqual([]);
  });

  it("a refused create — a channel that is not the project's — says the server's sentence in the form, links and deletes nothing, and stays", async () => {
    scripted[`POST ${MONITORS}`] = [refusal(400, { error: "notification channel is not in this project" })];
    const w = await mountView();
    await fillHttp(w);
    await check(w, "alpha-ops");
    await submit(w);

    expect(creates()).toHaveLength(1);
    expect(errorText(w)).toBe("notification channel is not in this project");
    expect(linkCalls()).toEqual([]);
    expect(deletes()).toEqual([]);
    expect(push).not.toHaveBeenCalled();
  });

  it("a rejected create says the create failed and sends nothing else", async () => {
    scripted[`POST ${MONITORS}`] = [new TypeError("Failed to fetch")];
    const w = await mountView();
    await fillHttp(w);
    await check(w, "alpha-ops");
    await submit(w);

    expect(errorText(w)).toBe("Could not create the monitor.");
    expect(linkCalls()).toEqual([]);
    expect(deletes()).toEqual([]);
    expect(push).not.toHaveBeenCalled();
  });
});

describe("a multi-region set carries each monitor's channels in its one request (iter-0232 round 4, item 7; round 5, item 5)", () => {
  it("the members carry no channel, the quorum composite the chosen ones; no link request, no DELETE", async () => {
    const w = await mountView();
    await fillHttp(w);
    await check(w, "alpha-ops");
    await multiRegion(w, ["geo1", "geo2"]);
    await submit(w);

    expect(creates(), "the set is one request of its own, not a create per monitor").toEqual([]);
    const sets = calls.filter((c) => c.method === "POST" && c.path === SETS);
    expect(sets).toHaveLength(1);
    const body = sets[0].body ?? {};
    expect(body.members.map((b: Obj) => b.type)).toEqual(["http", "http"]);
    expect(body.members[0].notification_channel_ids).toEqual([]);
    expect(body.members[1].notification_channel_ids).toEqual([]);
    expect(body.composite.type).toBe("composite");
    expect(body.composite.notification_channel_ids).toEqual([OPS]);
    expect(linkCalls(), "no link request after a create").toEqual([]);
    expect(deletes()).toEqual([]);
    expect(push).toHaveBeenCalledTimes(1);
  });

  it("a refused set removes nothing: no DELETE, no link request, and the refusal is said", async () => {
    scripted[`POST ${SETS}`] = [refusal(400, { error: "quorum must be between 1 and the number of members" })];
    const w = await mountView();
    await fillHttp(w);
    await check(w, "alpha-ops");
    await multiRegion(w, ["geo1", "geo2"]);
    await submit(w);

    expect(creates()).toEqual([]);
    expect(deletes(), "nothing is deleted").toEqual([]);
    expect(linkCalls()).toEqual([]);
    expect(errorText(w)).toBe("quorum must be between 1 and the number of members");
    expect(push).not.toHaveBeenCalled();
  });
});

describe("editing a monitor stays PATCH + links (iter-0232 round 4, item 7)", () => {
  it("adds and removes links after the PATCH, and sends no channel list in it", async () => {
    routeState.params = { id: "m-edit" };
    const w = await mountView();
    await check(w, "alpha-ops", false);
    await check(w, "alpha-pager");
    await submit(w);

    const patch = calls.find((c) => c.method === "PATCH" && c.path === MONITOR)!;
    expect(patch.body).not.toHaveProperty("notification_channel_ids");
    expect(calls.filter((c) => c.method === "POST" && c.path === LINKS).map((c) => c.body?.channel_id)).toEqual([PAGER]);
    expect(calls.filter((c) => c.method === "DELETE" && c.path === LINK).map((c) => c.params.channelID)).toEqual([OPS]);
    expect(calls.filter((c) => c.method === "DELETE" && c.path === MONITOR)).toEqual([]);
    expect(push).toHaveBeenCalledWith({ name: "monitor", params: { id: "m-edit" } });
  });

  it("a link that fails keeps the edit form open and says so", async () => {
    routeState.params = { id: "m-edit" };
    scripted[`POST ${LINKS}`] = [refusal(502, undefined)];
    const w = await mountView();
    await check(w, "alpha-pager");
    await submit(w);

    expect(errorText(w)).toBe("The monitor was saved, but its notification channels could not all be changed. Save again to retry them.");
    expect(push).not.toHaveBeenCalled();
    expect(w.find("form").exists()).toBe(true);
  });
});
