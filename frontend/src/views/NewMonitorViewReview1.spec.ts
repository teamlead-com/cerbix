import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";

import NewMonitorView from "@/views/NewMonitorView.vue";
import { useWorkspace } from "@/stores/workspace";

// iter-0223 review round 1. Three properties of the monitor form:
// 1. A multi-region set is the set the person pressed Save on: every field the members and the quorum
//    composite are sent with is read when Save is pressed, so an edit of the form, or the reset a
//    workspace switch makes, while the set is being created changes nothing that is sent. Since
//    iter-0232 round 5 the set is one request (POST …/monitor-sets), held here while the form changes.
// 2. A workspace switch drops the project-secret choices of the scenario's and the canary's
//    bindings and closes a half-filled binding, as it drops the credential's secret reference: the
//    next project may hold a secret of the same name, and the binding would silently point at it.
// 3. Without a selected project the form offers no Create and no Test connection, even to a person
//    whose organization role allows writing in every project (canProjectWrite says yes for "").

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
// An organization editor: the session's rule allows writing in every project of the organization,
// including the empty project id.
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

interface Pending {
  method: string;
  path: string;
  key: string;
  body: Obj | undefined;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
let held = new Set<string>();
let calls: { method: string; path: string; key: string; body: Obj | undefined }[] = [];
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const SETS = "/api/v1/projects/{projectID}/monitor-sets";
const POLICIES = "/api/v1/projects/{projectID}/escalation-policies";
const SECRETS = "/api/v1/projects/{projectID}/secrets";

const ok = (data: unknown) => ({ data, error: undefined });

function answer(method: string, path: string, p: Record<string, string>): unknown {
  if (path === "/api/v1/regions") {
    return ok({ regions: [{ name: "core", live: true }, { name: "geo1", live: true }, { name: "geo2", live: true }] });
  }
  if (path === "/api/v1/monitor-defaults") return ok(undefined);
  if (path === POLICIES) return ok([{ id: `ep-${p.projectID}`, name: `${p.projectID}-pager` }]);
  // Both projects hold a secret of the same name: the case where a kept binding points at the
  // other project's secret without a word.
  if (path === SECRETS) return ok([{ id: `s-${p.projectID}`, name: "api-token" }]);
  if (method === "POST" && path === MONITORS) return ok({ id: `new-${p.projectID}` });
  if (method === "POST" && path === SETS) return ok({ composite: { id: `set-${p.projectID}` }, members: [] });
  return ok([]);
}
function call(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> }; body?: Obj }) => {
    const p = opts?.params?.path ?? {};
    const key = p.projectID ?? p.monitorID ?? "";
    calls.push({ method, path, key, body: opts?.body });
    if (!held.has(`${method} ${path}`)) return Promise.resolve(answer(method, path, p));
    return new Promise((resolve) => {
      pending.push({ method, path, key, body: opts?.body, resolve });
    });
  };
}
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

async function switchTo(org: string, project: string) {
  Object.assign(ws(), { orgId: org, projectId: project, orgName: org, projectName: project, projects: [{ id: project, name: project }] });
  await nextTick();
}

const nameInput = (w: W) => w.find('input[placeholder="payments-callback"]');
const escalationSelect = (w: W) =>
  w.findAll("select").find((s) => s.findAll("option").some((o) => o.text().includes("Flat — notify all linked channels")))!;
const quorumInput = (w: W) => w.findAll('input[type="number"]').find((i) => i.classes().includes("w-[56px]"))!;

async function fillMultiRegionSet(w: W) {
  await nameInput(w).setValue("alpha-api");
  await w.find('input[placeholder="https://api.internal/health"]').setValue("https://a.example.com/");
  await w.find('[data-testid="monitor-description"]').setValue("the alpha API");
  const tag = w.find('input[placeholder="add tag…"]');
  await tag.setValue("env:prod");
  await tag.trigger("keydown.enter");
  await escalationSelect(w).setValue("ep-pA");
  const toggle = w.findAll('button[role="switch"]').find((b) => b.attributes("aria-checked") === "false")!;
  await toggle.trigger("click");
  for (const region of ["geo1", "geo2"]) {
    await w.findAll("button").find((b) => b.text().trim() === region)!.trigger("click");
  }
  await quorumInput(w).setValue(1);
}

const monitorPosts = () => calls.filter((c) => c.method === "POST" && c.path === MONITORS);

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

describe("a multi-region set is the set Save was pressed on", () => {
  it("sends the members and the quorum composite the fields read when Save was pressed, not edits made meanwhile", async () => {
    held.add(`POST ${SETS}`);
    const w = await mountView();
    await fillMultiRegionSet(w);
    await w.find("form").trigger("submit");
    const set = take("POST", SETS, "pA");

    // The person keeps editing while the set is being created.
    await nameInput(w).setValue("renamed");
    await w.find('[data-testid="monitor-description"]').setValue("something else");
    const tag = w.find('input[placeholder="add tag…"]');
    await tag.setValue("team:late");
    await tag.trigger("keydown.enter");
    await escalationSelect(w).setValue("");
    await quorumInput(w).setValue(2);
    await w.find('input[type="number"][min="5"]').setValue(300);
    const autoIncident = w.findAll('button[role="switch"]')[1];
    await autoIncident.trigger("click");
    await w.findAll('button[role="switch"]')[0].trigger("click"); // Enabled → off

    set.resolve(ok({ composite: { id: "m-group" }, members: [{ id: "m-geo1" }, { id: "m-geo2" }] }));
    await flushPromises();

    expect(monitorPosts(), "the set is one request of its own").toEqual([]);
    const body = set.body!;
    const [m1, m2] = body.members;
    const comp = body.composite;
    expect(m1.name).toBe("alpha-api @ geo1");
    expect(m2.name).toBe("alpha-api @ geo2");
    for (const m of [m1, m2]) {
      expect(m.tags).toEqual(["env:prod"]);
      expect(m.description).toBe("the alpha API");
      expect(m.interval_seconds).toBe(60);
      expect(m.enabled).toBe(true);
    }
    expect(comp.type).toBe("composite");
    expect(comp.name).toBe("alpha-api");
    expect(comp.description).toBe("the alpha API");
    expect(comp.tags).toEqual(["env:prod"]);
    expect(comp.escalation_policy_id).toBe("ep-pA");
    expect(comp.interval_seconds).toBe(60);
    expect(comp.timeout_seconds).toBe(10);
    expect(comp.enabled).toBe(true);
    expect(comp.auto_incident).toBe(true);
    expect(comp.config, "the server sets the composite's children, mode and quorum").toBeUndefined();
    expect(body.quorum).toBe(1);
  });

  it("keeps the composite's escalation policy when a workspace switch resets the form during the set's creation", async () => {
    held.add(`POST ${SETS}`);
    const w = await mountView();
    await fillMultiRegionSet(w);
    await w.find("form").trigger("submit");
    const set = take("POST", SETS, "pA");

    await switchTo("oB", "pB"); // the watcher empties form.escalation_policy_id
    await flushPromises();
    set.resolve(ok({ composite: { id: "m-group" }, members: [{ id: "m-geo1" }, { id: "m-geo2" }] }));
    await flushPromises();

    expect(set.key).toBe("pA");
    expect(set.body!.composite.escalation_policy_id).toBe("ep-pA");
    expect(set.body!.quorum).toBe(1);
    expect(push).not.toHaveBeenCalled();
  });
});

describe("a workspace switch drops the bindings' project secrets", () => {
  async function pickType(w: W, label: string) {
    await w.findAll("button").find((b) => b.text().includes(label))!.trigger("click");
    await flushPromises();
  }

  it("drops the project secret of every scenario binding and closes a half-filled one", async () => {
    const w = await mountView();
    await pickType(w, "Synthetic");
    await w.find('[data-testid="new-binding"]').trigger("click");
    await w.find('[data-testid="new-binding-name"]').setValue("login");
    await w.find('[data-testid="new-binding-secret"]').setValue("api-token");
    await w.find('[data-testid="add-binding"]').trigger("click");
    // A second binding is being declared when the switch happens.
    await w.find('[data-testid="new-binding"]').trigger("click");
    await w.find('[data-testid="new-binding-name"]').setValue("other");
    await w.find('[data-testid="new-binding-secret"]').setValue("api-token");
    await flushPromises();
    expect((w.find('[data-testid="scenario-binding-secret"]').element as HTMLSelectElement).value).toBe("api-token");

    await switchTo("oB", "pB");
    await flushPromises();

    // pB also holds a secret named api-token: a kept choice would now silently mean pB's secret.
    expect(w.find('[data-testid="new-binding-name"]').exists()).toBe(false);
    const rows = w.findAll('[data-testid="scenario-binding"]');
    expect(rows).toHaveLength(1); // the binding's name and its uses are typed fields, and stay
    for (const row of rows) {
      expect((row.find('[data-testid="scenario-binding-secret"]').element as HTMLSelectElement).value).toBe("");
    }
  });

  it("drops the project secret of every canary binding", async () => {
    const w = await mountView();
    await pickType(w, "Async canary");
    await w.find('[data-testid="canary-add-binding"]').trigger("click");
    await w.find('input[aria-label="binding name 0"]').setValue("upload");
    await w.find('select[aria-label="project secret 0"]').setValue("api-token");
    await flushPromises();
    expect((w.find('select[aria-label="project secret 0"]').element as HTMLSelectElement).value).toBe("api-token");

    await switchTo("oB", "pB");
    await flushPromises();

    const sel = w.find('select[aria-label="project secret 0"]');
    expect((sel.element as HTMLSelectElement).value).toBe("");
    expect((w.find('input[aria-label="binding name 0"]').element as HTMLInputElement).value).toBe("upload");
    expect(w.find('[data-testid="canary-refusal-bindings.0"]').text()).toContain("names no project secret");
  });
});

describe("without a selected project", () => {
  it("offers no Create and no Test connection to an organization editor, and sends no project request", async () => {
    Object.assign(ws(), { projectId: "" });
    const w = await mountView();
    await nameInput(w).setValue("orphan");
    await w.find('input[placeholder="https://api.internal/health"]').setValue("https://a.example.com/");
    await flushPromises();

    expect(w.find('button[type="submit"]').attributes("disabled")).toBeDefined();
    expect(w.find('[data-testid="test-connection"]').attributes("disabled")).toBeDefined();
    await w.find("form").trigger("submit");
    await w.find('[data-testid="test-connection"]').trigger("click");
    await flushPromises();
    expect(calls.filter((c) => c.path.includes("{projectID}"))).toEqual([]);
    expect(w.text()).not.toContain("You don't have permission to write in this project.");
  });
});
