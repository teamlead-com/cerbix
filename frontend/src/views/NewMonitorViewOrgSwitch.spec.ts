import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";

import NewMonitorView from "@/views/NewMonitorView.vue";
import { useWorkspace } from "@/stores/workspace";

// iter-0223: the monitor form across a workspace switch. The form is the selected project's: its
// channels, escalation policies, dependency candidates and secrets are that project's, and a create
// goes into it. A switch can reach the mounted form (the switcher publishes the new organization
// before the shell navigates away), and a request sent before it can answer after. What is pinned: a
// create or an edit answered after the switch does not navigate to the previous workspace's monitor
// on the new workspace's screen, shows no error there and is not continued in the new project; the
// previous project's lists and the choices made from them are dropped, and the new project's read.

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
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({
          init: () => Promise.resolve(),
          orgId: "oA",
          projectId: "pA",
          orgName: "Acme",
          projectName: "alpha",
          projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
          transitionPending: false,
          transitionError: "",
        });
      }
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
const ws = () => useWorkspace() as unknown as Obj;

// ── Hand-resolved answers ───────────────────────────────────────────────────────────────────────
interface Pending {
  method: string;
  path: string;
  key: string;
  body: Obj | undefined;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
let held = new Set<string>();
const CHANNELS = "/api/v1/projects/{projectID}/notification-channels";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const SETS = "/api/v1/projects/{projectID}/monitor-sets";
const MONITOR = "/api/v1/monitors/{monitorID}";
const LINKS = "/api/v1/monitors/{monitorID}/notifications";
const TEST = "/api/v1/projects/{projectID}/monitors/test";

const ok = (data: unknown) => ({ data, error: undefined });
const fail = (error: unknown) => ({ data: undefined, error });

function answer(path: string, p: Record<string, string>): unknown {
  if (path === CHANNELS) return ok([{ id: `ch-${p.projectID}`, name: `${p.projectID}-alerts`, type: "slack" }]);
  if (path === "/api/v1/regions") {
    return ok({ regions: [{ name: "core", live: true }, { name: "geo1", live: true }, { name: "geo2", live: true }] });
  }
  if (path === "/api/v1/monitor-defaults") return ok(undefined);
  if (path === MONITOR) {
    return ok({ id: "mA1", project_id: "pA", name: "alpha-api", type: "http", target: "https://a.example.com/", method: "GET" });
  }
  if (path === MONITORS && p.projectID) return ok({ id: `new-${p.projectID}` });
  return ok([]);
}
function call(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> }; body?: Obj }) => {
    const p = opts?.params?.path ?? {};
    const key = p.projectID ?? p.monitorID ?? "";
    calls.push({ method, path, key, body: opts?.body });
    if (!held.has(`${method} ${path}`)) {
      return Promise.resolve(method === "GET" && path === MONITORS ? ok([]) : answer(path, p));
    }
    return new Promise((resolve) => {
      pending.push({ method, path, key, body: opts?.body, resolve });
    });
  };
}
let calls: { method: string; path: string; key: string; body: Obj | undefined }[] = [];
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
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

/** The switcher's publication: one patch that names the new organization and its project. */
async function switchTo(org: string, project: string) {
  Object.assign(ws(), { orgId: org, projectId: project, orgName: org, projectName: project, projects: [{ id: project, name: project }] });
  await nextTick();
}

const errorBox = (w: W) => w.findAll("div.text-down").filter((d) => d.attributes("data-testid") === undefined);

beforeEach(() => {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  push.mockReset();
  pending = [];
  calls = [];
  held = new Set();
  wsHolder.value = null;
  routeState.params = {};
  routeState.query = {};
  apiMock.GET.mockImplementation(call("GET"));
  apiMock.POST.mockImplementation(call("POST"));
  apiMock.PUT.mockImplementation(call("PUT"));
  apiMock.PATCH.mockImplementation(call("PATCH"));
  apiMock.DELETE.mockImplementation(call("DELETE"));
});

describe("the monitor form across a workspace switch", () => {
  it("does not navigate to the previous organization's new monitor when the create answers after the switch", async () => {
    held.add(`POST ${MONITORS}`);
    const w = await mountView();
    await fillHttp(w);
    await w.find("form").trigger("submit");
    const create = take("POST", MONITORS, "pA");

    await switchTo("oB", "pB");
    await flushPromises();
    create.resolve(ok({ id: "mA1" }));
    await flushPromises();

    expect(push).not.toHaveBeenCalled();
  });

  it("shows no error and no busy Create button when a create is refused after the switch", async () => {
    held.add(`POST ${MONITORS}`);
    const w = await mountView();
    await fillHttp(w);
    await w.find("form").trigger("submit");
    const create = take("POST", MONITORS, "pA");

    await switchTo("oB", "pB");
    await flushPromises();
    create.resolve(fail({ error: "alpha refused" }));
    await flushPromises();

    expect(w.text()).not.toContain("alpha refused");
    expect(w.text()).not.toContain("Creating…");
    expect(errorBox(w)).toHaveLength(0);
  });

  it("does not navigate to the edited monitor when the save answers after the switch", async () => {
    routeState.params = { id: "mA1" };
    held.add(`PATCH ${MONITOR}`);
    const w = await mountView();
    await w.find("form").trigger("submit");
    const save = take("PATCH", MONITOR, "mA1");

    await switchTo("oB", "pB");
    await flushPromises();
    save.resolve(ok({ id: "mA1" }));
    await flushPromises();

    expect(push).not.toHaveBeenCalled();
    expect(w.text()).not.toContain("Saving…");
  });

  it("creates a multi-region set in the project it was started in, and does not navigate", async () => {
    held.add(`POST ${SETS}`);
    const w = await mountView();
    await fillHttp(w);
    const toggle = w.findAll('button[role="switch"]').find((b) => b.attributes("aria-checked") === "false")!;
    await toggle.trigger("click");
    for (const region of ["geo1", "geo2"]) {
      await w.findAll("button").find((b) => b.text().trim() === region)!.trigger("click");
    }
    await w.find("form").trigger("submit");
    const set = take("POST", SETS, "pA"); // one request for the whole set (iter-0232 round 5)

    await switchTo("oB", "pB");
    await flushPromises();
    set.resolve(ok({ composite: { id: "m-group" }, members: [{ id: "m-geo1" }, { id: "m-geo2" }] }));
    await flushPromises();

    expect(calls.filter((c) => c.method === "POST" && c.path === SETS).map((c) => c.key)).toEqual(["pA"]);
    expect(calls.filter((c) => c.method === "POST" && c.path === MONITORS)).toEqual([]);
    expect(push).not.toHaveBeenCalled();
  });

  it("drops the previous project's channels and reads the new project's", async () => {
    held.add(`GET ${CHANNELS}`);
    const w = await mountView();
    const channelsA = take("GET", CHANNELS, "pA");

    await switchTo("oB", "pB");
    await flushPromises();
    take("GET", CHANNELS, "pB").resolve(ok([{ id: "ch-pB", name: "beta-alerts", type: "slack" }]));
    await flushPromises();
    channelsA.resolve(ok([{ id: "ch-pA", name: "alpha-alerts", type: "slack" }]));
    await flushPromises();

    expect(w.text()).toContain("beta-alerts");
    expect(w.text()).not.toContain("alpha-alerts");
  });

  it("does not link the previous project's channel to a monitor created in the new project", async () => {
    const w = await mountView();
    await fillHttp(w);
    await w.find('input[type="checkbox"].accent-accent').setValue(true); // pA-alerts
    await switchTo("oB", "pB");
    await flushPromises();
    expect(w.text()).not.toContain("pA-alerts");

    await w.find("form").trigger("submit");
    await flushPromises();

    const creates = calls.filter((c) => c.method === "POST" && c.path === MONITORS);
    expect(creates.map((c) => c.key)).toEqual(["pB"]);
    // iter-0232 round 4, item 7: the channels ride in the create request itself.
    expect(creates[0].body?.notification_channel_ids).toEqual([]);
    const linked = calls.filter((c) => c.method === "POST" && c.path === LINKS).map((c) => c.body?.channel_id);
    expect(linked).not.toContain("ch-pA");
  });

  it("shows no result of a connection test answered after the switch, and leaves the button usable", async () => {
    held.add(`POST ${TEST}`);
    const w = await mountView();
    await fillHttp(w);
    await w.find('[data-testid="test-connection"]').trigger("click");
    const test = take("POST", TEST, "pA");

    await switchTo("oB", "pB");
    await flushPromises();
    test.resolve(ok({ up: true, latency_ms: 42, code: 200, msg: "alpha reached" }));
    await flushPromises();

    expect(w.text()).not.toContain("alpha reached");
    expect(w.text()).not.toContain("Testing…");
  });

  it("sends no project request when no project is selected", async () => {
    Object.assign(ws(), { projectId: "" });
    await mountView();
    expect(calls.filter((c) => c.path.includes("{projectID}"))).toEqual([]);
  });

  it("keeps the draft and its choices when a switch fails and the same project comes back", async () => {
    const w = await mountView();
    await fillHttp(w, "alpha-kept");
    await w.find('input[type="checkbox"].accent-accent').setValue(true);

    Object.assign(ws(), { projectId: "", transitionPending: true });
    await nextTick();
    Object.assign(ws(), { projectId: "pA", transitionPending: false });
    await nextTick();
    await flushPromises();

    expect((w.find('input[placeholder="payments-callback"]').element as HTMLInputElement).value).toBe("alpha-kept");
    expect((w.find('input[type="checkbox"].accent-accent').element as HTMLInputElement).checked).toBe(true);
  });
});
